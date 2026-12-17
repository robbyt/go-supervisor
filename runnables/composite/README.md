# Composite runner

A composite manages a group of `supervisor.Runnable` children as one service. It implements `supervisor.Runnable`, `supervisor.Reloadable` and `supervisor.Stateable`.

The [worker example](../../examples/composite/main.go) groups two periodic jobs. From the repository root, run the example and send the worker process `SIGHUP` to change both intervals.

```sh
go run ./examples/composite
```

## Configure the group

Pass a configuration callback directly to `composite.NewRunner(configCallback)`. The runner calls it at startup and on reload. Return the complete desired membership using `composite.NewConfig(name, entries)` for per-child settings or `composite.NewConfigFromRunnables(name, children, sharedConfig)` for shared settings.

Initialize each new child with its starting configuration. The composite passes `RunnableEntry.Config` to retained children that support configuration updates.

Start the group with `runner.Run(ctx)`, or register it with `supervisor.WithRunnables(runner)` and pass the parent context to `supervisor.WithContext(ctx)`. The composite launches children concurrently. `runner.IsReady()` reports that the group has entered `Running`. Individual children may still be starting.

## Change membership

**Return the same child pointers to keep workers running.** The composite matches comparable runnable values by Go equality, one occurrence at a time. A new pointer with the same `String()` name is a replacement. Non-comparable runnable values are treated as replacements on every reload.

The composite cancels and stops removed children concurrently and waits for their `Run` methods to return before launching additions. A replacement can therefore leave a gap in service. Retained children continue running, even when their order changes. See the [membership example](../../examples/composite/reload_membership_test.go).

`runner.GetChildStates()` uses `String()` as the map key and returns `"unknown"` for children without `supervisor.Stateable`. Duplicate display names are allowed, but only the last entry for a name appears in this map.

## Reload retained children

Call `runner.Reload(ctx)` with a non-nil context. Overlapping calls and calls outside `Running` are ignored. The caller's context can cancel a request before the run loop accepts it. The callback itself takes no context, so keep it short. If the group stops before accepting a pending request, the caller can receive `composite.ErrReloadAbandoned`.

Once accepted, the reload uses the group's run context and the caller waits for the result. After applying membership changes, the runner visits retained children in the new configuration order.

- A child implementing `composite.ReloadableWithConfig` receives `ReloadWithConfig(ctx context.Context, config any)`. This method returns no error. The [example worker](../../examples/composite/worker.go) validates and queues the new settings.
- Otherwise, a child implementing `supervisor.Reloadable` receives `Reload(ctx)`. The composite joins errors from these calls and returns them to the caller.
- Other children keep running with their existing settings.

A reload failure does not undo membership changes already applied. Check the returned error and watch `runner.GetStateChan(ctx)`. To shut down, cancel the run context or call `runner.Stop()`. The composite waits for its children to stop.
