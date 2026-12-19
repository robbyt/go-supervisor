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

type Config struct {
	StartupTimeout  time.Duration
	ShutdownTimeout time.Duration
}

type Runner struct{ group *group.Group }

func New(cfg Config) *Runner {
	return &Runner{group: group.New(cfg.StartupTimeout, cfg.ShutdownTimeout)}
}
func (r *Runner) Run(ctx context.Context) error { return r.group.Run(ctx) }
func (r *Runner) Ready() <-chan struct{}        { return r.group.Ready() }

// Apply replaces the complete desired set. Omission removes a server.
// Valid servers remain live if another cannot start. Empty input stops all.
func (r *Runner) Apply(ctx context.Context, configs map[string]httpserver.Config) error {
	desired := make(map[string]group.Spec, len(configs))
	for id, cfg := range configs {
		if id == "" || cfg.Addr == "" || cfg.Handler == nil {
			return fmt.Errorf("invalid server %q", id)
		}
		desired[id] = group.Spec{Revision: cfg.Addr + "\x00" + cfg.Revision, New: func() supervisor.Runnable { return httpserver.New(cfg) }}
	}
	return r.group.Apply(ctx, desired)
}

func (r *Runner) State() supervisor.State { return r.group.State() }
func (r *Runner) Watch(ctx context.Context, out chan<- supervisor.State) error {
	return r.group.Watch(ctx, out)
}

func (r *Runner) States() map[string]supervisor.State { return r.group.States() }
