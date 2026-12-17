# HTTP server runner

The [HTTP example](../../examples/http/main.go) builds routes, adds middleware and runs the server under a supervisor. From the repository root, start the example and visit [the status route](http://127.0.0.1:8080/status).

```sh
go run ./examples/http
```

Import `github.com/robbyt/go-supervisor/runnables/httpserver` for the server and `github.com/robbyt/go-supervisor/supervisor` for the supervisor. Pass `httpserver.WithConfig(cfg)` for a fixed configuration or `httpserver.WithConfigCallback(load)` to load the initial configuration during construction and refresh it on reload.

## Address and request context

To let the OS choose a port, configure the default server with `127.0.0.1:0`. Wait for `runner.IsReady()`, then call `runner.ListenAddr()` to find the assigned address. Read it again after a restart. A custom server that implements only `ListenAndServe` and `Shutdown` needs a fixed address that the runner can probe.

`WithRequestContext(ctx)` supplies request values to the default server. Its values take precedence over values from `Run` when keys overlap. Deadlines and cancellation follow the run context. Canceling the context passed to `Reload` after dispatch leaves the replacement running.

## Reload and recovery

The supervisor requests a reload on `SIGHUP`. Call `runner.Reload(ctx)` directly when you need the result. Calls outside `Running` and overlapping requests return without starting new work. If shutdown completes while the callback is loading configuration, a pending request can return `ErrReloadAbandoned`. Once the run loop accepts a request, the caller waits for its result.

An equal configuration leaves the server in place. `Config.Equal` compares the address, timeouts, route names and paths, and request context. Use the same context across reloads to avoid unintended restarts. Give a route a new name when changing only its handler or middleware. The comparison skips the server factory.

**Every unequal configuration causes a restart.** The old listener closes before the replacement starts, so new connections may fail during the change. In-flight requests have up to `WithDrainTimeout` to finish. A drain timeout stops the wait and may leave handlers finishing in the background.

- A callback error leaves the old server serving, sets the state to `Error` and makes `IsReady()` false. Stop the runner before replacing it.
- A failed drain or replacement boot leaves no active instance. Both `Reload` and `Run` report the failure. Correct the problem and construct a fresh runner.

Monitor state changes with `runner.GetStateChan(ctx)`. For configuration details see the [configuration options](config.go) and [runner options](options.go).

## Middleware

The HTTP server uses a middleware pattern where handlers process requests in a chain. Middleware can intercept requests, modify responses, or abort processing.

### Middleware order

Each route owns its middleware slice. The first middleware runs before the rest and resumes last when it calls `Next()`. Put recovery first to catch panics in later handlers. Set headers before downstream code writes a response. See the [headers example](../../examples/headers_middleware/main.go) and [custom middleware example](../../examples/custom_middleware/main.go).

### Creating Custom Middleware

Middleware functions receive a `RequestProcessor`. Call `Next()` to run the remaining handlers before continuing, or call `Abort()` and return to skip them. Returning without either call lets the chain continue.

#### Two-Phase Execution

Middleware can do work in both phases of the request.
- **Request phase**: Code before `Next()` - runs while processing the incoming request
- **Response phase**: Code after `Next()` - runs after the final handler and all subsequent middleware complete

```go
func New() httpserver.HandlerFunc {
    return func(rp *httpserver.RequestProcessor) {
        // REQUEST PHASE: Runs before handler
        start := time.Now()

        // Continue to next middleware/handler
        rp.Next()

        // RESPONSE PHASE: Runs after handler completes
        duration := time.Since(start)
        slog.Debug("Request complete", "duration", duration)
    }
}
```

#### Control Flow Methods

- `Next()` - Continue to the next middleware in the chain (or final handler if last middleware)
- `Abort()` - Stop processing immediately, skip all remaining middleware and handler

#### When to Abort

Use `Abort()` to prevent a rejected request from reaching the handler.

```go
func AuthMiddleware(requiredRole string) httpserver.HandlerFunc {
    return func(rp *httpserver.RequestProcessor) {
        if !isAuthorized(rp.Request(), requiredRole) {
            http.Error(rp.Writer(), "Forbidden", http.StatusForbidden)
            rp.Abort() // Stop here - don't call remaining middleware
            return
        }
        rp.Next() // Continue processing
    }
}
```

#### Metrics middleware

Capture timing around `Next()` and send it to your metrics backend. The following example uses a small `Recorder` interface.

```go
// Recorder is whatever your metrics backend exposes — a Prometheus
// CounterVec/HistogramVec pair, an OTEL meter, a Datadog client, etc.
type Recorder interface {
    Observe(method, path string, status int, duration time.Duration)
}

func MetricsMiddleware(rec Recorder) httpserver.HandlerFunc {
    return func(rp *httpserver.RequestProcessor) {
        start := time.Now()
        rp.Next()
        rec.Observe(
            rp.Request().Method,
            rp.Request().URL.Path,
            rp.Writer().Status(),
            time.Since(start),
        )
    }
}
```

Add it to a route's middleware stack the same way as any other middleware. The
`Recorder` interface is just an illustration — your closure can call whatever
API your backend provides directly.

#### Available Methods

- `Request()` - Access the HTTP request
- `Writer()` - Access the enhanced response writer
- `IsAborted()` - Check if processing was aborted by earlier middleware

The response writer also tracks the response status and size.
- `Status()` - Get the HTTP status code after writing
- `Size()` - Get the number of bytes written
- `Written()` - Check if response has been written
