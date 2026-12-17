package composite

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/robbyt/go-supervisor/supervisor"
)

// ReloadableWithConfig is an interface for sub-runnables that can reload with
// a specific configuration. Implementations should honor ctx — at minimum to
// abort the reload if the caller cancels — but may also use it for deadline
// propagation if the reload itself is bounded. ctx must be non-nil; callers
// without a meaningful ctx should pass context.Background() or context.TODO().
// This method returns no error. Failures should surface via
// the runnable's own logging or via Stateable.GetStateChan (e.g. transitioning
// to an Error state).
type ReloadableWithConfig interface {
	ReloadWithConfig(ctx context.Context, config any)
}

// Reload loads the configuration and submits it to the running event loop.
// Retained children reload in place. Removed children stop before additions
// start. Use pointers for stable identity across callbacks. Values that do
// not support equality are treated as replacements.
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

// matchChildren aligns the launched children with the new entries. Each
// match consumes one occurrence. The display name can change or collide.
// A nil slot in next represents a child that needs to start.
func matchChildren[T runnable](current []*child[T], entries []RunnableEntry[T]) (next, removed []*child[T]) {
	existing := make(map[supervisor.Runnable][]*child[T], len(current))
	for _, c := range current {
		if reflect.ValueOf(c.runnable).Comparable() {
			existing[c.runnable] = append(existing[c.runnable], c)
		} else {
			removed = append(removed, c)
		}
	}

	next = make([]*child[T], len(entries))
	for i, entry := range entries {
		if !reflect.ValueOf(entry.Runnable).Comparable() {
			continue
		}
		if matches := existing[entry.Runnable]; len(matches) > 0 {
			next[i] = matches[0]
			existing[entry.Runnable] = matches[1:]
		}
	}
	for _, unmatched := range existing {
		removed = append(removed, unmatched...)
	}
	return next, removed
}

func (r *Runner[T]) applyConfig(ctx context.Context, cfg *Config[T]) error {
	next, removed := matchChildren(r.children, cfg.Entries)
	stopChildren(removed)

	retained := make([]RunnableEntry[T], 0, len(next))
	for i, c := range next {
		if c != nil {
			retained = append(retained, RunnableEntry[T]{Runnable: c.runnable, Config: cfg.Entries[i].Config})
		}
	}

	r.children = next
	r.startChildren(ctx, cfg.Entries)
	r.configMu.Lock()
	r.setConfig(cfg)
	r.configMu.Unlock()

	return r.reloadChildren(ctx, retained)
}

// reloadChildren applies each retained child's configuration in the new
// order, reporting all reload failures together.
func (r *Runner[T]) reloadChildren(ctx context.Context, entries []RunnableEntry[T]) error {
	var canceled error
	var errs []error
	for _, entry := range entries {
		logger := r.logger.With("runnable", entry.Runnable.String())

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
				if isCancellation(err) {
					canceled = err
					continue
				}
				logger.Error("Child runnable reload failed", "error", err)
				errs = append(errs, fmt.Errorf("%s: %w", entry.Runnable.String(), err))
			}
		} else {
			logger.Warn("Child runnable does not implement Reloadable or ReloadableWithConfig")
		}
	}
	if len(errs) == 0 {
		return canceled
	}
	return errors.Join(append(errs, canceled)...)
}
