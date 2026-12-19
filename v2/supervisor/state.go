package supervisor

import (
	"context"
	"sync"
)

// State names a phase of a single Run.
type State string

const (
	Idle     State = "idle"
	Starting State = "starting"
	Running  State = "running"
	Stopping State = "stopping"
	Stopped  State = "stopped"
	Failed   State = "failed"
)

// Stateful services support both immediate reads and observation.
type Stateful interface {
	State() State
	Watch(context.Context, chan<- State) error
}

// Monitor is a zero-value-ready publisher for services. A single lifecycle
// owner sets the state. Observers never hold the lock while sending.
type Monitor struct {
	mu      sync.Mutex
	state   State
	changed chan struct{}
}

func (m *Monitor) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == "" {
		return Idle
	}
	return m.state
}

func (m *Monitor) Set(state State) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == state {
		return
	}
	m.state = state
	if m.changed != nil {
		close(m.changed)
		m.changed = nil
	}
}

// Finish publishes the terminal state after cleanup.
func (m *Monitor) Finish(err error) {
	if err != nil {
		m.Set(Failed)
	} else {
		m.Set(Stopped)
	}
}

// Watch sends the initial state and then the latest state after changes.
// Slow consumers can miss intermediate phases. Watch returns after delivering
// a terminal state or on cancellation. Only the caller may close out, after
// all calls writing to that channel return.
func (m *Monitor) Watch(ctx context.Context, out chan<- State) error {
	for {
		// Take the snapshot and subscribe under the same lock.
		m.mu.Lock()
		if m.changed == nil {
			m.changed = make(chan struct{})
		}
		state, changed := m.state, m.changed
		m.mu.Unlock()
		if state == "" {
			state = Idle
		}
		select {
		case out <- state:
		case <-ctx.Done():
			return ctx.Err()
		}
		if state == Stopped || state == Failed {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
