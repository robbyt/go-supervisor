// Package supervisor runs services in order and shuts them down in reverse.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Runnable owns its work until Run returns. Finish cleanup before returning.
// Cancellation requests shutdown. Return any cleanup failures to the caller.
type Runnable interface{ Run(context.Context) error }

// Ready is optional. Close the channel once dependents can start.
// Ready must return the same channel even if called before Run.
type Ready interface{ Ready() <-chan struct{} }

// Config controls per-service startup and total shutdown time.
// Zero uses two minutes. A negative duration disables that deadline.
type Config struct {
	Logger          *slog.Logger
	StartupTimeout  time.Duration
	ShutdownTimeout time.Duration
}

// Supervisor is single-use. Register services before calling Run.
type Supervisor struct {
	cancelReload context.CancelFunc
	monitor      Monitor
	cfg          Config
	mu           sync.Mutex
	services     []registration
	started      bool
	ready        chan struct{}
}

func New(cfg Config) *Supervisor {
	if cfg.StartupTimeout == 0 {
		cfg.StartupTimeout = 2 * time.Minute
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 2 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Supervisor{cfg: cfg, ready: make(chan struct{})}
}

type registration struct {
	name    string
	service Runnable
}

// Add appends a service in startup order. The name is its stable identity.
func (s *Supervisor) Add(name string, r Runnable) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("cannot add after Run")
	}
	if name == "" || r == nil {
		return errors.New("name and service are required")
	}
	for _, entry := range s.services {
		if entry.name == name {
			return fmt.Errorf("duplicate service %q", name)
		}
	}
	s.services = append(s.services, registration{name, r})
	return nil
}

// States returns a fresh map of observable services. Each read is independent.
func (s *Supervisor) States() map[string]State {
	s.mu.Lock()
	entries := slices.Clone(s.services)
	s.mu.Unlock()
	states := make(map[string]State, len(entries))
	for _, entry := range entries {
		if r, ok := entry.service.(Stateful); ok {
			states[entry.name] = r.State()
		}
	}
	return states
}

func (s *Supervisor) Ready() <-chan struct{} { return s.ready }

type child struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error // published by closing done
}

func launch(parent context.Context, r Runnable, exits chan<- struct{}) *child {
	// Parent cancellation is sequenced by the supervisor in reverse launch order.
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	c := &child{cancel: cancel, done: make(chan struct{})}
	go func() {
		c.err = r.Run(ctx)
		if c.err == ctx.Err() { //nolint:errorlint // Preserve wrapped cleanup errors.
			c.err = nil
		}
		close(c.done)
		select {
		case exits <- struct{}{}:
		default:
		}
	}()
	return c
}

// Run starts services in order. Any service exit or parent cancellation
// initiates shutdown. Run joins all failures observed within the deadline.
func (s *Supervisor) Run(ctx context.Context) (result error) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("supervisor already started")
	}
	s.monitor.Set(Starting)
	defer func() { s.monitor.Finish(result) }()
	s.started = true
	s.mu.Unlock()

	var children []*child
	exits := make(chan struct{}, 1)
	for _, entry := range s.services {
		r := entry.service
		select {
		case <-ctx.Done():
			return s.stop(children)
		case <-exits:
			return s.stop(children)
		default:
		}
		s.cfg.Logger.Debug("starting service", "name", entry.name)
		children = append(children, launch(ctx, r, exits))
		if gate, ok := r.(Ready); ok {
			select {
			case <-ctx.Done():
				return s.stop(children)
			case <-exits:
				err := s.stop(children)
				if err == nil && ctx.Err() == nil {
					return fmt.Errorf("service exited before startup completed at %s", entry.name)
				}
				return err
			case <-deadline(s.cfg.StartupTimeout):
				return errors.Join(fmt.Errorf("startup %s: %w", entry.name, context.DeadlineExceeded), s.stop(children))
			case <-gate.Ready():
			}
		}
	}
	s.monitor.Set(Running)
	close(s.ready)
	select {
	case <-ctx.Done():
	case <-exits:
	}
	return s.stop(children)
}

func deadline(d time.Duration) <-chan time.Time {
	if d < 0 {
		return nil
	}
	return time.After(d)
}

func (s *Supervisor) stop(children []*child) error {
	s.monitor.Set(Stopping)
	s.mu.Lock()
	cancel := s.cancelReload
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	timeout := deadline(s.cfg.ShutdownTimeout)
	var errs []error
shutdown:
	for i := len(children) - 1; i >= 0; i-- {
		c := children[i]
		c.cancel()
		select {
		case <-c.done:
		case <-timeout:
			for _, pending := range children[:i] {
				pending.cancel()
			}
			errs = append(errs, fmt.Errorf("shutdown %s: %w", s.services[i].name, context.DeadlineExceeded))
			break shutdown
		}
	}
	// A stuck dependent must not hide a failure from an earlier service.
	// Closing done publishes err, including for children we could not join.
	for i, c := range children {
		select {
		case <-c.done:
			if c.err != nil {
				errs = append(errs, fmt.Errorf("service %s: %w", s.services[i].name, c.err))
			}
		default:
		}
	}
	return errors.Join(errs...)
}

func (s *Supervisor) State() State { return s.monitor.State() }
func (s *Supervisor) Watch(ctx context.Context, out chan<- State) error {
	return s.monitor.Watch(ctx, out)
}

func (s *Supervisor) Status() Status { return s.monitor.Status() }
