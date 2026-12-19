package composite

import (
	"context"
	"errors"
	"testing"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

type job func(context.Context) error

func (f job) Run(ctx context.Context) error { return f(ctx) }

func TestMembership(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g := New(Config{})
	done := make(chan error, 1)
	go func() { done <- g.Run(ctx) }()
	<-g.Ready()
	stopped := make(chan struct{})
	count := 0
	desired := map[string]Member{"a": {New: func() supervisor.Runnable {
		count++
		return job(func(ctx context.Context) error { <-ctx.Done(); close(stopped); return nil })
	}}}
	apply := func() {
		t.Helper()
		if err := g.Apply(ctx, desired); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	desired["b"] = Member{New: func() supervisor.Runnable { return supervisor.New(supervisor.Config{}) }}
	apply()
	if count != 1 || g.States()["b"] != supervisor.Running {
		t.Fatal("failed to retain a or start b")
	}
	failed := errors.New("failure")
	trigger := make(chan struct{})
	desired["a"] = Member{Revision: "next", New: func() supervisor.Runnable {
		select {
		case <-stopped:
		default:
			t.Error("overlapping replacement")
		}
		return job(func(context.Context) error { <-trigger; return failed })
	}}
	apply()
	close(trigger)
	if err := <-done; !errors.Is(err, failed) {
		t.Fatal(err)
	}
	if len(g.States()) != 0 {
		t.Fatal("sibling left behind")
	}
}
