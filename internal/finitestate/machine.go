package finitestate

import (
	"context"
	"log/slog"
	"time"

	"github.com/robbyt/go-fsm/v2"
	"github.com/robbyt/go-fsm/v2/hooks"
	"github.com/robbyt/go-fsm/v2/hooks/broadcast"
	"github.com/robbyt/go-fsm/v2/transitions"
)

const (
	StatusNew       = transitions.StatusNew
	StatusBooting   = transitions.StatusBooting
	StatusRunning   = transitions.StatusRunning
	StatusReloading = transitions.StatusReloading
	StatusStopping  = transitions.StatusStopping
	StatusStopped   = transitions.StatusStopped
	StatusError     = transitions.StatusError
	StatusUnknown   = transitions.StatusUnknown
)

// typicalTransitions is a set of standard transitions for a finite state machine.
var typicalTransitions = transitions.Typical

// Machine wraps go-fsm v2 to provide a simplified API with broadcast support.
type Machine struct {
	*fsm.Machine
	broadcastManager *broadcast.Manager
}

// GetStateChan returns a channel that emits the state whenever it changes.
// The current state is sent immediately. The channel is closed when the
// provided context is canceled.
// A 5-second broadcast timeout prevents slow consumers from blocking state updates.
func (s *Machine) GetStateChan(ctx context.Context) <-chan string {
	return s.GetStateChanWithBuffer(ctx, 1)
}

// GetStateChanWithBuffer delivers the current state first, then transitions.
// A size of zero allows the first receiver to arrive after this call returns.
func (s *Machine) GetStateChanWithBuffer(ctx context.Context, size int) <-chan string {
	wrappedCh := make(chan string, size)

	userCh, err := s.broadcastManager.GetStateChan(ctx, broadcast.WithTimeout(5*time.Second))
	if err != nil {
		close(wrappedCh)
		return wrappedCh
	}

	currentState := s.GetState()
	if size > 0 {
		wrappedCh <- currentState
	}

	go func() {
		defer close(wrappedCh)
		if size == 0 {
			select {
			case wrappedCh <- currentState:
			case <-ctx.Done():
				return
			}
		}
		for state := range userCh {
			select {
			case wrappedCh <- state:
			case <-ctx.Done():
				return
			}
		}
	}()

	return wrappedCh
}

// newMachine creates a new finite state machine with the specified logger and transitions.
func newMachine(handler slog.Handler, t *transitions.Config) (*Machine, error) {
	registry, err := hooks.NewRegistry(
		hooks.WithLogHandler(handler),
		hooks.WithTransitions(t),
	)
	if err != nil {
		return nil, err
	}

	broadcastManager := broadcast.NewManager(handler)

	err = registry.RegisterPostTransitionHook(hooks.PostTransitionHookConfig{
		Name:   "broadcast",
		From:   []string{"*"},
		To:     []string{"*"},
		Action: broadcastManager.BroadcastHook,
	})
	if err != nil {
		return nil, err
	}

	f, err := fsm.New(
		StatusNew,
		t,
		fsm.WithLogHandler(handler),
		fsm.WithCallbackRegistry(registry),
	)
	if err != nil {
		return nil, err
	}

	return &Machine{
		Machine:          f,
		broadcastManager: broadcastManager,
	}, nil
}

// NewTypicalFSM creates a new finite state machine with standard transitions.
func NewTypicalFSM(handler slog.Handler) (*Machine, error) {
	return newMachine(handler, typicalTransitions)
}
