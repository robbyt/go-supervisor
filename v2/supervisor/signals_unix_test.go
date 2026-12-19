//go:build unix

package supervisor

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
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
	register(t, s, "test", reloadFunc(func(context.Context) error { close(reloaded); return nil }))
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
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}
