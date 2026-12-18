/*
Copyright 2024 Robert Terhaar <robbyt@robbyt.net>

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

const (
	DefaultStartupTimeout = 2 * time.Minute       // Default per-Runnable max timeout for startup
	DefaultStartupInitial = 50 * time.Millisecond // Initial wait time for startup

	// DefaultShutdownTimeout is the TOTAL wall-clock budget for graceful
	// shutdown, shared between per-runnable Stop() calls and the final wait
	// for goroutine completion. If a runnable's Stop() blocks past the
	// remaining budget, its goroutine is abandoned (logged) and shutdown
	// continues. A timeout of 0 disables the deadline.
	DefaultShutdownTimeout = 2 * time.Minute

	// DefaultStateMonitorShutdownTimeout caps how long startStateMonitor waits
	// for its per-runnable monitoring goroutines to exit after the supervisor
	// context is canceled. Hitting this bound logs a Warn and returns; the
	// leaked goroutines remain bounded by the broader Go runtime lifetime.
	// The default matches go-fsm's per-broadcast timeout for symmetry.
	DefaultStateMonitorShutdownTimeout = 5 * time.Second
)

// PIDZero manages multiple "runnables" and handles OS signals for HUP or graceful shutdown.
type PIDZero struct {
	ctx                context.Context
	runnables          []Runnable
	reloadables        []reloadableRunnable
	signalChan         chan os.Signal
	pendingHUP         bool // owned by Run, coalesced until startup completes
	errorChan          chan error
	wg                 sync.WaitGroup
	cancel             context.CancelFunc
	signalListenerOnce sync.Once
	shutdownOnce       sync.Once
	launchMu           sync.Mutex // serializes wg registration and the shutdown snapshot
	launched           int        // length of the launched prefix of runnables
	shuttingDown       bool
	subscribeSignals   []os.Signal
	reloadListener     chan struct{}
	stateSubscribers   map[chan StateMap]StateMap // last delivered snapshot per subscriber
	snapshotMutex      sync.Mutex
	subscriberMutex    sync.Mutex

	startupTimeout              time.Duration
	startupInitial              time.Duration
	shutdownTimeout             time.Duration
	stateMonitorShutdownTimeout time.Duration

	logger *slog.Logger
}

// Option represents a functional option for configuring PIDZero.
type Option func(*PIDZero)

// WithLogHandler sets a custom slog handler for the PIDZero instance.
// For example, to use a custom JSON handler with debug level:
//
//	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})
//	sv := supervisor.New(runnables, supervisor.WithLogHandler(handler))
func WithLogHandler(handler slog.Handler) Option {
	return func(p *PIDZero) {
		if handler != nil {
			p.logger = slog.New(handler.WithGroup("Supervisor"))
		}
	}
}

// WithSignals replaces the OS signals the supervisor subscribes to.
// The supervisor only special-cases SIGINT and SIGTERM (graceful shutdown)
// and SIGHUP (reload all runnables); any other signal in the list is logged
// and otherwise ignored. Subscribing to additional signals is therefore only
// useful for preventing them from reaching the default Go handler.
func WithSignals(signals ...os.Signal) Option {
	return func(p *PIDZero) {
		p.subscribeSignals = signals
	}
}

// WithContext sets a custom context for the PIDZero instance.
// This allows for more granular control over cancellation and timeouts.
func WithContext(ctx context.Context) Option {
	return func(p *PIDZero) {
		if ctx != nil {
			p.ctx, p.cancel = context.WithCancel(ctx)
		}
	}
}

// WithRunnables sets the runnables to be managed by the PIDZero instance.
// Accepts multiple runnables as variadic arguments.
func WithRunnables(runnables ...Runnable) Option {
	return func(p *PIDZero) {
		if len(runnables) > 0 {
			p.runnables = runnables
		}
	}
}

// WithStartupTimeout sets the startup timeout for the PIDZero instance.
func WithStartupTimeout(timeout time.Duration) Option {
	return func(p *PIDZero) {
		if timeout > 0 {
			p.startupTimeout = timeout
		}
	}
}

// WithStartupInitial sets the initial startup delay for the PIDZero instance.
func WithStartupInitial(initial time.Duration) Option {
	return func(p *PIDZero) {
		if initial > 0 {
			p.startupInitial = initial
		}
	}
}

// WithShutdownTimeout sets the TOTAL wall-clock timeout for graceful shutdown.
// The budget bounds both per-runnable Stop() calls and the final wait for
// goroutines to complete. If a runnable's Stop() blocks past the remaining
// budget, its goroutine is abandoned (logged warning) and shutdown
// continues to the next runnable. A timeout of 0 disables the deadline
// (waits indefinitely); negative values are ignored and leave the current
// setting in place.
func WithShutdownTimeout(timeout time.Duration) Option {
	return func(p *PIDZero) {
		if timeout >= 0 {
			p.shutdownTimeout = timeout
		}
	}
}

// WithStateMonitorShutdownTimeout caps how long startStateMonitor waits
// for its per-runnable monitoring goroutines to exit after the supervisor
// context is canceled. If a Stateable runnable's monitoring goroutine
// fails to exit promptly (for example because it is wedged inside
// broadcastState or has a misbehaving GetStateChan implementation), the
// state monitor abandons it and logs a Warn so supervisor shutdown is
// not blocked indefinitely. A timeout of 0 disables the deadline (waits
// indefinitely); negative values are ignored and leave the current
// setting in place.
func WithStateMonitorShutdownTimeout(timeout time.Duration) Option {
	return func(p *PIDZero) {
		if timeout >= 0 {
			p.stateMonitorShutdownTimeout = timeout
		}
	}
}

// New creates a new PIDZero instance with the provided options.
func New(opts ...Option) (*PIDZero, error) {
	// Load the default logger and append the Supervisor group
	logger := slog.Default().WithGroup("Supervisor")

	// Initialize with a background context by default
	ctx, cancel := context.WithCancel(context.Background())

	defaultSignals := []os.Signal{
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGHUP,
	}

	p := &PIDZero{
		runnables:                   []Runnable{},
		signalChan:                  make(chan os.Signal, 1), // OS signals must be buffered
		errorChan:                   make(chan error, 1),     // will be adjusted later
		ctx:                         ctx,
		cancel:                      cancel,
		subscribeSignals:            defaultSignals,
		reloadListener:              make(chan struct{}),
		stateSubscribers:            make(map[chan StateMap]StateMap),
		startupTimeout:              DefaultStartupTimeout,
		startupInitial:              DefaultStartupInitial,
		shutdownTimeout:             DefaultShutdownTimeout,
		stateMonitorShutdownTimeout: DefaultStateMonitorShutdownTimeout,
		logger:                      logger,
	}

	// Apply options
	for _, opt := range opts {
		opt(p)
	}

	if len(p.runnables) == 0 {
		return nil, fmt.Errorf("no runnables provided")
	}
	p.errorChan = make(chan error, len(p.runnables)*2)
	for _, r := range p.runnables {
		if target, ok := r.(reloadableRunnable); ok {
			p.reloadables = append(p.reloadables, target)
		}
	}

	return p, nil
}

// String returns a string representation of the PIDZero instance.
func (p *PIDZero) String() string {
	return fmt.Sprintf("Supervisor<runnables: %d>", len(p.runnables))
}

// Run starts all runnables and listens for OS signals to handle graceful shutdown or reload.
func (p *PIDZero) Run() error {
	p.logger.Debug("Starting...")
	defer func() {
		p.logger.Info("Goodbye!")
	}()
	err := p.run()
	p.Shutdown()

	// All joined services have reported their errors. A service abandoned at
	// the deadline can still send later, so never close or block on this channel.
	n := len(p.errorChan)
	if n == 0 {
		return err
	}
	errs := make([]error, 1, n+1)
	errs[0] = err
	for range n {
		errs = append(errs, <-p.errorChan)
	}
	return errors.Join(errs...)
}

func (p *PIDZero) run() error {
	for i, r := range p.runnables {
		if i > 0 {
			// Catch a signal queued as the previous readiness check completed.
			select {
			case sig := <-p.signalChan:
				p.handleSignal(sig)
			default:
			}
		}
		if !p.launch(r) {
			return nil
		}
		if ready, ok := r.(Readiness); ok {
			if err := p.blockUntilRunnableReady(ready); err != nil {
				if err == p.ctx.Err() { //nolint:errorlint // Only the supervisor's own cancellation is a clean exit.
					return nil
				}
				return err
			}
		}
	}
	return p.reap()
}

// launch registers Run before Shutdown can snapshot the launched prefix or
// wait on the group. No lock is held across a readiness check or Stop call.
func (p *PIDZero) launch(r Runnable) bool {
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	if p.shuttingDown || (p.launched > 0 && p.ctx.Err() != nil) {
		return false
	}
	if p.launched == 0 {
		// Preserve the first launch even for a pre-canceled parent context.
		p.startManagers()
	}
	p.launched++
	p.wg.Go(func() {
		if err := p.startRunnable(r); err != nil {
			p.logger.Error("Runnable exited with error", "runnable", r, "error", err)
			p.errorChan <- err
		}
	})
	return true
}

func (p *PIDZero) startManagers() {
	p.listenForSignals()

	if len(p.reloadables) > 0 {
		p.wg.Go(p.startReloadManager)
	}

	// Start a single state monitor if any runnable reports state
	for _, r := range p.runnables {
		if _, ok := r.(Stateable); ok {
			p.wg.Go(p.startStateMonitor)
			break
		}
	}

	// Start a single shutdown manager if any runnable can trigger shutdown
	for _, r := range p.runnables {
		if _, ok := r.(ShutdownSender); ok {
			p.wg.Go(p.startShutdownManager)
			break
		}
	}
}

// blockUntilRunnableReady polls the Readiness gate until the runnable
// reports it has finished its startup phase, or the startup deadline
// fires, or the supervisor's ctx is cancelled.
func (p *PIDZero) blockUntilRunnableReady(r Readiness) error {
	startupCtx, cancel := context.WithTimeout(p.ctx, p.startupTimeout)
	defer cancel()

	delay := p.startupInitial
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case err := <-p.errorChan:
			return err
		case sig := <-p.signalChan:
			p.handleSignal(sig)
		case <-startupCtx.Done():
			if err := p.ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("timeout waiting for runnable to start: %w", startupCtx.Err())
		case <-timer.C:
			if r.IsReady() {
				return nil
			}
			delay *= 2
			timer.Reset(delay)
		}
	}
}

// Shutdown stops launched runnables in reverse initialization order and waits for
// their goroutines to complete. The configured shutdown timeout is the TOTAL
// wall-clock budget for the entire shutdown, shared between per-runnable
// Stop() calls and the final wait for goroutines. If a runnable's Stop()
// blocks past the remaining budget, its goroutine is abandoned (logged
// warning) and shutdown continues. Abandoned runnable goroutines may keep
// running after Shutdown returns and will be reaped when the process exits.
// A timeout of 0 disables the deadline.
//
// The supervisor's context is cancelled before the Stop loop begins so that
// runnables which watch their runCtx for cancellation can begin teardown
// immediately, rather than waiting for the serial Stop() loop to reach them.
func (p *PIDZero) Shutdown() {
	p.shutdownOnce.Do(func() {
		shutdownStart := time.Now()
		p.logger.Info("Graceful shutdown has been initiated...")
		p.launchMu.Lock()
		p.shuttingDown = true
		launched := p.launched
		p.launchMu.Unlock()
		signal.Stop(p.signalChan) // stop listening for new signals

		// Cancel first so runnables watching runCtx can start teardown
		// before potentially-blocking Stop() calls reach them.
		p.cancel()

		// Compute the wall-clock deadline for the entire shutdown. Zero
		// means no deadline (wait indefinitely).
		var deadline time.Time
		if p.shutdownTimeout > 0 {
			deadline = shutdownStart.Add(p.shutdownTimeout)
		}

		// Stop each runnable in reverse order. Each Stop() runs in its own
		// goroutine so we can bound it by the remaining budget.
		for i := launched - 1; i >= 0; i-- {
			r := p.runnables[i]

			if stateable, ok := r.(Stateable); ok {
				p.logger.Debug("Pre-shutdown state",
					"runnable", r, "state", stateable.GetState())
			}

			runnableStart := time.Now()
			p.logger.Debug("Stopping", "runnable", r)
			stopped := p.stopRunnableBounded(r, deadline, shutdownStart)

			if stopped {
				if stateable, ok := r.(Stateable); ok {
					p.logger.Debug("Post-shutdown state",
						"runnable", r, "state", stateable.GetState())
				}
				p.logger.Debug("Runnable stopped",
					"runnable", r, "duration", time.Since(runnableStart))
			}
		}

		p.logger.Debug("Waiting for runnables to complete...")
		p.waitForGoroutines(deadline, shutdownStart)

		p.logger.Debug("Shutdown complete", "duration", time.Since(shutdownStart))
	})
}

// stopRunnableBounded calls r.Stop() in a goroutine and waits up to the
// remaining budget. Returns true if Stop() completed before the deadline,
// false if the goroutine was abandoned. A zero deadline means no deadline.
func (p *PIDZero) stopRunnableBounded(r Runnable, deadline, shutdownStart time.Time) bool {
	stopDone := make(chan struct{})
	go func() {
		r.Stop()
		close(stopDone)
	}()

	if deadline.IsZero() {
		<-stopDone
		return true
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		p.logger.Warn("Shutdown deadline already exceeded; abandoning Stop()",
			"runnable", r, "elapsed", time.Since(shutdownStart))
		return false
	}

	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-stopDone:
		return true
	case <-timer.C:
		p.logger.Warn("Stop() exceeded shutdown deadline; abandoning goroutine",
			"runnable", r,
			"elapsed", time.Since(shutdownStart),
			"timeout", p.shutdownTimeout)
		return false
	}
}

// waitForGoroutines waits for all runnable goroutines to complete, bounded
// by the remaining budget. A zero deadline waits indefinitely.
func (p *PIDZero) waitForGoroutines(deadline, shutdownStart time.Time) {
	if deadline.IsZero() {
		p.wg.Wait()
		return
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		p.logger.Warn("Shutdown timeout exceeded; not waiting for goroutines",
			"timeout", p.shutdownTimeout,
			"elapsed", time.Since(shutdownStart))
		return
	}

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-done:
		p.logger.Debug("All goroutines completed")
	case <-timer.C:
		p.logger.Warn("Shutdown timeout exceeded waiting for goroutines",
			"timeout", p.shutdownTimeout,
			"elapsed", time.Since(shutdownStart))
	}
}

// SendSignal injects a signal into the supervisor's signal handling loop.
// This is useful for integration testing where OS signals cannot be sent directly,
// or for programmatically triggering signal-based behavior from application code.
// Calls made after shutdown are ignored.
func (p *PIDZero) SendSignal(sig os.Signal) {
	select {
	case p.signalChan <- sig:
	case <-p.ctx.Done():
		p.logger.Warn("SendSignal called after shutdown", "signal", sig)
	}
}

// listenForSignals starts listening for OS signals, sending them to the internal signalChan.
func (p *PIDZero) listenForSignals() {
	p.signalListenerOnce.Do(func() {
		p.logger.Debug("Listening for signals")
		signal.Notify(p.signalChan, p.subscribeSignals...)
	})
}

// startRunnable starts a service and sends any errors to the error channel
func (p *PIDZero) startRunnable(r Runnable) error {
	if stateable, ok := r.(Stateable); ok {
		p.logger.Debug("Initial state", "runnable", r, "state", stateable.GetState())
	}

	// Create a child context for this runnable to prevent cross-cancellation issues
	runCtx, cancel := context.WithCancel(p.ctx)
	defer cancel()

	// Bare context errors represent normal cancellation. A wrapped timeout
	// can be a service's own failed cleanup, even when runCtx is canceled.
	err := r.Run(runCtx)
	if err == context.Canceled || err == context.DeadlineExceeded { //nolint:errorlint // Preserve wrapped and joined failures.
		return nil
	}
	return err
}

func (p *PIDZero) handleSignal(sig os.Signal) {
	switch sig {
	case syscall.SIGINT, syscall.SIGTERM:
		p.cancel()
	case syscall.SIGHUP:
		p.pendingHUP = true
	default:
		p.logger.Debug("Unhandled signal received", "signal", sig)
	}
}

// reap waits for a termination signal, cancellation, or the first service error.
func (p *PIDZero) reap() error {
	for {
		// The readiness loop also consumes signals. Defer SIGHUP until all
		// services are launched, so a failed startup never reloads a later one.
		if p.pendingHUP {
			p.pendingHUP = false
			if len(p.reloadables) > 0 && p.ctx.Err() == nil {
				go p.ReloadAll()
			}
		}
		select {
		case err := <-p.errorChan:
			return err
		case <-p.ctx.Done():
			return nil
		case sig := <-p.signalChan:
			p.handleSignal(sig)
		}
	}
}
