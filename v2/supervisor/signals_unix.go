//go:build unix

package supervisor

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// RunWithSignals is an optional process entry point. SIGINT and SIGTERM
// cancel Run. SIGHUP reloads once startup completes, coalescing bursts.
// Shutdown cancels an active reload without waiting for it to finish.
// Nested supervisors use Run and never subscribe to process signals.
func (s *Supervisor) RunWithSignals(ctx context.Context) error {
	run, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go s.reloadOnSignal(run, hup)
	return s.Run(run)
}

// One worker serializes reloads. The buffered signal channel holds at most
// one pending request during startup or while a reload is in progress.
func (s *Supervisor) reloadOnSignal(ctx context.Context, hup <-chan os.Signal) {
	select {
	case <-ctx.Done():
		return
	case <-s.Ready():
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			if err := s.Reload(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logger.Error("reload failed", "error", err)
			}
		}
	}
}
