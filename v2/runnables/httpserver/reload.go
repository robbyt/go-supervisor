package httpserver

import (
	"context"
	"errors"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

// Loader runs on startup and each reload. It must honor cancellation.
type Loader func(context.Context) (Config, error)

// Dynamic adds pull-based reload to an HTTP runner.
type Dynamic struct{ *Runner }

func NewDynamic(load Loader) *Dynamic {
	r := New(Config{})
	r.load = load
	return &Dynamic{Runner: r}
}

func (d *Dynamic) Reload(ctx context.Context) error { return d.update(ctx, d.load) }

// Apply validates the replacement before draining the current listener.
// Cancellation before admission leaves the active listener alone. After
// admission the caller waits for the outcome, even if its context expires.
func (r *Runner) Apply(ctx context.Context, cfg Config) error {
	return r.update(ctx, func(context.Context) (Config, error) { return cfg, nil })
}

type update struct {
	cfg    Config
	result chan error
}

func (r *Runner) update(ctx context.Context, load Loader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !r.applying.TryLock() {
		return supervisor.ErrBusy
	}
	defer r.applying.Unlock()
	if r.State() != supervisor.Running {
		return supervisor.ErrNotRunning
	}
	if load == nil {
		return errors.New("nil loader")
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-r.done:
			cancel()
		case <-work.Done():
		}
	}()
	cfg, err := load(work)
	if work.Err() != nil {
		return work.Err()
	}
	if err == nil {
		err = cfg.Validate()
	}
	if err != nil {
		r.monitor.Report(err)
		return err
	}
	req := update{cfg: cfg, result: make(chan error, 1)}
	select {
	case r.updates <- req:
		return <-req.result
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return supervisor.ErrNotRunning
	}
}
