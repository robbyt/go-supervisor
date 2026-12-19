// Package composite supervises dynamic groups. Use a nested supervisor for a
// fixed list of services with ordered startup and shutdown.
package composite

import (
	"context"
	"fmt"
	"time"

	"github.com/robbyt/go-supervisor/v2/internal/group"
	"github.com/robbyt/go-supervisor/v2/supervisor"
)

// Member describes a service at a particular revision. New must return a
// fresh service promptly. A retained ID and revision reuse the live instance.
type Member struct {
	Revision string
	New      func() supervisor.Runnable
}

type Config struct {
	StartupTimeout  time.Duration
	ShutdownTimeout time.Duration
}

// Runner starts empty. A child failure stops the group and is returned by Run.
type Runner struct{ group *group.Group }

func New(cfg Config) *Runner {
	return &Runner{group: group.New(cfg.StartupTimeout, cfg.ShutdownTimeout)}
}
func (r *Runner) Run(ctx context.Context) error { return r.group.Run(ctx) }
func (r *Runner) Ready() <-chan struct{}        { return r.group.Ready() }
func (r *Runner) State() supervisor.State       { return r.group.State() }
func (r *Runner) Watch(ctx context.Context, out chan<- supervisor.State) error {
	return r.group.Watch(ctx, out)
}
func (r *Runner) States() map[string]supervisor.State { return r.group.States() }

// Apply reconciles the complete membership by ID, stopping removed and
// replaced children before starting additions. Updates have no rollback.
func (r *Runner) Apply(ctx context.Context, members map[string]Member) error {
	desired := make(map[string]group.Spec, len(members))
	for id, m := range members {
		if id == "" || m.New == nil {
			return fmt.Errorf("invalid member %q", id)
		}
		desired[id] = group.Spec(m)
	}
	return r.group.Apply(ctx, desired)
}

func (r *Runner) Status() supervisor.Status { return r.group.Status() }
