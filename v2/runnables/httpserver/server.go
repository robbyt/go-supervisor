// Package httpserver runs a net/http handler under context cancellation.
package httpserver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// Config identifies one listener. Change Revision when changing a handler.
type Config struct {
	Addr     string
	Handler  http.Handler
	Revision string
}

type Runner struct {
	cfg   Config
	ready chan struct{}
}

func New(cfg Config) *Runner             { return &Runner{cfg: cfg, ready: make(chan struct{})} }
func (r *Runner) Ready() <-chan struct{} { return r.ready }
func (r *Runner) Run(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", r.cfg.Addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: r.cfg.Handler, BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	close(r.ready)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err := srv.Shutdown(drain)
		if serveErr := <-done; !errors.Is(serveErr, http.ErrServerClosed) {
			return errors.Join(err, serveErr)
		}
		return err
	}
}
