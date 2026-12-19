package group

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

type waiting struct{ entered, ready chan struct{} }

func (w waiting) Run(ctx context.Context) error { close(w.entered); <-ctx.Done(); return ctx.Err() }
func (w waiting) Ready() <-chan struct{}        { return w.ready }

func TestShutdownInterruptsApply(t *testing.T) {
	g := New(time.Minute, time.Second)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- g.Run(ctx) }()
	<-g.Ready()
	w := waiting{make(chan struct{}), make(chan struct{})}
	result := make(chan error, 2)
	go func() {
		result <- g.Apply(ctx, map[string]Spec{"wait": {New: func() supervisor.Runnable { return w }}})
	}()
	<-w.entered
	short, cancel := context.WithTimeout(ctx, time.Millisecond)
	defer cancel()
	if err := g.Apply(short, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	go func() { result <- g.Apply(t.Context(), nil) }()
	stop()
	for range 2 {
		select {
		case err := <-result:
			if err == nil {
				t.Fatal("accepted interrupted update")
			}
		case <-time.After(time.Second):
			t.Fatal("blocked apply")
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
