package composite

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/robbyt/go-supervisor/internal/finitestate"
	"github.com/robbyt/go-supervisor/supervisor/lifecycle"
)

// ConfigCallback is the function type signature for the callback used to load initial config, and new config during Reload()
type ConfigCallback[T runnable] func() (*Config[T], error)

type fsm interface {
	GetState() string
	GetStateChan(ctx context.Context) <-chan string
	Transition(state string) error
	TransitionIfCurrentState(state string, targetState string) error
	SetState(state string) error
}

// Each launched child has its own cancellation and completion signals so a
// membership change can stop just the removed children and join their Runs.
type child[T runnable] struct {
	runnable T
	cancel   context.CancelFunc
	done     chan struct{}
}

// Runner implements a component that manages multiple runnables of the same type
// as a single unit. It satisfies the Runnable, Reloadable, and Stateable interfaces.
type Runner[T runnable] struct {
	fsm            fsm
	lc             *lifecycle.StartStop
	configMu       sync.Mutex // Only used for getConfig()
	currentConfig  atomic.Pointer[Config[T]]
	configCallback ConfigCallback[T]

	children []*child[T] // owned by Run, independent of callback-owned config

	reloadMu     sync.Mutex // TryLock drops overlapping reloads, including while the callback runs
	reloadCh     chan *reloadReq[T]
	serverErrors chan error
	logger       *slog.Logger
}

// An unbuffered handoff gives Run sole ownership of FSM transitions and
// guarantees exactly one reply for each request it accepts.
type reloadReq[T runnable] struct {
	cfg    *Config[T]
	err    error
	result chan error
}

// NewRunner creates a new CompositeRunner instance with the provided configuration callback and options.
// Parameters:
//   - configCallback: Required. A function that returns the initial configuration and is called during any reload operations.
//   - opts: Optional. A variadic list of Option functions to customize the Runner behavior.
//
// The configCallback cannot be nil and will be invoked by Run() to load the initial configuration.
func NewRunner[T runnable](
	configCallback ConfigCallback[T],
	opts ...Option[T],
) (*Runner[T], error) {
	logger := slog.Default().WithGroup("composite.Runner")
	r := &Runner[T]{
		lc:             lifecycle.New(),
		currentConfig:  atomic.Pointer[Config[T]]{},
		configCallback: configCallback,
		reloadCh:       make(chan *reloadReq[T]),
		serverErrors:   make(chan error),
		logger:         logger,
	}

	// Apply options, to override defaults if provided
	for _, opt := range opts {
		opt(r)
	}

	// Validate configuration
	if r.configCallback == nil {
		return nil, fmt.Errorf(
			"%w: config callback is required",
			ErrCompositeRunnable,
		)
	}

	// Create FSM after the optional logger has been configured
	fsm, err := finitestate.NewTypicalFSM(r.logger.WithGroup("fsm").Handler())
	if err != nil {
		return nil, fmt.Errorf("unable to create fsm: %w", err)
	}
	r.fsm = fsm

	return r, nil
}

// String returns a string representation of the CompositeRunner instance.
// Inspection-only: reads the cached config directly, so it never triggers
// the user-provided callback. Returns "CompositeRunner<nil>" if no config
// has been loaded yet (call Run or Reload first to populate).
func (r *Runner[T]) String() string {
	cfg := r.currentConfig.Load()
	if cfg == nil {
		return "CompositeRunner<nil>"
	}
	return fmt.Sprintf("CompositeRunner{name: %s, entries: %d}", cfg.Name, len(cfg.Entries))
}

// Run starts all child runnables concurrently and monitors for completion or errors.
// This method blocks until all child runnables are stopped or an error occurs.
func (r *Runner[T]) Run(ctx context.Context) error {
	done := r.lc.Started()
	defer done()

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	// Transition from New to Booting
	if err := r.fsm.Transition(finitestate.StatusBooting); err != nil {
		return fmt.Errorf("failed to transition to Booting state: %w", err)
	}

	cfg, err := r.getConfig()
	if err != nil {
		r.setStateError()
		return fmt.Errorf("%w: %w", ErrConfigMissing, err)
	}
	r.children = make([]*child[T], len(cfg.Entries))
	r.startChildren(runCtx, cfg.Entries)

	// Transition from Booting to Running
	if err := r.fsm.Transition(finitestate.StatusRunning); err != nil {
		r.setStateError()
		stopChildren(r.children)
		return fmt.Errorf("failed to transition to Running state: %w", err)
	}

	if err := r.waitForEvent(runCtx); err != nil {
		return err
	}
	runCancel()

	if err := r.fsm.TransitionIfCurrentState(finitestate.StatusRunning, finitestate.StatusStopping); err != nil {
		// This error is expected if we're already stopping, so only log at debug level
		r.logger.Debug("Not transitioning to Stopping state", "error", err)
	}

	stopChildren(r.children)

	// Transition to Stopped state
	if err := r.fsm.Transition(finitestate.StatusStopped); err != nil {
		r.setStateError()
		return fmt.Errorf("failed to transition to Stopped state: %w", err)
	}

	r.logger.Debug("All child runnables shut down gracefully")
	return nil
}

// Stop signals the runner to shut down and blocks until Run() completes.
func (r *Runner[T]) Stop() {
	r.lc.Stop()
}

// waitForEvent blocks until context cancellation, stop signal, or a child error.
// Reload requests are processed inline via reloadCh so the FSM transition
// Reloading→Running and any child work happen on Run's goroutine, single-
// threaded with Run's lifecycle transitions.
func (r *Runner[T]) waitForEvent(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			r.logger.Debug("Local context canceled")
			return nil
		case <-r.lc.StopCh():
			r.logger.Debug("Stop() called")
			return nil
		case err := <-r.serverErrors:
			r.setStateError()
			stopChildren(r.children)
			return fmt.Errorf("%w: %w", ErrRunnableFailed, err)
		case req := <-r.reloadCh:
			req.result <- r.handleReload(ctx, req)
		}
	}
}

// handleReload runs entirely on Run's goroutine. The caller's context
// controls admission only. Once accepted the work uses the run context.
func (r *Runner[T]) handleReload(ctx context.Context, req *reloadReq[T]) error {
	if err := r.fsm.Transition(finitestate.StatusReloading); err != nil {
		return err
	}
	if req.err != nil {
		r.setStateError()
		return req.err
	}
	err := r.applyConfig(ctx, req.cfg)
	if err != nil {
		if isCancellation(err) {
			r.logger.Debug("Reload aborted by ctx cancellation", "error", err)
			if transErr := r.fsm.TransitionIfCurrentState(
				finitestate.StatusReloading, finitestate.StatusRunning,
			); transErr != nil {
				r.logger.Debug("Could not transition Reloading→Running after ctx-cancel",
					"error", transErr)
			}
			return err
		}
		r.logger.Error("Reload failed", "error", err)
		r.setStateError()
		return err
	}

	if transErr := r.fsm.Transition(finitestate.StatusRunning); transErr != nil {
		r.logger.Error("Failed to transition Reloading→Running", "error", transErr)
		r.setStateError()
		return transErr
	}
	return nil
}

// startChildren fills only the new slots. Wait until every goroutine has
// launched before the parent reports Running.
func (r *Runner[T]) startChildren(ctx context.Context, entries []RunnableEntry[T]) {
	var started sync.WaitGroup
	for i, entry := range entries {
		if r.children[i] != nil {
			continue
		}

		childCtx, cancel := context.WithCancel(ctx)
		c := &child[T]{runnable: entry.Runnable, cancel: cancel, done: make(chan struct{})}
		r.children[i] = c
		started.Add(1)
		go func() {
			defer close(c.done)
			defer cancel()
			started.Done()
			r.startRunnable(childCtx, c.runnable, i)
		}()
	}
	started.Wait()
}

// Internal server timeouts may wrap DeadlineExceeded. Only bare context
// errors are control flow, just as in the top-level supervisor.
func isCancellation(err error) bool {
	return err == context.Canceled || err == context.DeadlineExceeded //nolint:errorlint // Preserve wrapped failures.
}

// startRunnable reports failures directly to the event loop. During reload,
// a retained child's failure waits for the loop to resume. A removed child's
// cancellation unblocks the send before a replacement can start.
func (r *Runner[T]) startRunnable(ctx context.Context, subRunnable T, idx int) {
	logger := r.logger.WithGroup("child").With("index", idx, "runnable", subRunnable)
	logger.Debug("Executing Run()")
	err := subRunnable.Run(ctx)
	if err == nil || isCancellation(err) {
		return
	}

	logger.Error("Returned unexpected error", "error", err)
	select {
	case r.serverErrors <- fmt.Errorf("child runnable failed %d: %w", idx, err):
	case <-ctx.Done():
	}
}

func stopChildren[T runnable](children []*child[T]) {
	var wg sync.WaitGroup
	for _, c := range children {
		c.cancel()
		wg.Go(func() {
			c.runnable.Stop()
			<-c.done
		})
	}
	wg.Wait()
}

// setConfig atomically updates the current configuration.
// Caller must hold configMu write lock
func (r *Runner[T]) setConfig(config *Config[T]) {
	r.currentConfig.Store(config)
	r.logger.Debug("Config updated", "config", config)
}

// getConfig returns the current configuration, loading it via the callback
// if necessary. The hot path is an atomic load with no synchronization; the
// cold path (config currently nil) uses double-checked locking on configMu
// to serialize callback execution, so concurrent callers cannot all invoke
// the callback in parallel and orphan each other's Config.
//
// On callback failure the returned error wraps ErrConfigCallback together
// with the underlying error; on a nil-from-callback the returned error is
// ErrConfigCallbackNil.
//
// Callers that must NOT trigger the callback as a side effect (inspection
// helpers like String/GetChildStates, shutdown paths where invoking caller
// code is unsafe) should call r.currentConfig.Load() directly and treat
// nil as "no config available." Reserve getConfig for live paths that
// legitimately need to load configuration on demand (boot, handleReload).
func (r *Runner[T]) getConfig() (*Config[T], error) {
	if config := r.currentConfig.Load(); config != nil {
		return config, nil
	}

	r.configMu.Lock()
	defer r.configMu.Unlock()

	// Another caller may have populated the cache while we waited.
	if config := r.currentConfig.Load(); config != nil {
		return config, nil
	}

	newConfig, err := r.loadConfig()
	if err != nil {
		return nil, err
	}
	r.setConfig(newConfig)
	return newConfig, nil
}

func (r *Runner[T]) loadConfig() (*Config[T], error) {
	newConfig, err := r.configCallback()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConfigCallback, err)
	}
	if newConfig == nil {
		return nil, ErrConfigCallbackNil
	}
	// Callbacks may reuse their entry slice on the next reload.
	snapshot := *newConfig
	snapshot.Entries = slices.Clone(newConfig.Entries)
	return &snapshot, nil
}
