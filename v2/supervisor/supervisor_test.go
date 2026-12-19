package supervisor

import (
	"context"
	"errors"
	"testing"
	"time"
)

type service func(context.Context) error

func (f service) Run(ctx context.Context) error { return f(ctx) }

type gated struct {
	service
	ready chan struct{}
}

func (g gated) Ready() <-chan struct{} { return g.ready }
func start(t *testing.T, s Runnable) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	return cancel, done
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

func TestReverseShutdown(t *testing.T) {
	order := make(chan int, 2)
	cleanup := errors.New("cleanup")
	s := New(Config{})
	for i := range 2 {
		r := gated{ready: make(chan struct{})}
		r.service = func(ctx context.Context) error {
			close(r.ready)
			<-ctx.Done()
			order <- i
			if i == 1 {
				return cleanup
			}
			return ctx.Err()
		}
		s.Add(r)
	}
	outer := New(Config{})
	outer.Add(s)
	cancel, done := start(t, outer)
	receive(t, outer.Ready())
	cancel()
	if err := receive(t, done); !errors.Is(err, cleanup) {
		t.Fatal(err)
	}
	if receive(t, order) != 1 || receive(t, order) != 0 {
		t.Fatal("shutdown order")
	}
}

func TestStartup(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "failure", "early exit", "pre-cancel"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{}
			if mode == "timeout" {
				cfg.StartupTimeout = 20 * time.Millisecond
			}
			s := New(cfg)
			entered := make(chan struct{})
			sentinel := errors.New("failed")
			s.Add(gated{func(ctx context.Context) error {
				close(entered)
				switch mode {
				case "failure":
					return sentinel
				case "early exit":
					return nil
				}
				<-ctx.Done()
				return ctx.Err()
			}, make(chan struct{})})
			s.Add(service(func(context.Context) error { t.Error("started downstream"); return nil }))
			if mode == "pre-cancel" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if err := s.Run(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case <-entered:
					t.Fatal("started")
				default:
				}
				return
			}
			cancel, done := start(t, s)
			receive(t, entered)
			if mode == "cancel" {
				cancel()
			}
			err := receive(t, done)
			switch mode {
			case "cancel":
				if err != nil {
					t.Fatal(err)
				}
			case "timeout":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			case "failure":
				if !errors.Is(err, sentinel) {
					t.Fatal(err)
				}
			default:
				if err == nil {
					t.Fatal("expected startup error")
				}
			}
		})
	}
}

func TestBoundedShutdown(t *testing.T) {
	s := New(Config{ShutdownTimeout: 25 * time.Millisecond})
	release := make(chan struct{})
	defer close(release)
	interrupted := make(chan struct{})
	s.Add(service(func(ctx context.Context) error { <-ctx.Done(); close(interrupted); return nil }))
	s.Add(service(func(context.Context) error { <-release; return nil }))
	cancel, done := start(t, s)
	receive(t, s.Ready())
	cancel()
	if err := receive(t, done); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	receive(t, interrupted)
}
