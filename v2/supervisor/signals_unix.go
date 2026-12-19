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
// Nested supervisors use Run and never subscribe to process signals.
func (s *Supervisor) RunWithSignals(ctx context.Context) error {
	run, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	done := make(chan error, 1)
	go func() { done <- s.Run(run) }()
	select {
	case err := <-done:
		return err
	case <-s.Ready():
	}
	for {
		select {
		case err := <-done:
			return err
		case <-hup:
			if err := s.Reload(run); err != nil {
				s.cfg.Logger.Error("reload failed", "error", err)
			}
		}
	}
}
