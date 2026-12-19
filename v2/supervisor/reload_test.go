package supervisor

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type reloadFunc func(context.Context) error

func (r reloadFunc) Reload(ctx context.Context) error { return r(ctx) }
func (r reloadFunc) Run(ctx context.Context) error    { <-ctx.Done(); return nil }
func TestReloadResults(t *testing.T) {
	a, b := errors.New("a"), errors.New("b")
	inner := New(Config{})
	register(t, inner, "worker", reloadFunc(func(context.Context) error { return a }))
	s := New(Config{})
	register(t, s, "nested", inner)
	register(t, s, "api", reloadFunc(func(context.Context) error { return b }))
	if !errors.Is(s.Reload(t.Context()), ErrNotRunning) {
		t.Fatal("accepted before startup")
	}
	cancel, done := start(t, s)
	receive(t, s.Ready())
	err := s.Reload(t.Context())
	if !errors.Is(err, a) || !errors.Is(err, b) || !strings.Contains(err.Error(), "nested: worker") {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if !errors.Is(s.Reload(ctx), context.Canceled) {
		t.Fatal("expected cancellation")
	}
	cancel()
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.Reload(t.Context()), ErrNotRunning) {
		t.Fatal("accepted after shutdown")
	}
}

func TestCanceledReloadStatus(t *testing.T) {
	s := New(Config{})
	request, cancelRequest := context.WithCancel(t.Context())
	defer cancelRequest()
	register(t, s, "worker", reloadFunc(func(ctx context.Context) error {
		cancelRequest() // Cancel only the first request, after admission.
		return ctx.Err()
	}))
	stop, done := start(t, s)
	receive(t, s.Ready())
	if err := s.Reload(request); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if st := s.Status(); !st.Ready || !errors.Is(st.LastError, context.Canceled) {
		t.Fatalf("after cancellation: %+v", st)
	}
	if err := s.Reload(t.Context()); err != nil || s.Status().LastError != nil {
		t.Fatalf("after retry: %v, %+v", err, s.Status())
	}
	stop()
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestReloadDuringShutdown(t *testing.T) {
	s := New(Config{})
	entered := make(chan struct{})
	register(t, s, "blocking", reloadFunc(func(ctx context.Context) error { close(entered); <-ctx.Done(); return ctx.Err() }))
	cancel, done := start(t, s)
	receive(t, s.Ready())
	result := make(chan error, 1)
	go func() { result <- s.Reload(t.Context()) }()
	receive(t, entered)
	if !errors.Is(s.Reload(t.Context()), ErrBusy) {
		t.Fatal("silent drop")
	}
	cancel()
	if err := receive(t, result); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
	if st := s.Status(); st.State != Stopped || st.LastError != nil {
		t.Fatalf("shutdown result overwritten: %+v", st)
	}
}

func TestNoReloadTargets(t *testing.T) {
	s := New(Config{})
	cancel, done := start(t, s)
	receive(t, s.Ready())
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}
