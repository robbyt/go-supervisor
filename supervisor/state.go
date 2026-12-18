/*
Copyright 2024 Robert Terhaar <robbyt@robbyt.net>

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package supervisor

import (
	"context"
	"errors"
	"maps"
	"sync"
	"time"
)

// StateMap is a map of runnable string representation to its current state
type StateMap map[string]string

// GetCurrentState returns the current state of a specific runnable service.
// If the service doesn't implement Stateable, returns "unknown".
func (p *PIDZero) GetCurrentState(r Runnable) string {
	if s, ok := r.(Stateable); ok {
		return s.GetState()
	}
	return "unknown"
}

// GetCurrentStates returns a map of all Stateable runnables and their current states.
func (p *PIDZero) GetCurrentStates() map[Runnable]string {
	states := make(map[Runnable]string)
	for _, r := range p.runnables {
		if s, ok := r.(Stateable); ok {
			states[r] = s.GetState()
		}
	}
	return states
}

// GetStateMap returns each Stateable runnable's current state, keyed by the
// runnable's String() representation. The result is a best-effort, per-runnable
// live read: runnables are iterated sequentially and GetState() is called on
// each, so entries may reflect slightly different moments in time.
//
// Atomicity contract: each individual entry is atomic (a single GetState() call),
// but cross-runnable coherence is NOT guaranteed. If two runnables transition
// concurrently, callers may observe the new value of one and the old value of
// the other. Callers needing a coherent multi-runnable view should call
// GetStateMap once and treat the result as approximate; calling it twice and
// diffing the results is unreliable.
//
// There is no cached layer; each call queries the runnables directly.
func (p *PIDZero) GetStateMap() StateMap {
	out := make(StateMap)
	for _, r := range p.runnables {
		if s, ok := r.(Stateable); ok {
			out[r.String()] = s.GetState()
		}
	}
	return out
}

// AddStateSubscriber adds a channel to the internal list of broadcast targets. It will receive
// the current state immediately (if possible), and will also receive future state changes
// when any runnable's state is updated. A callback function is returned that should be called
// to remove the channel from the list of subscribers when it is no longer needed.
//
// Serialize the initial snapshot with broadcasts, so a subscriber cannot
// miss a transition between reading the state and registering its channel.
// Unsubscribe never needs to wait for a runnable's GetState method.
func (p *PIDZero) AddStateSubscriber(ch chan StateMap) func() {
	p.snapshotMutex.Lock()
	defer p.snapshotMutex.Unlock()
	initial := p.GetStateMap()

	p.subscriberMutex.Lock()
	defer p.subscriberMutex.Unlock()
	p.stateSubscribers[ch] = nil
	select {
	case ch <- maps.Clone(initial):
		p.stateSubscribers[ch] = initial
		p.logger.Debug("Sent initial state to subscriber")
	default:
		p.logger.Warn(
			"Unable to write initial state to channel; next state change will be sent instead",
		)
	}

	return func() {
		p.unsubscribeState(ch)
	}
}

// ErrNilContext is returned by SubscribeStateChanges when the caller
// passes a nil context. Test with errors.Is.
var ErrNilContext = errors.New("context must not be nil")

// SubscribeStateChanges returns a channel that receives a StateMap whenever
// any runnable's state changes. The channel is closed when EITHER ctx is done
// OR the supervisor's own context is canceled, whichever fires first — so
// subscriptions cannot outlive the supervisor even if the caller passes a
// non-canceling context like context.Background().
//
// Returns ErrNilContext if ctx is nil; the returned error is otherwise nil.
func (p *PIDZero) SubscribeStateChanges(ctx context.Context) (<-chan StateMap, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}

	ch := make(chan StateMap, 10)
	unsubCallback := p.AddStateSubscriber(ch)

	go func() {
		select {
		case <-ctx.Done():
		case <-p.ctx.Done():
		}

		// Unsubscribe and close the channel
		unsubCallback()
		close(ch)
	}()

	return ch, nil
}

// unsubscribeState removes a channel from the internal list of broadcast targets.
func (p *PIDZero) unsubscribeState(ch chan StateMap) {
	p.subscriberMutex.Lock()
	defer p.subscriberMutex.Unlock()

	delete(p.stateSubscribers, ch)
}

// broadcastState takes a fresh snapshot for subscribers, including when a
// monitor first subscribes. Serialize reads with delivery so a slow snapshot
// cannot arrive after a newer one. Keep user-owned maps separate from the
// snapshots used to suppress duplicate notifications.
func (p *PIDZero) broadcastState() {
	p.snapshotMutex.Lock()
	defer p.snapshotMutex.Unlock()

	p.subscriberMutex.Lock()
	empty := len(p.stateSubscribers) == 0
	p.subscriberMutex.Unlock()
	if empty {
		return
	}
	current := p.GetStateMap()

	p.subscriberMutex.Lock()
	defer p.subscriberMutex.Unlock()
	for ch, previous := range p.stateSubscribers {
		if maps.Equal(previous, current) {
			continue
		}
		select {
		case ch <- maps.Clone(current):
			p.stateSubscribers[ch] = current
		default:
			p.logger.Warn("Subscriber channel is full; skipping broadcast")
		}
	}
}

// startStateMonitor spawns one goroutine per Stateable runnable. The first
// observation reconciles subscribers that registered before startup. Queries
// still read live state directly from each runnable.
//
// Shutdown: when the supervisor context is canceled, startStateMonitor waits up to
// p.stateMonitorShutdownTimeout (default 5s, configurable via
// WithStateMonitorShutdownTimeout) for its per-runnable goroutines to exit. Healthy
// goroutines exit promptly because their inner select listens on ctx.Done(); the bound
// is a safety net that prevents a misbehaving Stateable from blocking supervisor
// shutdown indefinitely. Hitting the bound logs a Warn and returns. A bound of 0
// disables the deadline (waits indefinitely).
func (p *PIDZero) startStateMonitor() {
	p.logger.Debug("Starting state monitor...")

	var wg sync.WaitGroup
	for _, run := range p.runnables {
		if stateable, ok := run.(Stateable); ok {
			wg.Add(1)
			go p.monitorStateable(run, stateable, &wg)
		}
	}

	<-p.ctx.Done()
	p.logger.Debug("State monitor received context done signal, waiting for monitors to exit...")
	p.boundedWaitOnStateGoroutines(&wg)
}

// monitorStateable consumes state updates from a single Stateable runnable
// and forwards transitions to subscribers. Identical consecutive states are
// deduplicated. Exits when the supervisor context is canceled or the state
// channel closes.
func (p *PIDZero) monitorStateable(r Runnable, s Stateable, wg *sync.WaitGroup) {
	defer wg.Done()

	stateChan := s.GetStateChan(p.ctx)
	lastState, ok := p.consumeInitialState(r, stateChan)
	if !ok {
		return
	}

	p.broadcastState()

	for {
		select {
		case <-p.ctx.Done():
			return
		case state, ok := <-stateChan:
			if !ok {
				return
			}
			if state == lastState {
				p.logger.Debug(
					"Received duplicate state (ignoring)",
					"runnable", r,
					"state", state)
				continue
			}
			p.logger.Debug("State changed",
				"runnable", r,
				"oldState", lastState,
				"state", state)
			lastState = state
			p.broadcastState()
		}
	}
}

// consumeInitialState reads the first value pushed on stateChan after subscription.
// Stateable FSMs emit their current state on subscribe, so this captures the
// runnable's starting state to use as the dedup baseline. Returns ("", false)
// if the supervisor context cancels or the
// channel closes before the first state arrives.
func (p *PIDZero) consumeInitialState(r Runnable, stateChan <-chan string) (string, bool) {
	select {
	case <-p.ctx.Done():
		return "", false
	case state, ok := <-stateChan:
		if !ok {
			return "", false
		}
		p.logger.Debug("Captured initial state", "runnable", r, "state", state)
		return state, true
	}
}

// boundedWaitOnStateGoroutines waits up to p.stateMonitorShutdownTimeout
// for wg to reach zero. Hitting the bound logs a Warn and returns; the
// leaked goroutines remain bound by the broader Go runtime lifetime. A
// timeout of 0 disables the deadline (waits indefinitely). Extracted from
// startStateMonitor for direct testing of the timer.C branch under
// testing/synctest.
func (p *PIDZero) boundedWaitOnStateGoroutines(wg *sync.WaitGroup) {
	if p.stateMonitorShutdownTimeout == 0 {
		wg.Wait()
		p.logger.Debug("State monitor complete.")
		return
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(p.stateMonitorShutdownTimeout)
	defer timer.Stop()
	select {
	case <-done:
		p.logger.Debug("State monitor complete.")
	case <-timer.C:
		p.logger.Warn(
			"State monitor shutdown deadline exceeded; leaking monitor goroutines",
			"timeout", p.stateMonitorShutdownTimeout,
		)
	}
}
