// Package supervisor runs services in order and shuts them down in reverse.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	monitor  Monitor
	cfg      Config
	mu       sync.Mutex
	services []Runnable
	started  bool
	ready    chan struct{}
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

func (s *Supervisor) Add(r Runnable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		panic("registration after Run")
	}
	s.services = append(s.services, r)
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
	for i, r := range s.services {
		select {
		case <-ctx.Done():
			return s.stop(children)
		case <-exits:
			return s.stop(children)
		default:
		}
		s.cfg.Logger.Debug("starting service", "index", i)
		children = append(children, launch(ctx, r, exits))
		if gate, ok := r.(Ready); ok {
			select {
			case <-ctx.Done():
				return s.stop(children)
			case <-exits:
				err := s.stop(children)
				if err == nil && ctx.Err() == nil {
					return fmt.Errorf("service exited before startup completed at %d", i)
				}
				return err
			case <-deadline(s.cfg.StartupTimeout):
				return errors.Join(fmt.Errorf("startup %d: %w", i, context.DeadlineExceeded), s.stop(children))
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
	timeout := deadline(s.cfg.ShutdownTimeout)
	var errs []error
	for i := len(children) - 1; i >= 0; i-- {
		c := children[i]
		c.cancel()
		select {
		case <-c.done:
			if c.err != nil {
				errs = append(errs, fmt.Errorf("service %d: %w", i, c.err))
			}
		case <-timeout:
			for _, pending := range children[:i] {
				pending.cancel()
			}
			return errors.Join(append(errs, fmt.Errorf("shutdown %d: %w", i, context.DeadlineExceeded))...)
		}
	}
	return errors.Join(errs...)
}

func (s *Supervisor) State() State { return s.monitor.State() }
func (s *Supervisor) Watch(ctx context.Context, out chan<- State) error {
	return s.monitor.Watch(ctx, out)
}
