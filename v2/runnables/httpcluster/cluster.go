// Package httpcluster applies complete sets of named HTTP servers.
package httpcluster

import (
	"context"
	"fmt"
	"time"

	"github.com/robbyt/go-supervisor/v2/internal/group"
	"github.com/robbyt/go-supervisor/v2/runnables/httpserver"
	"github.com/robbyt/go-supervisor/v2/supervisor"
)

// RestartPolicy applies independently to each server. Defaults are five
// restarts per minute with exponential delay from 100 ms to 30 seconds.
// A negative Limit disables retries.
type RestartPolicy = group.Policy

type Config struct {
	Restart         RestartPolicy
	StartupTimeout  time.Duration
	ShutdownTimeout time.Duration
}

type Runner struct{ group *group.Group }

func New(cfg Config) *Runner {
	g := group.New(cfg.StartupTimeout, cfg.ShutdownTimeout)
	g.Restart = &cfg.Restart
	return &Runner{group: g}
}
func (r *Runner) Run(ctx context.Context) error { return r.group.Run(ctx) }
func (r *Runner) Ready() <-chan struct{}        { return r.group.Ready() }

// Apply replaces the complete desired set. Omission removes a server.
// Valid servers remain live if another cannot start. Empty input stops all.
func (r *Runner) Apply(ctx context.Context, configs map[string]httpserver.Config) error {
	desired := make(map[string]group.Spec, len(configs))
	for id, cfg := range configs {
		if id == "" {
			return fmt.Errorf("invalid server %q", id)
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		// A handler can close over arbitrary values. Revision is the caller's
		// explicit signal for those changes. Listener settings compare by value.
		key := fmt.Sprintf("%q %q %d %d %d %d", cfg.Revision, cfg.Addr, cfg.ReadTimeout, cfg.WriteTimeout, cfg.IdleTimeout, cfg.DrainTimeout)
		desired[id] = group.Spec{
			Revision: key,
			New:      func() supervisor.Runnable { return httpserver.New(cfg) },
		}
	}
	return r.group.Apply(ctx, desired)
}

func (r *Runner) State() supervisor.State { return r.group.State() }
func (r *Runner) Watch(ctx context.Context, out chan<- supervisor.State) error {
	return r.group.Watch(ctx, out)
}

func (r *Runner) States() map[string]supervisor.State { return r.group.States() }

func (r *Runner) Status() supervisor.Status { return r.group.Status() }

// Addresses returns the current bound addresses, including assigned ports.
func (r *Runner) Addresses() map[string]string {
	out := make(map[string]string)
	for id, service := range r.group.Services() {
		if server, ok := service.(*httpserver.Runner); ok {
			if addr := server.ListenAddr(); addr != "" {
				out[id] = addr
			}
		}
	}
	return out
}
