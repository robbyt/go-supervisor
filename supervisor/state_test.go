package supervisor

import (
	"context"
	"errors"
	"testing"
)

func TestWatch(t *testing.T) {
	var m Monitor
	slow, fast := make(chan State), make(chan State, 1)
	done := make(chan error, 2)
	for _, ch := range []chan State{slow, fast} {
		go func() { done <- m.Watch(t.Context(), ch) }()
		if state := receive(t, ch); state != Idle {
			t.Fatal(state)
		}
	}
	m.Set(Starting)
	if state := receive(t, fast); state != Starting {
		t.Fatal(state)
	}
	for range 100 {
		m.Set(Running)
		m.Set(Stopping)
	}
	m.Set(Stopped)
	for _, ch := range []chan State{slow, fast} {
		for receive(t, ch) != Stopped {
		}
	}
	for range 2 {
		if err := receive(t, done); err != nil {
			t.Fatal(err)
		}
	}
	close(slow)
	close(fast)
}

func TestWatchCancellation(t *testing.T) {
	var m Monitor
	for _, capacity := range []int{0, 1} {
		ctx, cancel := context.WithCancel(t.Context())
		ch := make(chan State, capacity)
		done := make(chan error, 1)
		go func() { done <- m.Watch(ctx, ch) }()
		cancel()
		if !errors.Is(receive(t, done), context.Canceled) {
			t.Fatal("expected cancellation")
		}
		close(ch)
	}
}

func TestStatus(t *testing.T) {
	var m Monitor
	m.Set(Running)
	problem := errors.New("rejected")
	m.Report(problem)
	if st := m.Status(); !st.Ready || st.State != Running || !errors.Is(st.LastError, problem) {
		t.Fatal(st)
	}
	m.Report(nil)
	if m.Status().LastError != nil {
		t.Fatal("did not clear error")
	}
	m.Finish(problem)
	m.Report(nil)
	if st := m.Status(); st.Ready || st.State != Failed || !errors.Is(st.LastError, problem) {
		t.Fatal(st)
	}
}
