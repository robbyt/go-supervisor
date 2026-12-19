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
	service supervisor.Runnable
	id      string
	spec    Spec
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

type Group struct {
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
	return &Group{startup: startup, shutdown: shutdown, ready: make(chan struct{}), done: make(chan struct{}), requests: make(chan update), exits: make(chan *child), live: make(map[string]*child)}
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
		return errors.New("group has not started")
	}
	req := update{desired: desired, result: make(chan error, 1)}
	select {
	case g.requests <- req:
		return <-req.result
	case <-ctx.Done():
		return ctx.Err()
	case <-g.done:
		return errors.New("group stopped")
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
			req.result <- err
		case c := <-g.exits:
			if g.live[c.id] != c {
				continue
			}
			delete(g.live, c.id)
			g.publish()
			if c.err != nil {
				failure = fmt.Errorf("%s: %w", c.id, c.err)
				break loop
			}
		}
	}
	g.monitor.Set(supervisor.Stopping)
	close(g.done)
	defer g.publish()
	return errors.Join(failure, g.stop(g.live))
}

func (g *Group) apply(ctx context.Context, desired map[string]Spec) error {
	removed := make(map[string]*child)
	for id, c := range g.live {
		if next, ok := desired[id]; !ok || next.Revision != c.spec.Revision {
			removed[id] = c
		}
	}
	if err := g.stop(removed); err != nil {
		return err
	}
	var errs []error
	for id, spec := range desired {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if g.live[id] == nil {
			if err := g.start(ctx, id, spec); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", id, err))
			}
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
		select {
		case g.exits <- c:
		case <-run.Done():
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
