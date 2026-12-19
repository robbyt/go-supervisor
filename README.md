# go-supervisor

[![Go Reference](https://pkg.go.dev/badge/github.com/robbyt/go-supervisor/supervisor.svg)](https://pkg.go.dev/github.com/robbyt/go-supervisor/supervisor)
[![Coverage](https://sonarcloud.io/api/project_badges/measure?project=robbyt_go-supervisor&metric=coverage)](https://sonarcloud.io/summary/new_code?id=robbyt_go-supervisor)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

Run workers and HTTP servers together. Start dependencies in order, shut them down in reverse, and collect errors from every service that finishes within the shutdown deadline. Requires Go 1.26.5 or later and uses only the standard library.

**Upgrading from v0?** The module path stays `github.com/robbyt/go-supervisor`, but the API has changed. See the [migration guide](MIGRATION.md) for the changes and how to try a local checkout.

## Quickstart

A service needs one method, `Run(context.Context) error`. Register it by name with `Add`, then call `Run` on the supervisor. When the context is canceled, each service finishes its cleanup and returns.

From the repository root, run the [worker example](examples/quickstart/main.go). It prints `working` once a second. Press Ctrl+C to stop it.

```sh
go run ./examples/quickstart
```

```go
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/robbyt/go-supervisor/supervisor"
)

type worker struct{}

func (worker) Run(ctx context.Context) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			log.Print("working")
		}
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	app := supervisor.New(supervisor.Config{ShutdownTimeout: 10 * time.Second})
	if err := app.Add("worker", worker{}); err != nil {
		log.Fatal(err)
	}
	if err := app.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
```

## Try the examples

| Run from the repository root | What to try |
| --- | --- |
| [`go run ./examples/http`](examples/http/main.go) | On Unix, run `curl http://127.0.0.1:8080/` in another terminal. Send `kill -HUP <pid>` to the printed PID and repeat the request to see a new load time. |
| [`go run ./examples/httpcluster`](examples/httpcluster/main.go) | Request both printed URLs. One returns `public`, the other `admin`. The OS assigns their ports. |
| [`go run ./examples/composite`](examples/composite/main.go) | Watch `Apply` replace a worker as its revision changes. The program prints lifecycle updates and exits. |

The Unix HTTP example calls `app.RunWithSignals(ctx)` to handle SIGINT, SIGTERM and SIGHUP. Use `Run(ctx)` for nested supervisors and when your application handles signals itself.

## Lifecycle

- Register unique, nonempty names before calling Run. Each supervisor and built-in runner is single-use. A nested supervisor is itself a service.
- Services launch in registration order. Implement `Ready() <-chan struct{}` to delay the next launch. Return a stable channel immediately and close it once startup succeeds. Without a gate, the next service may launch before the preceding goroutine runs.
- Any service exit or parent cancellation starts shutdown. Each child inherits parent values. The supervisor owns cancellation, so the parent's deadline triggers the shutdown sequence and does not become a deadline on each child. The supervisor cancels and waits in reverse order, skipping services it never launched.
- Startup defaults to two minutes per gate. Shutdown defaults to two minutes total. Negative supervisor timeouts disable the corresponding limit. On timeout the supervisor signals all remaining services and returns an error matching `context.DeadlineExceeded`. Go cannot forcibly terminate an uncooperative goroutine.
- Return nil or the bare cancellation error for a clean stop. Wrapping or joining cleanup failures preserves them for `errors.Is`. A service must honor its context and keep Ready and observation methods prompt.

## Observation

`Ready()` signals initial startup once. `Status()` reports current state, readiness and the latest operational error. `States()` returns a fresh map of stateful children keyed by registration name. Each entry is an independent read.

Use `Watch(ctx, out)` to observe a runner. The caller chooses the channel capacity and closes the channel after all writers return. Watch sends the initial phase first, then coalesces changes for slow readers. It returns after sending a terminal phase or when canceled. Check `Status().LastError` for reload errors that do not change the phase.

To observe the quickstart, add this before `app.Run(ctx)`. Cancel the observation context if you stop reading early.

```go
updates := make(chan supervisor.State, 1)
go func() {
	defer close(updates)
	if err := app.Watch(ctx, updates); err != nil && ctx.Err() == nil {
		log.Print(err)
	}
}()
go func() {
	for phase := range updates {
		log.Print(phase)
	}
}()
```

The [composite example](examples/composite/main.go) uses a separate observation context so it can wait for the final state after canceling the group.

## Changes at runtime

`app.Reload(ctx)` calls reloadable services in registration order and joins named errors. No targets is a successful no-op. Overlapping reloads return `supervisor.ErrBusy`. Reload outside the running phase returns `supervisor.ErrNotRunning`.

Use `Apply(ctx, desired)` when you already have the new configuration. Cancellation can prevent admission. Once a runner accepts an update it owns the work and returns its result. Cancelling the caller after acceptance cannot stop a replacement. Updates can cause a gap in availability.

| Package | Use it for |
| --- | --- |
| [supervisor](supervisor) | A fixed list of named services, ordered startup and reverse shutdown |
| [composite](runnables/composite) | A [dynamic group](examples/composite/main.go) of arbitrary workers. A runtime failure stops its siblings |
| [httpserver](runnables/httpserver) | One listener, a standard HTTP handler, and optional [context-aware reload](examples/http/main.go) |
| [httpcluster](runnables/httpcluster) | A [dynamic set of listeners](examples/httpcluster/main.go) with per-server restart budgets |
| [middleware](middleware) | Optional request and response headers, logging, panic recovery and security headers |

### HTTP servers

To run an HTTP server alongside the worker, import `net/http` and `github.com/robbyt/go-supervisor/runnables/httpserver`. Register the server before `app.Run(ctx)`.

```go
mux := http.NewServeMux()
mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
})
api := httpserver.New(httpserver.Config{Addr: "127.0.0.1:8080", Handler: mux})
if err := app.Add("api", api); err != nil {
	log.Fatal(err)
}
```

`httpserver.New(cfg)` accepts explicit updates. `httpserver.NewDynamic(load)` also calls the loader on startup and Reload. The loader must honor its context. Use `127.0.0.1:0` for an assigned port and read `ListenAddr()` after readiness. Request contexts inherit the run context. Add values in middleware.

Read and write timeouts default to 15 seconds, idle to one minute and drain to 30 seconds. Zero selects defaults. A failed load or validation leaves the old listener serving. Each accepted configuration drains the old listener and binds a fresh one. A drain timeout force-closes connections. Drain or bind failure ends Run and requires a fresh runner. Set the enclosing shutdown budget to cover the intended drain period.

### Dynamic groups

Groups start empty. Their readiness means they can accept updates. Submit the entire desired map after readiness. Omitted IDs are removed. An empty map removes all children. A failed update can leave a partial set running. Inspect the error and apply a corrected map. Group startup defaults to ten seconds per gated child, and a batch of children has five seconds to stop.

- Composite members supply a factory for fresh workers. Keep the same ID and revision to retain a worker. Change the revision to replace it. Factories must return promptly.
- HTTP clusters compare listener settings and the explicit revision. **Change Revision when replacing a handler or middleware.** Use `Addresses()` to get the current bound addresses. A successful update waits for listener readiness.
- A runtime crash affects only its backend. The default budget allows five restarts per minute, with exponential delays starting at 100 ms and capped at 30 seconds. Use a negative restart limit to disable retries. An unchanged backend waiting for retry reports ErrBusy on Apply. Reapply after budget exhaustion to recover. Removing or replacing an ID invalidates outstanding timers.

## Development

Run `make test` for race detection and coverage, `make test-norace` for ten iterations, `go vet ./...`, `go build ./examples/...` and `make lint`. Tests bind loopback listeners and isolate process signals in a subprocess.

[Apache License 2.0](LICENSE)
