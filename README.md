# go-supervisor v2

[![Go Reference](https://pkg.go.dev/badge/github.com/robbyt/go-supervisor/v2/supervisor.svg)](https://pkg.go.dev/github.com/robbyt/go-supervisor/v2/supervisor)
[![Coverage](https://sonarcloud.io/api/project_badges/measure?project=robbyt_go-supervisor&metric=coverage)](https://sonarcloud.io/summary/new_code?id=robbyt_go-supervisor)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

Run a group of Go services, start dependents in order and collect errors through shutdown. Requires Go 1.26.5 or later and uses the standard library. For the breaking changes, see [Migrating to v2](MIGRATION.md).

## Start a service

A service implements `Run(context.Context) error`. Cancellation requests shutdown. Finish cleanup before returning. The supervisor waits for the return value and includes cleanup failures in its own result.

```go
package main

import (
    "context"
    "log"
    "net/http"
    "os"
    "os/signal"

    "github.com/robbyt/go-supervisor/v2/runnables/httpserver"
    "github.com/robbyt/go-supervisor/v2/supervisor"
)

func main() {
    ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
    defer stop()

    mux := http.NewServeMux()
    mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
        w.WriteHeader(http.StatusNoContent)
    })
    api := httpserver.New(httpserver.Config{Addr: "127.0.0.1:8080", Handler: mux})
    app := supervisor.New(supervisor.Config{})
    if err := app.Add("api", api); err != nil {
        log.Fatal(err)
    }
    if err := app.Run(ctx); err != nil {
        log.Fatal(err)
    }
}
```

Run [a worker](examples/quickstart/main.go) with `go run ./examples/quickstart`. The [Unix HTTP example](examples/http/main.go) uses `app.RunWithSignals(ctx)` at the process boundary to handle SIGINT, SIGTERM and SIGHUP. Nested supervisors use `Run(ctx)`.

## Lifecycle

- Register unique, nonempty names before calling Run. Each supervisor and built-in runner is single-use. A nested supervisor is itself a service.
- Services launch in registration order. Implement `Ready() <-chan struct{}` to delay the next launch. Return a stable channel immediately and close it once startup succeeds. Without a gate, the next service may launch before the preceding goroutine runs.
- Any service exit or parent cancellation starts shutdown. Each child inherits parent values. The supervisor owns cancellation, so the parent's deadline triggers the shutdown sequence and does not become a deadline on each child. The supervisor cancels and waits in reverse order, skipping services it never launched.
- Startup defaults to two minutes per gate. Shutdown defaults to two minutes total. Negative supervisor timeouts disable the corresponding limit. On timeout the supervisor signals all remaining services and returns an error matching `context.DeadlineExceeded`. Go cannot forcibly terminate an uncooperative goroutine.
- Return nil or the bare cancellation error for a clean stop. Wrapping or joining cleanup failures preserves them for `errors.Is`. A service must honor its context and keep Ready and observation methods prompt.

## Observation

`Ready()` signals initial startup once. `Status()` reports current state, readiness and the latest operational error. `States()` returns a fresh map of stateful children keyed by registration name. Each entry is an independent read.

Use `Watch(ctx, out)` to observe a runner. You choose the channel capacity. Watch sends the initial phase first, then coalesces changes for slow readers. It returns after sending a terminal phase or when cancelled. A slow reader cannot stall lifecycle changes. Only the caller closes the channel after all writers return. Check Status for reload errors that do not change the phase.

```go
updates := make(chan supervisor.State, 1)
go func() {
    defer close(updates)
    if err := api.Watch(ctx, updates); err != nil && ctx.Err() == nil {
        log.Print(err)
    }
}()
for phase := range updates {
    log.Print(phase)
}
```

Run the service concurrently and cancel the observation context if you stop reading early. See the [complete observation example](examples/composite/main.go).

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
