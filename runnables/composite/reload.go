package composite

import (
	"context"
	"errors"
	"fmt"

	"github.com/robbyt/go-supervisor/supervisor"
)

// ReloadableWithConfig is an interface for sub-runnables that can reload with
// a specific configuration. Implementations should honor ctx — at minimum to
// abort the reload if the caller cancels — but may also use it for deadline
// propagation if the reload itself is bounded. ctx must be non-nil; callers
// without a meaningful ctx should pass context.Background() or context.TODO().
// Like Reloadable.Reload, this returns no error: failures should surface via
// the runnable's own logging or via Stateable.GetStateChan (e.g. transitioning
// to an Error state).
type ReloadableWithConfig interface {
	ReloadWithConfig(ctx context.Context, config any)
}

// Reload loads the configuration and submits it to the running event loop.
// Concurrent calls and calls outside the Running state are ignored. The
// caller can cancel before dispatch. After dispatch Reload waits for the
// result, even if the caller's context expires.
func (r *Runner[T]) Reload(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !r.reloadMu.TryLock() {
		return nil
	}
	defer r.reloadMu.Unlock()

	if !r.IsReady() {
		return nil
	}

	// The callback may block. Keep it outside Run, leaving the current
	// children running and the event loop free to handle shutdown.
	cfg, err := r.loadConfig()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if !r.IsReady() {
		return ErrReloadAbandoned
	}
	req := &reloadReq[T]{cfg: cfg, err: err, result: make(chan error, 1)}
	select {
	case r.reloadCh <- req:
		return <-req.result
	case <-ctx.Done():
		return ctx.Err()
	case <-r.lc.StopCh():
		return ErrReloadAbandoned
	case <-r.lc.DoneCh():
		return ErrReloadAbandoned
	}
}

// reloadWithRestart handles the case where the membership of runnables has changed.
func (r *Runner[T]) reloadWithRestart(ctx context.Context, newConfig *Config[T]) error {
	logger := r.logger.WithGroup("reloadWithRestart")
	logger.Debug("Reloading runnables due to membership change")
	defer logger.Debug("Completed.")

	// Stop all existing runnables while we still have the old config
	// This acquires the runnables mutex
	if err := r.stopAllRunnables(); err != nil {
		return fmt.Errorf("%w: failed to stop existing runnables during membership change", err)
	}

	// stopAllRunnables waited for every old-generation child Run goroutine
	// to exit, so any late forward into r.serverErrors has settled. Drain
	// it so a stale forward does not leak into the new generation's
	// waitForEvent loop and trigger a spurious shutdown of freshly booted
	// runnables.
	select {
	case stale := <-r.serverErrors:
		logger.Debug("Discarded old-generation error during reload", "error", stale)
	default:
	}

	// Now update the stored config after stopping old runnables
	// Lock the config mutex for writing
	logger.Debug("Updating config after stopping existing runnables")
	r.configMu.Lock()
	r.setConfig(newConfig)
	r.configMu.Unlock()

	// Start all runnables from the new config
	// This acquires the runnables mutex
	if err := r.boot(ctx); err != nil {
		return fmt.Errorf("%w: failed to start new runnables during membership change", err)
	}
	return nil
}

// reloadSkipRestart handles the case where the membership of runnables has not
// changed. Called from Run's event loop (handleReload) so the inline child
// reloads execute on Run's goroutine, single-threaded with Run's lifecycle
// transitions. Returns nil today — the signature returns error so it can be
// dispatched alongside reloadWithRestart through the same handleReload path.
func (r *Runner[T]) reloadSkipRestart(ctx context.Context, newConfig *Config[T]) error {
	logger := r.logger.WithGroup("reloadSkipRestart")
	logger.Debug("Reloading runnables without membership change")
	defer logger.Debug("Completed.")

	logger.Debug("Updating config")
	r.configMu.Lock()
	r.setConfig(newConfig)
	r.configMu.Unlock()

	logger.Debug("Reloading configs of existing runnables")
	// Reload configs of existing runnables. composite is "fail-fast group of
	// tightly-coupled dependents" — aggregate per-child Reload errors via
	// errors.Join so the caller (and the FSM via handleReload) sees a single
	// composite error rather than only the first failure.
	// Runnables mutex not locked as membership is not changing
	var errs []error
	for _, entry := range newConfig.Entries {
		logger := logger.With("runnable", entry.Runnable.String())

		if reloadableWithConfig, ok := any(entry.Runnable).(ReloadableWithConfig); ok {
			// If the runnable implements our ReloadableWithConfig interface, use that to pass the new config.
			// ReloadableWithConfig is no-error by contract; failures are
			// surfaced via the runnable's own logging or state channel.
			logger.Debug("Reloading child runnable with config")
			reloadableWithConfig.ReloadWithConfig(ctx, entry.Config)
		} else if reloadable, ok := any(entry.Runnable).(supervisor.Reloadable); ok {
			// Fall back to standard Reloadable interface, assume the configCallback
			// has somehow updated the runnable's internal state.
			logger.Debug("Reloading child runnable")
			if err := reloadable.Reload(ctx); err != nil {
				logger.Error("Child runnable reload failed", "error", err)
				errs = append(errs, fmt.Errorf("%s: %w", entry.Runnable.String(), err))
			}
		} else {
			logger.Warn("Child runnable does not implement Reloadable or ReloadableWithConfig")
		}
	}
	return errors.Join(errs...)
}

// hasMembershipChanged checks if the set of runnables has changed between configurations
func hasMembershipChanged[T runnable](oldConfig, newConfig *Config[T]) bool {
	if len(oldConfig.Entries) != len(newConfig.Entries) {
		// Different number of entries means membership changed
		return true
	}

	// Create a map of old runnables by their string representation
	oldMap := make(map[string]bool)
	for _, entry := range oldConfig.Entries {
		oldMap[entry.Runnable.String()] = true
	}

	// Check if any new runnable is not in the old set
	for _, entry := range newConfig.Entries {
		if !oldMap[entry.Runnable.String()] {
			return true
		}
	}

	return false
}
