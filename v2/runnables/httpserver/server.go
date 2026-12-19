// Package httpserver runs a net/http handler under context cancellation.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

// Config is a value snapshot. Handler must be safe for concurrent requests.
// Revision identifies handler changes in a cluster. Direct Apply always restarts.
type Config struct {
	Addr         string
	Handler      http.Handler
	Revision     string
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration
	DrainTimeout time.Duration
}

func (c Config) Validate() error {
	if c.Addr == "" || c.Handler == nil {
		return errors.New("address and handler are required")
	}
	_, port, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return err
	}
	// Validate the port before draining a live listener. Keep port zero
	// and named TCP services valid, as in net.ListenConfig.Listen.
	if _, err := net.LookupPort("tcp", port); err != nil {
		return err
	}
	if c.ReadTimeout < 0 || c.WriteTimeout < 0 || c.IdleTimeout < 0 || c.DrainTimeout < 0 {
		return errors.New("negative HTTP timeout")
	}
	return nil
}

// Runner is single-use. Its run loop owns listener changes and shutdown.
type Runner struct {
	initial     Config
	load        Loader
	started     atomic.Bool
	ready, done chan struct{}
	updates     chan update
	applying    sync.Mutex
	monitor     supervisor.Monitor
	current     atomic.Pointer[instance]
}

func New(cfg Config) *Runner {
	return &Runner{initial: cfg, ready: make(chan struct{}), done: make(chan struct{}), updates: make(chan update)}
}

func (r *Runner) Ready() <-chan struct{}    { return r.ready }
func (r *Runner) State() supervisor.State   { return r.monitor.State() }
func (r *Runner) Status() supervisor.Status { return r.monitor.Status() }
func (r *Runner) Watch(ctx context.Context, out chan<- supervisor.State) error {
	return r.monitor.Watch(ctx, out)
}

// ListenAddr is empty while no listener is available.
func (r *Runner) ListenAddr() string {
	if i := r.current.Load(); i != nil {
		return i.addr
	}
	return ""
}

func (r *Runner) Run(ctx context.Context) (result error) {
	if !r.started.CompareAndSwap(false, true) {
		return errors.New("server already started")
	}
	defer close(r.done)
	defer func() { r.monitor.Finish(result) }()
	r.monitor.Set(supervisor.Starting)
	cfg := r.initial
	if r.load != nil {
		next, err := r.load(ctx)
		if err != nil {
			return err
		}
		cfg = next
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	inst, err := listen(ctx, cfg)
	if err != nil {
		return err
	}
	r.current.Store(inst)
	r.monitor.Set(supervisor.Running)
	close(r.ready)
	for {
		select {
		case <-ctx.Done():
			r.monitor.Set(supervisor.Stopping)
			r.current.Store(nil)
			return inst.shutdown(ctx)
		case err := <-inst.done:
			r.current.Store(nil)
			return fmt.Errorf("serving %s: %w", inst.addr, err)
		case req := <-r.updates:
			r.monitor.Set(supervisor.Reloading)
			r.current.Store(nil)
			err = inst.shutdown(ctx)
			if err == nil && ctx.Err() != nil {
				req.result <- supervisor.ErrNotRunning
				return nil
			}
			if err == nil {
				inst, err = listen(ctx, req.cfg)
			}
			if err != nil {
				req.result <- err
				return err
			}
			r.current.Store(inst)
			r.monitor.Set(supervisor.Running)
			req.result <- nil
		}
	}
}

type instance struct {
	addr   string
	server *http.Server
	drain  time.Duration
	done   chan error
}

func listen(ctx context.Context, c Config) (*instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", c.Addr)
	if err != nil {
		return nil, err
	}
	if c.ReadTimeout == 0 {
		c.ReadTimeout = 15 * time.Second
	}
	if c.WriteTimeout == 0 {
		c.WriteTimeout = 15 * time.Second
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = time.Minute
	}
	srv := &http.Server{
		Handler:      c.Handler,
		BaseContext:  func(net.Listener) context.Context { return ctx },
		ReadTimeout:  c.ReadTimeout,
		WriteTimeout: c.WriteTimeout,
		IdleTimeout:  c.IdleTimeout,
	}
	drain := c.DrainTimeout
	if drain == 0 {
		drain = 30 * time.Second
	}
	i := &instance{addr: ln.Addr().String(), server: srv, drain: drain, done: make(chan error, 1)}
	go func() { i.done <- srv.Serve(ln) }()
	return i, nil
}

func (i *instance) shutdown(ctx context.Context) error {
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), i.drain)
	defer cancel()
	err := i.server.Shutdown(drain)
	if err != nil {
		err = errors.Join(err, i.server.Close())
	}
	if serveErr := <-i.done; !errors.Is(serveErr, http.ErrServerClosed) {
		return errors.Join(err, serveErr)
	}
	return err
}
