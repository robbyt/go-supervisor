# Migrating from v0

The redesign keeps the module path `github.com/robbyt/go-supervisor`. Keep importing `github.com/robbyt/go-supervisor/supervisor` and the runners under `github.com/robbyt/go-supervisor/runnables`. HTTP middleware moves to `github.com/robbyt/go-supervisor/middleware`.

The API changes are breaking. Keep your current v0 dependency pinned while you adapt your services. To try the redesign from a local checkout, run these commands in a consumer that already depends on go-supervisor. Substitute the absolute path to the checkout.

```sh
go mod edit -replace=github.com/robbyt/go-supervisor=/path/to/go-supervisor
go test ./...
go mod edit -dropreplace=github.com/robbyt/go-supervisor
```

## Register and run a service

In v0, the constructor took options and the supervisor owned signal handling. With the new API, the caller supplies a context and gives each service a name. The [quickstart](examples/quickstart/main.go) shows the complete program.

```go
app := supervisor.New(supervisor.Config{})
if err := app.Add("worker", worker{}); err != nil {
	return err
}
return app.Run(ctx)
```

| v0 API | Replacement |
| --- | --- |
| `PIDZero`, `New(WithRunnables(...), ...)` | `app := supervisor.New(supervisor.Config{})` then check each `app.Add("name", service)` |
| `WithContext(ctx)`, `Run()`, `Shutdown()` | Pass a cancellable context to `Run(ctx)`. Cancel it and wait for Run |
| `String()`, `Stop()`, `lifecycle.StartStop` | Use the registration name. Finish teardown inside Run and return its errors |
| `IsReady()` polling | Close a one-shot channel returned by Ready. Use Status for live health |
| `SendSignal`, `WithSignals`, reload and shutdown senders | Call Reload or the parent cancel function. Optionally use RunWithSignals on Unix |
| `ReloadAll()`, `ReloadWithConfig(ctx, any)` | Check the result of Reload(ctx) or typed Apply(ctx, config) |
| `GetCurrentStates`, `GetStateMap`, `GetChildStates` | States keyed by stable IDs. Services without state observation are omitted |
| `GetStateChan*`, subscriptions and buffer options | Use State, Status, and Watch with your own channel. Watch observes lifecycle phases and may coalesce intermediate changes |
| Composite callbacks, implicit instance matching | For a fixed group, add a nested supervisor. For dynamic membership, Apply a map of factory/revision pairs |
| `GetConfigSiphon()` and channel options | Apply the entire desired cluster and check the returned error |
| `WithConfigCallback`, `WithConfigCopy`, `ServerCreator` | Use httpserver.New with a config value or NewDynamic with a context-aware loader. Wrap custom servers in your own Runnable |
| `WithRequestContext` | Pass a context to Run. Supply request-specific values with `r.WithContext` in middleware |
| Routes, RequestProcessor, Next and Abort | Use http.ServeMux and http.Handler. Call the next handler to continue or return to abort |
| Header options, request logging and recovery | Use the independent middleware package. Use http.StripPrefix for delegation and ordinary handlers for JSON, CORS and application-specific state headers |

## Shutdown behavior

Run services once. Move resource acquisition and cleanup into Run. Services that previously waited for Stop should select on ctx.Done(). If cleanup needs time after cancellation, use a bounded context derived from context.WithoutCancel(ctx). Return a wrapped error if cleanup fails. Register dependencies before dependents.

## Reload behavior

Keep configuration loading cancellable. Direct HTTP Apply restarts the listener even for an equivalent config. Validate desired input before applying it. A failed load leaves a working listener available for another reload. Once the old listener has closed there is no rollback. Cluster and composite updates retain unchanged IDs and revisions. Replace retained workers explicitly when their behavior changes.

## Check a migration

Exercise cancellation during startup, cleanup failures, a rejected configuration and a successful retry. Confirm that slow observers can be cancelled without blocking shutdown. Build and run the [examples](examples) and run the race detector in the consuming application.
