package httpcluster

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/robbyt/go-supervisor/internal/finitestate"
	"github.com/robbyt/go-supervisor/runnables/httpserver"
	"github.com/robbyt/go-supervisor/supervisor"
	"github.com/robbyt/go-supervisor/supervisor/lifecycle"
)

const (
	defaultDeadlineServerStart = 10 * time.Second
	defaultRestartDelay        = 10 * time.Millisecond
	defaultShutdownTimeout     = 5 * time.Second

	// Crash-supervision defaults (one_for_one with CrashLoopBackOff). A
	// backend that crashes at runtime is restarted with exponential backoff;
	// only a crash loop — more than maxRestarts failures within restartWindow —
	// escalates the whole cluster to Error.
	defaultRestartBackoffInitial = 100 * time.Millisecond
	defaultRestartBackoffMax     = 30 * time.Second
	defaultMaxRestarts           = 5
	defaultRestartWindow         = 1 * time.Minute
)

type fsm interface {
	GetState() string
	GetStateChanWithBuffer(ctx context.Context, size int) <-chan string
	Transition(state string) error
	TransitionIfCurrentState(state string, targetState string) error
	SetState(state string) error
	TransitionBool(state string) bool
}

// Runner manages multiple HTTP server instances as a cluster.
// It implements supervisor.Runnable and supervisor.Stateable interfaces.
type Runner struct {
	fsm fsm
	lc  *lifecycle.StartStop
	mu  sync.RWMutex

	// runner factory creates the Runnable instances
	runnerFactory       runnerFactory
	restartDelay        time.Duration
	deadlineServerStart time.Duration
	shutdownTimeout     time.Duration

	// Crash supervision (one_for_one + CrashLoopBackOff).
	restartBackoffInitial time.Duration
	restartBackoffMax     time.Duration
	maxRestarts           int
	restartWindow         time.Duration
	// restartTracker records recent crash timestamps per server id. Guarded by
	// mu; mutated only from superviseRestart, which always holds the write lock
	// while touching it.
	restartTracker map[string]*restartState

	// Configuration siphon channel
	configSiphon chan map[string]*httpserver.Config

	// Both fields are guarded by mu. If shutdown interrupts an update, the
	// shutdown phase joins any stops already launched by that update.
	currentEntries entriesManager
	pendingStops   []<-chan struct{}

	// Options
	logger              *slog.Logger
	stateChanBufferSize int
}

// Interface guards
var (
	_ supervisor.Runnable  = (*Runner)(nil)
	_ supervisor.Stateable = (*Runner)(nil)
)

// restartState tracks a single server's crash history for CrashLoopBackOff.
type restartState struct {
	// failures holds crash timestamps inside the current restartWindow.
	failures []time.Time
	// attempts counts consecutive restart attempts and drives the exponential
	// backoff; it resets once a restart succeeds.
	attempts int
	// gen is a per-id restart generation, bumped each time a crash begins being
	// supervised. A supervising goroutine captures it before its backoff and
	// re-checks it after: if a newer crash for the same id started supervising
	// in the meantime (e.g. a config-update replacement that itself crashed and
	// cleared the runtime to nil), the stale goroutine aborts instead of firing
	// a restart on the wrong generation's schedule.
	gen int
}

type runnerFactory func(ctx context.Context, id string, cfg *httpserver.Config, handler slog.Handler) (httpServerRunner, error)

// defaultRunnerFactory creates a new httpserver Runnable.
func defaultRunnerFactory(
	ctx context.Context,
	id string,
	cfg *httpserver.Config,
	handler slog.Handler,
) (httpServerRunner, error) {
	return httpserver.NewRunner(
		httpserver.WithName(id),
		httpserver.WithConfig(cfg),
		httpserver.WithLogHandler(handler),
	)
}

// NewRunner creates a new HTTP cluster runner with the provided options.
func NewRunner(opts ...Option) (*Runner, error) {
	r := &Runner{
		lc:                    lifecycle.New(),
		runnerFactory:         defaultRunnerFactory,
		logger:                slog.Default().WithGroup("httpcluster.Runner"),
		restartDelay:          defaultRestartDelay,
		deadlineServerStart:   defaultDeadlineServerStart,
		shutdownTimeout:       defaultShutdownTimeout,
		restartBackoffInitial: defaultRestartBackoffInitial,
		restartBackoffMax:     defaultRestartBackoffMax,
		maxRestarts:           defaultMaxRestarts,
		restartWindow:         defaultRestartWindow,
		restartTracker:        make(map[string]*restartState),
		configSiphon: make(
			chan map[string]*httpserver.Config,
		), // unbuffered by default
		currentEntries: &entries{
			servers: make(map[string]*serverEntry),
		}, // Empty initial state
		stateChanBufferSize: 10, // Default buffer size for state channels
	}

	// Apply options
	for _, opt := range opts {
		if err := opt(r); err != nil {
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}

	// Create FSM with the configured logger
	fsmLogger := r.logger.WithGroup("fsm")
	machine, err := finitestate.NewTypicalFSM(fsmLogger.Handler())
	if err != nil {
		return nil, fmt.Errorf("unable to create fsm: %w", err)
	}
	r.fsm = machine

	return r, nil
}

// GetConfigSiphon returns the configuration siphon channel for sending config updates.
func (r *Runner) GetConfigSiphon() chan<- map[string]*httpserver.Config {
	return r.configSiphon
}

// GetServerCount returns the current number of servers being managed.
func (r *Runner) GetServerCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.currentEntries.count()
}

// waitForReady waits for an httpserver to finish its startup phase
// (IsReady returns true). Returns true if the server was ready within the
// timeout deadline. If the server reports Error or Stopped state, returns
// false immediately.
func (r *Runner) waitForReady(
	ctx context.Context,
	timeout time.Duration,
	server httpServerRunner,
) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	retryDelay := 5 * time.Millisecond
	maxRetry := 1 * time.Second

	timer := time.NewTimer(retryDelay)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return false
		case <-r.lc.StopCh():
			return false
		case <-timer.C:
			if server.IsReady() {
				return true
			}

			s := server.GetState()
			if s == "Error" || s == "Stopped" {
				return false
			}

			retryDelay = min(time.Duration(float64(retryDelay)*1.5), maxRetry)
			timer.Reset(retryDelay)
		}
	}
}

// String returns a string representation of the cluster.
func (r *Runner) String() string {
	return fmt.Sprintf(
		"HTTPCluster[servers=%d, state=%s]",
		r.GetServerCount(),
		r.fsm.GetState())
}

// Run starts the HTTP cluster and manages all child servers.
func (r *Runner) Run(ctx context.Context) error {
	logger := r.logger.WithGroup("Run")
	logger.Debug("Starting...")

	done := r.lc.Started()
	defer done()

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	// Transition to booting state
	if err := r.fsm.Transition(finitestate.StatusBooting); err != nil {
		r.setStateError()
		return fmt.Errorf("failed to transition to booting state: %w", err)
	}

	// Transition to running (no servers initially)
	if err := r.fsm.Transition(finitestate.StatusRunning); err != nil {
		r.setStateError()
		return fmt.Errorf("failed to transition to running state: %w", err)
	}

	// Main event loop. Runs until any shutdown trigger fires; Run then
	// drives the bounded shutdown phase.
	r.eventLoop(runCtx)
	runCancel() // Interrupt child work and crash backoff before joining servers.
	return r.shutdownPhase(ctx)
}

// eventLoop is the runner's config-update select loop. It returns as soon
// as any shutdown trigger fires — runCtx cancellation, Stop() (via
// r.lc.StopCh), or the configSiphon being closed — so Run can drive the
// shutdown phase from a single site. Shutdown uses its own bounded context.
func (r *Runner) eventLoop(runCtx context.Context) {
	logger := r.logger.WithGroup("eventLoop")
	for {
		select {
		case <-runCtx.Done():
			logger.Debug("Run context cancelled, initiating shutdown")
			return

		case <-r.lc.StopCh():
			logger.Debug("Stop() called, initiating shutdown")
			return

		case newConfigs, ok := <-r.configSiphon:
			if !ok {
				logger.Debug("Config siphon closed, initiating shutdown")
				return
			}

			if r.stopping(runCtx) {
				return
			}
			logger.Debug("Received configuration update", "serverCount", len(newConfigs))
			if err := r.processConfigUpdate(runCtx, newConfigs); err != nil {
				logger.Error("Failed to process config update", "error", err)
				// Continue running, don't fail the whole cluster
			}
		}
	}
}

// shutdownPhase orchestrates the runner's shutdown sequence: it builds the
// bounded shutdown context once, spawns the siphon drain, runs the
// synchronous server shutdown, and waits for the drain to exit before
// returning. The drain is safe to run unconditionally: in the
// siphon-closed branch its receive returns ok=false immediately and the
// drain exits in one iteration.
func (r *Runner) shutdownPhase(parent context.Context) error {
	shutdownCtx, cancel := r.newShutdownContext(parent)
	defer cancel()
	drainDone := r.drainConfigSiphon(shutdownCtx)
	err := r.shutdown(shutdownCtx)
	<-drainDone
	return err
}

// newShutdownContext returns the context that bounds the runner's shutdown
// phase. Both the synchronous shutdown path and the background siphon drain
// observe this context, so a configured shutdownTimeout cascades to every
// shutdown sub-task — when the deadline fires the drain's ctx.Done case
// fires and any ctx-aware code inside shutdown unblocks.
//
// The parent's cancellation is intentionally detached via
// context.WithoutCancel: in two of the three shutdown branches the parent
// is already done (runCtx.Done fired, or Stop() just called runCancel), so
// deriving the cancellation chain would yield an already-cancelled context
// and the drain/shutdown would have no time to run. Values still propagate
// via WithoutCancel so loggers and trace IDs attached to Run's input ctx
// reach shutdown sub-tasks.
//
// The caller owns the returned cancel and is expected to defer it; the
// drain just observes the context and exits when its Done fires. A
// shutdownTimeout of zero disables the deadline; the ctx then cancels only
// when its CancelFunc is invoked.
func (r *Runner) newShutdownContext(parent context.Context) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(parent)
	if r.shutdownTimeout > 0 {
		return context.WithTimeout(base, r.shutdownTimeout)
	}
	return context.WithCancel(base)
}

// drainConfigSiphon spawns a goroutine that consumes and discards values from
// r.configSiphon, unparking any external goroutines parked in a send on the
// publicly-exposed siphon channel while the main event loop tears down. It
// returns a done channel that closes when the drain has exited; Run blocks
// on this channel before returning so the drain runs for its full
// shutdownTimeout budget rather than dying the moment Run returns. The drain
// exits on (1) the inactivity window elapsing, (2) the siphon being closed,
// or (3) ctx being Done — whichever comes first. Callers should still stop
// publishing on the siphon after the supervisor reports shutdown; the drain
// only covers the race window where a send was already in flight when
// shutdown began.
func (r *Runner) drainConfigSiphon(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	const quiescence = 100 * time.Millisecond
	go func() {
		defer close(done)
		inactivity := time.NewTimer(quiescence)
		defer inactivity.Stop()
		for {
			select {
			case _, ok := <-r.configSiphon:
				if !ok {
					// Siphon closed by its owner (WithCustomSiphonChannel
					// callers can do this). Receives would otherwise return
					// immediately forever, resetting the inactivity timer on
					// every iteration and spinning until ctx.Done.
					return
				}
				if !inactivity.Stop() {
					select {
					case <-inactivity.C:
					default:
					}
				}
				inactivity.Reset(quiescence)
			case <-inactivity.C:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return done
}

// Stop signals the cluster to stop all servers and shut down.
// It blocks until Run() has completed shutdown.
func (r *Runner) Stop() {
	logger := r.logger.WithGroup("Stop")
	logger.Debug("Stopping")
	r.lc.Stop()
}

// shutdown performs graceful shutdown of all servers.
func (r *Runner) shutdown(ctx context.Context) error {
	logger := r.logger.WithGroup("shutdown")
	logger.Debug("Shutting down...")
	// Detach the current snapshot before waiting. Readers stay responsive
	// and a delayed crash supervisor cannot resurrect a removed runner.
	r.mu.Lock()
	// The typical FSM has no Reloading -> Stopping edge. An interrupted
	// update must never publish a spurious Running state on the way out.
	var err error
	if r.GetState() == finitestate.StatusReloading {
		err = r.fsm.SetState(finitestate.StatusStopping)
	} else {
		err = r.fsm.Transition(finitestate.StatusStopping)
	}
	if err != nil {
		logger.Error("Failed to transition to stopping state", "error", err)
	}
	current, pending := r.currentEntries, r.pendingStops
	r.currentEntries, r.pendingStops = newEntries(nil), nil
	r.mu.Unlock()

	_, toStop := current.buildPendingEntries(newEntries(nil)).getPendingActions()
	pending = append(pending, r.stopServers(current, toStop)...)
	if !waitForStops(ctx, nil, pending) {
		r.setStateError()
		return fmt.Errorf("waiting for HTTP cluster servers to stop: %w", ctx.Err())
	}

	if err := r.fsm.Transition(finitestate.StatusStopped); err != nil {
		logger.Error("Failed to transition to stopped state", "error", err)
	}

	return nil
}

// processConfigUpdate handles configuration updates using a 2-phase commit.
func (r *Runner) processConfigUpdate(
	ctx context.Context,
	newConfigs map[string]*httpserver.Config,
) error {
	logger := r.logger.WithGroup("processConfigUpdate")
	logger.Debug("Processing config update", "count", len(newConfigs))

	r.mu.Lock()
	defer r.mu.Unlock()

	// Admit the update and move to Reloading while holding the update lock.
	// Drive the decision off the transition *result* rather than a pre-read
	// state: a crashed backend calls setStateError() without taking r.mu, so it
	// can flip Running->Error in the window between a GetState() check and the
	// transition. Attempting the guarded transition first, and only inspecting
	// the state when it fails, closes that TOCTOU — otherwise a recovery config
	// arriving exactly as a backend crashes could still be silently dropped.
	//
	// Two entry states are admissible:
	//
	//   - Running: the normal path. The guarded TransitionIfCurrentState also
	//     covers the race where Stop() moved the cluster to Stopped before this
	//     update could enter Reloading.
	//
	//   - Error: recovery. A crashed backend (or a failed prior update) leaves
	//     the cluster in Error, and the FSM has no Error->Running edge — so
	//     without this path every subsequent update would be silently dropped
	//     and the operator could never push a corrected config. Force the FSM
	//     to Reloading via SetState (Error has no valid Transition to
	//     Reloading) and let this update rebuild the cluster.
	if err := r.fsm.TransitionIfCurrentState(
		finitestate.StatusRunning,
		finitestate.StatusReloading,
	); err != nil {
		switch state := r.fsm.GetState(); state {
		case finitestate.StatusError:
			logger.Info("Recovering cluster from Error state via config update")
			if err := r.fsm.SetState(finitestate.StatusReloading); err != nil {
				r.setStateError()
				return fmt.Errorf("failed to enter reloading state for recovery: %w", err)
			}
		default:
			logger.Warn("Ignoring config update - cluster not admissible", "state", state)
			return nil
		}
	}

	// Phase 1: Create new entries with pending actions
	desiredEntries := newEntries(newConfigs)
	pendingEntries := r.currentEntries.buildPendingEntries(desiredEntries)

	// Log pending actions
	toStart, toStop := pendingEntries.getPendingActions()
	logger.Debug("Pending actions calculated",
		"toStart", len(toStart),
		"toStop", len(toStop))

	// Phase 2: Execute all pending actions
	updatedEntries, hadFailure := r.executeActions(ctx, pendingEntries)

	// Commit: Finalize the entries state
	r.currentEntries = updatedEntries.commit()
	if r.stopping(ctx) {
		// Keep the handles for teardown, but skip readiness when shutdown
		// interrupted a stop, a restart delay, or a readiness check.
		return nil
	}

	// If any server failed to start, mark the cluster degraded so consumers
	// watching GetStateChan see the failure. Don't fall through to a back-to-
	// Running transition; that's the historical silent-success path.
	if hadFailure {
		r.setStateError()
		return fmt.Errorf("one or more servers failed to start during config update")
	}

	// Transition back to running state using conditional transition
	if err := r.fsm.TransitionIfCurrentState(finitestate.StatusReloading, finitestate.StatusRunning); err != nil {
		r.setStateError()
		return fmt.Errorf("failed to transition back to running state: %w", err)
	}

	return nil
}

// executeActions orchestrates server lifecycle changes by stopping and starting servers.
// The bool return is true if any server failed to start; callers use it to decide
// whether to surface the failure (e.g., transition the cluster FSM to Error).
func (r *Runner) executeActions(ctx context.Context, pending entriesManager) (entriesManager, bool) {
	logger := r.logger.WithGroup("executeActions")
	current := pending
	toStart, toStop := pending.getPendingActions()

	// Phase 1: Stop servers that need to be stopped
	if len(toStop) > 0 {
		// Always stop the old instances. A pending restart holds the new config.
		stops := r.stopServers(r.currentEntries, toStop)
		if !waitForStops(ctx, r.lc.StopCh(), stops) {
			r.pendingStops = append(r.pendingStops, stops...)
			return current, false
		}

		// Delay after stopping servers to allow OS to release sockets
		// before binding to the same ports again
		if len(toStart) > 0 && r.restartDelay > 0 {
			logger.Debug("Waiting for ports to be released", "delay", r.restartDelay)
			select {
			case <-ctx.Done():
				logger.Debug("Context cancelled during port release wait")
				return current, false
			case <-r.lc.StopCh():
				return current, false
			case <-time.After(r.restartDelay):
				// Continue after delay
			}
		}
	}

	// Phase 2: Start servers that need to be started
	var startFailed bool
	if len(toStart) > 0 {
		current, startFailed = r.startServers(ctx, current, toStart)
	}

	return current, startFailed
}

// stopServers cancels all affected children and calls Stop concurrently.
// Closing each channel never blocks, even if the shutdown deadline expires.
func (r *Runner) stopServers(current entriesManager, ids []string) []<-chan struct{} {
	stops := make([]<-chan struct{}, 0, len(ids))
	for _, id := range ids {
		entry := current.get(id)
		if entry == nil || entry.runner == nil {
			continue
		}
		if entry.cancel != nil {
			entry.cancel()
		}
		r.logger.Debug("Stopping server", "id", id)
		done := make(chan struct{})
		stops = append(stops, done)
		go func() {
			defer close(done)
			entry.runner.Stop()
		}()
	}
	return stops
}

// An interrupted update leaves its in-flight stops for shutdown to join.
// During shutdown stopCh is nil and only the shutdown deadline applies.
func waitForStops(ctx context.Context, stopCh <-chan struct{}, stops []<-chan struct{}) bool {
	for _, done := range stops {
		select {
		case <-done:
		case <-ctx.Done():
			return false
		case <-stopCh:
			return false
		}
	}
	return true
}

func (r *Runner) stopping(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	case <-r.lc.StopCh():
		return true
	default:
		return false
	}
}

// startServers handles starting new servers and waiting for them to be ready.
// The bool return is true if any server failed to be created or to reach Running
// within the deadline. Failed entries are removed from the returned collection.
func (r *Runner) startServers(
	ctx context.Context,
	current entriesManager,
	toStart []string,
) (entriesManager, bool) {
	logger := r.logger.WithGroup("startServers")
	logger.Debug("Processing server starts", "count", len(toStart))

	var hadFailure bool
	for _, id := range toStart {
		if r.stopping(ctx) {
			break
		}
		entry := current.get(id)
		logger := logger.With("id", id)
		if entry == nil {
			logger.Debug("Skipping start - no entry found")
			continue
		}

		logger = logger.With("addr", entry.config.ListenAddr)
		logger.Debug("Starting server")

		// Create and start the server
		runner, serverCancel, err := r.createAndStartServer(ctx, entry)
		if err != nil {
			logger.Error("Failed to create server", "error", err)
			hadFailure = true
			// Remove entry since server failed to create
			current = current.removeEntry(id)
			continue
		}

		// Update entries with runtime info
		if updated := current.setRuntime(id, runner, serverCancel); updated != nil {
			current = updated
		}

		// Wait for server to be ready
		if !r.waitForReady(ctx, r.deadlineServerStart, runner) {
			// Distinguish parent-ctx cancellation (the cluster is being told
			// to stop — not a server failure) from a real readiness failure
			// (timeout elapsed or server reached Error/Stopped). Only the
			// latter should trip the cluster into StatusError.
			if r.stopping(ctx) {
				// Keep the instance in the snapshot so shutdown can bound Stop.
				logger.Debug("Server start interrupted by shutdown")
				break
			}
			logger.Error("Server failed to become ready",
				"timeout", r.deadlineServerStart,
				"state", runner.GetState())
			stops := r.stopServers(current, []string{id})
			current = current.removeEntry(id)
			if !waitForStops(ctx, r.lc.StopCh(), stops) {
				r.pendingStops = append(r.pendingStops, stops...)
				break
			}
			hadFailure = true
			continue
		}

		logger.Debug("Server instance started")
	}

	return current, hadFailure
}

// createAndStartServer creates a new HTTP server runner and starts it in a goroutine.
func (r *Runner) createAndStartServer(
	ctx context.Context,
	entry *serverEntry,
) (httpServerRunner, context.CancelFunc, error) {
	// Create server context
	serverCtx, serverCancel := context.WithCancel(ctx)

	// Create the Runnable implementation, based on the factory associated with this runner
	runner, err := r.runnerFactory(serverCtx, entry.id, entry.config, r.logger.Handler())
	if err != nil {
		serverCancel()
		return nil, nil, err
	}

	// Start that Runnable implementation in a goroutine. parentCtx (the
	// cluster's runCtx, not this server's ctx) is captured so the crash
	// supervisor outlives the dead server's ctx and is bounded by the cluster
	// lifetime instead.
	go func(id string, runner httpServerRunner, parentCtx, c context.Context, cancel context.CancelFunc) {
		// Always release this server's ctx when the goroutine exits — the
		// crash path didn't otherwise call cancel(), so per-server ctx
		// resources would have stayed referenced until the cluster runCtx
		// was cancelled (process-lifetime). Idempotent if a stop path
		// already cancelled.
		defer cancel()
		logger := r.logger.WithGroup("cluster").With("id", id)
		logger.Debug("Starting server instance")
		err := runner.Run(c)
		if err != nil && c.Err() == nil {
			// Context not cancelled, so this is a real runtime crash (not a
			// stop/reload). Hand off to the crash supervisor, which restarts
			// the server with backoff (one_for_one isolation) and only
			// escalates the cluster to Error on a crash loop.
			logger.Error("Server instance failed", "error", err)
			go r.superviseRestart(parentCtx, id, runner, err)
		}
		logger.Debug("Instance stopped")
	}(entry.id, runner, ctx, serverCtx, serverCancel)

	return runner, serverCancel, nil
}

// superviseRestart implements one_for_one crash supervision with
// CrashLoopBackOff. It runs in its own goroutine, one per crash. The dead
// runner is restarted after an exponential backoff; the whole cluster is only
// escalated to Error when a server exceeds maxRestarts crashes within
// restartWindow (a crash loop). All currentEntries / FSM / restartTracker
// mutations happen under r.mu, so this serializes with processConfigUpdate the
// same way the old removeEntryIfMatches did — the runner-identity guard below
// drops the work if a config update already superseded this server.
func (r *Runner) superviseRestart(
	ctx context.Context,
	id string,
	crashed httpServerRunner,
	cause error,
) {
	logger := r.logger.WithGroup("superviseRestart").With("id", id)

	r.mu.Lock()
	cur := r.currentEntries.get(id)
	if cur == nil || cur.runner != crashed {
		// Superseded by a config update (or already handled). Not our problem.
		r.mu.Unlock()
		return
	}

	st := r.recordFailureLocked(id, time.Now())
	if len(st.failures) > r.maxRestarts {
		logger.Error("Server exceeded restart intensity; escalating cluster to Error",
			"restarts", len(st.failures), "window", r.restartWindow, "cause", cause)
		r.currentEntries = r.currentEntries.removeEntry(id)
		delete(r.restartTracker, id)
		r.setStateError()
		r.mu.Unlock()
		return
	}
	st.attempts++
	st.gen++
	attempt := st.attempts
	gen := st.gen
	backoff := r.backoffForLocked(attempt)
	// Clear the dead runtime so the entry reads as "not running"; this also
	// makes a racing config update or a second crash fail the identity guard.
	if updated := r.currentEntries.clearRuntime(id); updated != nil {
		r.currentEntries = updated
	}
	addr := cur.config.ListenAddr
	r.mu.Unlock()

	logger.Warn("Server crashed; scheduling restart",
		"cause", cause, "backoff", backoff, "attempt", attempt, "addr", addr)

	timer := time.NewTimer(backoff)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		logger.Debug("Restart aborted: cluster shutting down")
		return
	case <-timer.C:
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	cur = r.currentEntries.get(id)
	if cur == nil {
		logger.Debug("Restart aborted: entry removed during backoff")
		return
	}
	if cur.runner != nil {
		logger.Debug("Restart aborted: server already running (replaced by config update)")
		return
	}
	// A newer crash for this id began supervising during our backoff (it owns
	// the live "not running" runtime now), so this restart belongs to a stale
	// generation. Abort and let the newer goroutine drive the restart on its
	// own backoff schedule.
	if live := r.restartTracker[id]; live == nil || live.gen != gen {
		logger.Debug("Restart aborted: superseded by a newer crash generation",
			"ourGen", gen)
		return
	}

	updated, failed := r.startServers(ctx, r.currentEntries, []string{id})
	r.currentEntries = updated
	if failed {
		if ctx.Err() != nil {
			// Cluster is shutting down; startServers already cleaned up.
			return
		}
		// The restart itself couldn't bring the server back to ready. Don't
		// spin: escalate so the failure is visible (a config update can later
		// recover the cluster).
		logger.Error("Restart attempt failed to become ready; escalating cluster to Error")
		delete(r.restartTracker, id)
		r.setStateError()
		return
	}

	// Healthy again: reset the backoff ramp but keep the crash timestamps so a
	// slow-burn crash loop still trips maxRestarts within the window.
	st.attempts = 0
	logger.Info("Server restarted successfully", "addr", addr)
}

// recordFailureLocked appends a crash timestamp for id, pruning entries older
// than restartWindow, and returns the live restartState. Caller must hold mu.
func (r *Runner) recordFailureLocked(id string, now time.Time) *restartState {
	st := r.restartTracker[id]
	if st == nil {
		st = &restartState{}
		r.restartTracker[id] = st
	}
	cutoff := now.Add(-r.restartWindow)
	kept := st.failures[:0]
	for _, t := range st.failures {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	st.failures = append(kept, now)
	return st
}

// backoffForLocked returns the exponential backoff for the given consecutive
// attempt number (1-based), capped at restartBackoffMax. Caller must hold mu.
func (r *Runner) backoffForLocked(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := r.restartBackoffInitial
	for i := 1; i < attempt; i++ {
		if d >= r.restartBackoffMax/2 {
			return r.restartBackoffMax
		}
		d *= 2
	}
	return d
}
