# HTTP cluster runner

Use `httpcluster.NewRunner()` to manage several [HTTP servers](../httpserver/README.md) as one supervisor service. The cluster starts empty. It accepts updates through `cluster.GetConfigSiphon()` and does not implement `supervisor.Reloadable`.

The [HTTP cluster example](../../examples/httpcluster/main.go) starts a server on port 8080 and lets you change its port with an HTTP request. From the repository root, run the example and visit [the instructions](http://localhost:8080/) in a browser.

```sh
go run ./examples/httpcluster
```

## Send a configuration

Run the cluster with `cluster.Run(ctx)`, or register it with `supervisor.WithRunnables(cluster)` and pass the parent context to `supervisor.WithContext(ctx)`. The cluster derives a separate context for each server.

Send a fresh `map[string]*httpserver.Config` to `cluster.GetConfigSiphon()` for each update. **Each map describes the entire desired cluster.** Keep the IDs of every server you want to retain. Omitting an ID or setting its config to `nil` removes that server. An empty map stops all servers and leaves the cluster ready for new updates.

The channel is unbuffered by default. Send from a separate goroutine while the cluster is running and select on the sender's context so shutdown can interrupt a blocked send. A completed send does not guarantee that the servers have started. Observe transitions with `cluster.GetStateChan(ctx)`. The cluster can report `Running` before receiving its first configuration.

## Restarts and recovery

The cluster keeps servers whose configs compare equal under `httpserver.Config.Equal`. Route equality uses names and paths. Change the route name when changing only the handler or middleware so the cluster detects the update.

The cluster stops removed and changed servers before starting replacements and additions. **A changed server can be unavailable during this interval**, even if it keeps the same address. `WithRestartDelay` controls the pause between stopping and starting.

If a server fails to start, the cluster keeps the servers that succeeded, drops the failed entry and reports `Error`. There is no automatic rollback. While `Run` remains active, correct the problem and send the full desired map again, including healthy servers. A successful update returns the cluster to `Running`. See the [recovery test](recovery_test.go).

A server that crashes at runtime is restarted independently with exponential backoff. `WithRestartBackoff`, `WithMaxRestarts` and `WithRestartWindow` configure retries. A failed restart or too many crashes puts the cluster in `Error`.

## Shutdown

Stop publishing updates before calling `cluster.Stop()` or cancelling the run context. Closing the configuration channel also initiates shutdown. The cluster cancels its child contexts and waits for child `Stop` calls. `WithShutdownTimeout` sets the wait budget for those calls and the channel drain. The default is five seconds and zero disables the deadline. If a child is still stopping at the deadline, `Run` returns an error wrapping `context.DeadlineExceeded`. The child may still be cleaning up.

See [all cluster options](options.go) for logging, channel buffers and restart settings.
