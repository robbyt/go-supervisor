// Package httpserver runs a net/http handler under context cancellation.
package httpserver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

// Config identifies one listener. Change Revision when changing a handler.
type Config struct {
	Addr     string
	Handler  http.Handler
	Revision string
}

type Runner struct {
	monitor supervisor.Monitor
	cfg     Config
	ready   chan struct{}
}

func New(cfg Config) *Runner             { return &Runner{cfg: cfg, ready: make(chan struct{})} }
func (r *Runner) Ready() <-chan struct{} { return r.ready }
func (r *Runner) Run(ctx context.Context) (result error) {
	r.monitor.Set(supervisor.Starting)
	defer func() { r.monitor.Finish(result) }()
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", r.cfg.Addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: r.cfg.Handler, BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	r.monitor.Set(supervisor.Running)
	close(r.ready)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		r.monitor.Set(supervisor.Stopping)
		drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err := srv.Shutdown(drain)
		if serveErr := <-done; !errors.Is(serveErr, http.ErrServerClosed) {
			return errors.Join(err, serveErr)
		}
		return err
	}
}

func (r *Runner) State() supervisor.State { return r.monitor.State() }
func (r *Runner) Watch(ctx context.Context, out chan<- supervisor.State) error {
	return r.monitor.Watch(ctx, out)
}

func (r *Runner) Status() supervisor.Status { return r.monitor.Status() }
