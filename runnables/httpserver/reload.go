package httpserver

import (
	"context"
	"errors"
	"fmt"
)

// Reload refreshes the configuration and restarts the server if it changed.
// Concurrent calls and calls outside the Running state are ignored. The
// caller can cancel before dispatch. After dispatch Reload waits for the
// result, even if the caller's context expires.
func (r *Runner) Reload(ctx context.Context) error {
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

	// Leave Run free to shut down while the callback loads the config.
	// Only the event loop can move the FSM out of Running.
	cfg, err := r.loadConfig()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if !r.IsReady() {
		return ErrReloadAbandoned
	}
	if err == nil && cfg.Equal(r.config.Load()) {
		return nil
	}

	req := &reloadReq{cfg: cfg, err: err, result: make(chan error, 1)}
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

// executeReload performs the actual restart sequence with ctx (= Run's runCtx).
// Called only from Run's event loop via handleReload.
func (r *Runner) executeReload(ctx context.Context, newCfg *Config) error {
	logger := r.logger.WithGroup("executeReload")
	logger.Debug("Reloading server with new config")

	r.mutex.Lock()
	defer r.mutex.Unlock()

	if err := r.stopServer(ctx); err != nil && !errors.Is(err, ErrServerNotRunning) {
		reloadErr := fmt.Errorf("failed to stop server during reload: %w", err)
		logger.Debug("Reload failed", "error", reloadErr)
		return reloadErr
	}

	r.setConfig(newCfg)

	if err := r.boot(ctx); err != nil {
		reloadErr := fmt.Errorf("failed to boot server during reload: %w", err)
		logger.Debug("Reload failed", "error", reloadErr)
		return reloadErr
	}
	logger.Debug("Reload completed")
	return nil
}
