package group

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

type task func(context.Context) error

func (f task) Run(ctx context.Context) error { return f(ctx) }

func TestRestartBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New(0, 0)
		g.Restart = &Policy{Limit: 2, Initial: time.Second, Max: 2 * time.Second, Window: time.Minute}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- g.Run(ctx) }()
		<-g.Ready()
		var attempts, siblings atomic.Int32
		crash := errors.New("crashed")
		desired := map[string]Spec{
			"web": {New: func() supervisor.Runnable {
				attempts.Add(1)
				return task(func(context.Context) error { return crash })
			}},
			"web:stop": {New: func() supervisor.Runnable {
				siblings.Add(1)
				return task(func(ctx context.Context) error { <-ctx.Done(); return nil })
			}},
		}
		if err := g.Apply(ctx, desired); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatal(attempts.Load())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatal("missing backoff")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if attempts.Load() != 3 || siblings.Load() != 1 || len(g.Services()) != 1 {
			t.Fatalf("restarts %d siblings %d", attempts.Load(), siblings.Load())
		}
		if !errors.Is(g.Status().LastError, crash) {
			t.Fatal(g.Status())
		}
		desired["web"] = desired["web:stop"]
		if err := g.Apply(ctx, desired); err != nil {
			t.Fatal(err)
		}
		if g.Status().LastError != nil || len(g.Services()) != 2 {
			t.Fatal("no recovery")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestStaleRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New(0, 0)
		g.Restart = &Policy{Initial: time.Second}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- g.Run(ctx) }()
		<-g.Ready()
		calls := 0
		spec := Spec{New: func() supervisor.Runnable {
			calls++
			return task(func(context.Context) error { return errors.New("failed") })
		}}
		if err := g.Apply(ctx, map[string]Spec{"a": spec}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if err := g.Apply(ctx, nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if calls != 1 {
			t.Fatal("revived stale service")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestTimedOutRemovalDoesNotRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New(0, time.Second)
		g.Restart = &Policy{Initial: time.Second}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- g.Run(ctx) }()
		<-g.Ready()

		drain, release := context.WithCancel(t.Context())
		defer release()
		starts := 0
		desired := map[string]Spec{"web": {New: func() supervisor.Runnable {
			starts++
			if starts == 1 {
				return task(func(ctx context.Context) error {
					<-ctx.Done()
					<-drain.Done()
					return errors.New("late teardown failure")
				})
			}
			return task(func(ctx context.Context) error { <-ctx.Done(); return nil })
		}}}
		if err := g.Apply(ctx, desired); err != nil {
			t.Fatal(err)
		}
		if err := g.Apply(ctx, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("removal: %v", err)
		}
		// The canceled instance cannot satisfy even a same-revision request.
		if err := g.Apply(ctx, desired); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("reapply during teardown: %v", err)
		}
		release()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if starts != 1 || len(g.Services()) != 0 {
			t.Fatalf("after teardown: %d starts, %d live", starts, len(g.Services()))
		}
		if err := g.Apply(ctx, desired); err != nil || starts != 2 {
			t.Fatalf("explicit restart: %d starts, error %v", starts, err)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestShutdownDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New(0, time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- g.Run(ctx) }()
		<-g.Ready()
		release := make(chan struct{})
		defer close(release)
		spec := Spec{New: func() supervisor.Runnable { return task(func(context.Context) error { <-release; return nil }) }}
		if err := g.Apply(ctx, map[string]Spec{"a": spec}); err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
}

func TestDiff(t *testing.T) {
	old := map[string]*child{"web": {spec: Spec{Revision: "old"}}, "keep": {}}
	desired := map[string]Spec{"web": {Revision: "new"}, "web:stop": {}, "keep": {}}
	removed, add := diff(old, nil, desired)
	if len(removed) != 1 || removed["web"] != old["web"] || len(add) != 2 || add["web"].Revision != "new" {
		t.Fatal(removed, add)
	}
	if _, ok := add["web:stop"]; !ok {
		t.Fatal("lost real ID")
	}
}
