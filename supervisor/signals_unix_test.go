//go:build unix

package supervisor

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestSignals(t *testing.T) {
	// Isolate real process signals from the rest of the suite.
	if os.Getenv("SUPERVISOR_SIGNAL_CHILD") == "" {
		ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
		defer stop()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSignals$")
		cmd.Env = append(os.Environ(), "SUPERVISOR_SIGNAL_CHILD=1")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
		return
	}
	s := New(Config{})
	reloaded := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	register(t, s, "test", reloadFunc(func(ctx context.Context) error {
		close(reloaded)
		<-ctx.Done()
		close(canceled)
		// Simulate an admitted update still finishing after cancellation.
		<-release
		return ctx.Err()
	}))
	done := make(chan error, 1)
	go func() { done <- s.RunWithSignals(t.Context()) }()
	receive(t, s.Ready())
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	receive(t, reloaded)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	receive(t, canceled)
	// RunWithSignals must return while the reload is still blocked.
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestSignalReloadCoalescesBursts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := New(Config{})
		release := make(chan struct{})
		calls := 0
		register(t, s, "test", reloadFunc(func(ctx context.Context) error {
			calls++
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}))
		hup := make(chan os.Signal, 1)
		go s.reloadOnSignal(ctx, hup)
		hup <- syscall.SIGHUP // Queued before startup.
		synctest.Wait()
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("got %d reloads at startup, want 1", calls)
		}
		// Like signal.Notify, drop notifications when the channel is full.
		for range 3 {
			select {
			case hup <- syscall.SIGHUP:
			default:
			}
			synctest.Wait()
		}
		close(release)
		synctest.Wait()
		if calls != 2 {
			t.Fatalf("got %d reloads, want 1 initial and 1 pending", calls)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
