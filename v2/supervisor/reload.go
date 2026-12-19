package supervisor

import (
	"context"
	"errors"
	"fmt"
)

var (
	ErrBusy       = errors.New("operation already in progress")
	ErrNotRunning = errors.New("service is not running")
)

// Reloadable reads and applies a fresh configuration. Implementations must
// honor cancellation while loading and report any failure to the caller.
type Reloadable interface{ Reload(context.Context) error }

// Configurable accepts an explicit configuration. Once admitted, an update
// runs to completion under the service lifetime and reports its result.
type Configurable[T any] interface {
	Apply(context.Context, T) error
}

// Reload visits targets in registration order and joins their errors.
// Overlapping requests fail immediately. Shutdown cancels an active reload.
func (s *Supervisor) Reload(ctx context.Context) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.State() != Running {
		s.mu.Unlock()
		return ErrNotRunning
	}
	if s.cancelReload != nil {
		s.mu.Unlock()
		return ErrBusy
	}
	work, cancel := context.WithCancel(ctx)
	s.cancelReload = cancel
	s.mu.Unlock()
	defer func() {
		if work.Err() == nil {
			s.monitor.Report(result)
		}
		cancel()
		s.mu.Lock()
		s.cancelReload = nil
		s.mu.Unlock()
	}()
	var errs []error
	for _, entry := range s.services {
		if err := work.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if r, ok := entry.service.(Reloadable); ok {
			if err := r.Reload(work); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", entry.name, err))
			}
		}
	}
	return errors.Join(errs...)
}
