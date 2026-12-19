package supervisor

import (
	"context"
	"sync"
)

// State names a phase of a single Run.
type State string

const (
	Idle      State = "idle"
	Starting  State = "starting"
	Running   State = "running"
	Reloading State = "reloading"
	Stopping  State = "stopping"
	Stopped   State = "stopped"
	Failed    State = "failed"
)

// Stateful services support both immediate reads and observation.
type Stateful interface {
	State() State
	Watch(context.Context, chan<- State) error
}

// Status describes the current phase and the result of the last operation.
// Ready describes availability now. Ready() is the one-time startup gate.
type Status struct {
	State     State
	Ready     bool
	LastError error
}

// Monitor publishes status for a service. Its zero value is idle. One lifecycle
// owner sets the state. Observers never hold the lock while sending.
type Monitor struct {
	mu      sync.Mutex
	status  Status
	changed chan struct{}
}

func (m *Monitor) State() State { return m.Status().State }

func (m *Monitor) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.State == "" {
		return Status{State: Idle}
	}
	return m.status
}

// Set publishes a lifecycle phase. Use Finish for terminal failures.
func (m *Monitor) Set(state State) {
	m.publish(Status{State: state, Ready: state == Running})
}

// Report records an operation result without changing a working service's
// availability. A late result cannot overwrite a shutdown or terminal state.
func (m *Monitor) Report(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.State == Running {
		m.status.LastError = err
	}
}

func (m *Monitor) publish(next Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	previous := m.status.State
	m.status = next
	if previous != next.State && m.changed != nil {
		close(m.changed)
		m.changed = nil
	}
}

// Finish publishes the terminal state after cleanup.
func (m *Monitor) Finish(err error) {
	if err != nil {
		m.publish(Status{State: Failed, LastError: err})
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
		state, changed := m.status.State, m.changed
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
