// Package group serializes membership changes. Only Run touches the live map.
package group

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

type Spec struct {
	Revision string
	New      func() supervisor.Runnable
}

type update struct {
	desired map[string]Spec
	result  chan error
}

type child struct {
	stopping bool
	service  supervisor.Runnable
	id       string
	spec     Spec
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
}

type Group struct {
	Restart  *Policy
	retries  chan *retry
	pending  map[string]*retry
	failures map[string][]time.Time

	snapshot          atomic.Pointer[map[string]supervisor.Runnable]
	monitor           supervisor.Monitor
	startup, shutdown time.Duration
	started           atomic.Bool
	ready, done       chan struct{}
	requests          chan update
	exits             chan *child
	live              map[string]*child
}

func New(startup, shutdown time.Duration) *Group {
	if startup <= 0 {
		startup = 10 * time.Second
	}
	if shutdown <= 0 {
		shutdown = 5 * time.Second
	}
	return &Group{
		startup: startup, shutdown: shutdown,
		ready: make(chan struct{}), done: make(chan struct{}),
		requests: make(chan update), exits: make(chan *child),
		live: make(map[string]*child), retries: make(chan *retry),
		pending: make(map[string]*retry), failures: make(map[string][]time.Time),
	}
}

func (g *Group) Ready() <-chan struct{} { return g.ready }

// Once accepted the run loop owns the operation and always replies. The
// submitting context must never determine the lifetime of a new service.
func (g *Group) Apply(ctx context.Context, desired map[string]Spec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-g.ready:
	default:
		return supervisor.ErrNotRunning
	}
	req := update{desired: desired, result: make(chan error, 1)}
	select {
	case g.requests <- req:
		return <-req.result
	case <-ctx.Done():
		return ctx.Err()
	case <-g.done:
		return supervisor.ErrNotRunning
	}
}

func (g *Group) Run(ctx context.Context) (result error) {
	if !g.started.CompareAndSwap(false, true) {
		return errors.New("group already started")
	}
	g.monitor.Set(supervisor.Starting)
	defer func() { g.monitor.Finish(result) }()
	g.monitor.Set(supervisor.Running)
	close(g.ready)
	var failure error
loop:
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			break loop
		case req := <-g.requests:
			err := g.apply(ctx, req.desired)
			g.publish()
			g.monitor.Report(err)
			req.result <- err
		case c := <-g.exits:
			if g.live[c.id] != c {
				continue
			}
			delete(g.live, c.id)
			g.publish()
			// A teardown error after a timed-out removal is not a crash.
			if c.stopping || c.err == nil {
				g.forget(c.id)
				continue
			}
			if g.Restart == nil {
				failure = fmt.Errorf("%s: %w", c.id, c.err)
				break loop
			}
			g.retry(c.id, c.spec, c.err)
		case ticket := <-g.retries:
			if g.pending[ticket.id] != ticket || ctx.Err() != nil {
				continue
			}
			delete(g.pending, ticket.id)
			err := g.start(ctx, ticket.id, ticket.spec)
			if err != nil && g.live[ticket.id] == nil {
				g.retry(ticket.id, ticket.spec, err)
			} else if len(g.pending) == 0 {
				g.monitor.Report(err)
			}
			g.publish()
		}
	}
	g.monitor.Set(supervisor.Stopping)
	close(g.done)
	for id := range g.pending {
		g.forget(id)
	}
	defer g.publish()
	return errors.Join(failure, g.stop(g.live))
}

func (g *Group) retry(id string, spec Spec, cause error) {
	if err := g.schedule(id, spec, cause); err != nil {
		g.monitor.Report(err)
	} else {
		g.monitor.Report(fmt.Errorf("restarting %s: %w", id, cause))
	}
}

// A running child and a scheduled restart both represent a desired ID.
func diff(live map[string]*child, pending map[string]*retry, desired map[string]Spec) (map[string]*child, map[string]Spec) {
	removed := make(map[string]*child)
	additions := make(map[string]Spec)
	for id, c := range live {
		if next, ok := desired[id]; !ok || next.Revision != c.spec.Revision || c.stopping {
			removed[id] = c
		}
	}
	for id, spec := range desired {
		if live[id] != nil && removed[id] == nil {
			continue
		}
		if t := pending[id]; t != nil && t.spec.Revision == spec.Revision {
			continue
		}
		additions[id] = spec
	}
	return removed, additions
}

func (g *Group) apply(ctx context.Context, desired map[string]Spec) error {
	removed, additions := diff(g.live, g.pending, desired)
	for id, t := range g.pending {
		if next, ok := desired[id]; !ok || next.Revision != t.spec.Revision {
			g.forget(id)
		}
	}
	for id := range removed {
		g.forget(id)
	}
	if err := g.stop(removed); err != nil {
		return err
	}
	var errs []error
	for id := range g.pending {
		errs = append(errs, fmt.Errorf("%s awaiting restart: %w", id, supervisor.ErrBusy))
	}
	for id, spec := range additions {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := g.start(ctx, id, spec); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (g *Group) start(ctx context.Context, id string, spec Spec) error {
	r := spec.New()
	if r == nil {
		return errors.New("nil service")
	}
	run, cancel := context.WithCancel(ctx)
	c := &child{service: r, id: id, spec: spec, done: make(chan struct{}), cancel: cancel}
	g.live[id] = c
	go func() {
		defer cancel()
		c.err = r.Run(run)
		if c.err == run.Err() { //nolint:errorlint // Keep wrapped teardown errors.
			c.err = nil
		}
		close(c.done)
		// A canceled child can outlive stop's deadline. The group still
		// needs its exit to retire that instance from the live snapshot.
		select {
		case g.exits <- c:
		case <-g.done:
		}
	}()
	gate, ok := r.(supervisor.Ready)
	if !ok {
		return nil
	}
	var err error
	select {
	case <-gate.Ready():
		return nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(g.startup):
		err = fmt.Errorf("startup: %w", context.DeadlineExceeded)
	case <-c.done:
		if c.err == nil {
			err = errors.New("exited before ready")
		}
	}
	return errors.Join(err, g.stop(map[string]*child{id: c}))
}

func (g *Group) stop(children map[string]*child) error {
	if len(children) == 0 {
		return nil
	}
	timeout := time.NewTimer(g.shutdown)
	defer timeout.Stop()
	for _, c := range children {
		c.stopping = true
		c.cancel()
	}
	var errs []error
	for id, c := range children {
		select {
		case <-c.done:
			delete(g.live, id)
			if c.err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", id, c.err))
			}
		case <-timeout.C:
			return errors.Join(append(errs, fmt.Errorf("stopping %s: %w", id, context.DeadlineExceeded))...)
		}
	}
	return errors.Join(errs...)
}

func (g *Group) State() supervisor.State { return g.monitor.State() }
func (g *Group) Watch(ctx context.Context, out chan<- supervisor.State) error {
	return g.monitor.Watch(ctx, out)
}

func (g *Group) publish() {
	entries := make(map[string]supervisor.Runnable, len(g.live))
	for id, c := range g.live {
		entries[id] = c.service
	}
	g.snapshot.Store(&entries)
}

// Services is a read-only view. The owner replaces the map after each update.
func (g *Group) Services() map[string]supervisor.Runnable {
	if entries := g.snapshot.Load(); entries != nil {
		return *entries
	}
	return nil
}

func (g *Group) States() map[string]supervisor.State {
	states := make(map[string]supervisor.State)
	for id, service := range g.Services() {
		if s, ok := service.(supervisor.Stateful); ok {
			states[id] = s.State()
		}
	}
	return states
}

func (g *Group) Status() supervisor.Status { return g.monitor.Status() }
