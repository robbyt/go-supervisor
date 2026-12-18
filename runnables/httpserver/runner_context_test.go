package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/robbyt/go-supervisor/internal/finitestate"
	"github.com/robbyt/go-supervisor/internal/networking"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReloadContextTreeIsRunCtx verifies that after Reload(callerCtx), the
// replacement server's BaseContext tracks the runner's lifetime — not the
// caller's. Cancelling callerCtx after Reload returns must NOT cancel the
// per-request context of subsequent in-flight requests.
//
// Regression: prior to the channel-dispatch refactor, Reload called
// r.boot(ctx) with the caller's ctx, so the new server's BaseContext fired
// the moment the Reload caller's ctx was cancelled — even though the runner
// itself was still alive. See PR #89 for the same bug class fixed in
// composite.
func TestReloadContextTreeIsRunCtx(t *testing.T) {
	t.Parallel()

	port := fmt.Sprintf(":%d", networking.GetRandomPort(t))

	// Handler reports whether the per-request context was already cancelled
	// at handler entry. With the fix, this is always false: BaseContext is
	// runCtx and runCtx is still live. Without the fix (caller's ctx leaks
	// into BaseContext), it would be true after callerCancel().
	requestCtxCancelled := make(chan bool, 8)
	handler := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			requestCtxCancelled <- true
		default:
			requestCtxCancelled <- false
		}
		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte("OK"))
		assert.NoError(t, err)
	}

	// Each Reload pulls a config with a different drain timeout so the
	// config differs (defeating the ErrOldConfig short-circuit) but the
	// listen addr and route stay stable.
	calls := 0
	cfgCallback := func() (*Config, error) {
		calls++
		route, err := NewRouteFromHandlerFunc("v1", "/", handler)
		if err != nil {
			return nil, err
		}
		return NewConfig(
			port,
			Routes{*route},
			WithDrainTimeout(time.Duration(calls)*time.Second),
		)
	}

	runner, err := NewRunner(WithConfigCallback(cfgCallback))
	require.NoError(t, err)

	errChan := make(chan error, 1)
	go func() { errChan <- runner.Run(t.Context()) }()
	t.Cleanup(func() {
		runner.Stop()
		require.NoError(t, <-errChan)
	})

	require.Eventually(t, func() bool {
		return runner.GetState() == finitestate.StatusRunning
	}, 2*time.Second, 10*time.Millisecond)

	client := &http.Client{Timeout: 1 * time.Second}

	// Pre-reload sanity: request context is live.
	resp, err := client.Get(fmt.Sprintf("http://localhost%s/", port))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.False(t, <-requestCtxCancelled, "pre-reload request ctx should be live")

	// Reload with a narrower caller ctx; cancel it the moment Reload returns.
	// With the fix, the new server's BaseContext is runCtx (still alive).
	// Without the fix, it would be callerCtx (now cancelled), and the next
	// request's per-request context would be already-cancelled at handler
	// entry.
	callerCtx, callerCancel := context.WithCancel(context.Background())
	require.NoError(t, runner.Reload(callerCtx))
	require.Equal(t, finitestate.StatusRunning, runner.GetState(),
		"runner should be back in Running after reload")
	callerCancel()

	assert.Eventually(t, func() bool {
		resp, err := client.Get(fmt.Sprintf("http://localhost%s/", port))
		if err != nil {
			return false
		}
		assert.NoError(t, resp.Body.Close())
		return true
	}, 2*time.Second, 10*time.Millisecond, "post-reload server should still serve")

	require.False(t, <-requestCtxCancelled,
		"post-reload request ctx must be tied to runCtx, not the cancelled caller ctx")
}

// Use separate inputs and change only the configured values on reload.
func TestContextValuePropagation(t *testing.T) {
	type key string
	const (
		runKey    key = "run"
		configKey key = "config"
		sharedKey key = "shared"
	)
	runCtx := context.WithValue(t.Context(), runKey, "from run")
	runCtx = context.WithValue(runCtx, sharedKey, "fallback")
	runCtx, cancel := context.WithCancel(runCtx)
	defer cancel()

	received := make(chan context.Context, 1)
	route, err := NewRouteFromHandlerFunc("test", "/", func(w http.ResponseWriter, req *http.Request) {
		received <- req.Context()
		w.WriteHeader(http.StatusOK)
	})
	require.NoError(t, err)
	version := "first"
	runner, err := NewRunner(WithConfigCallback(func() (*Config, error) {
		source := context.WithValue(t.Context(), configKey, version)
		source = context.WithValue(source, sharedKey, "configured")
		source, stop := context.WithCancel(source)
		stop() // The value source must not determine the server lifetime.
		return NewConfig("127.0.0.1:0", Routes{*route}, WithRequestContext(source))
	}))
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- runner.Run(runCtx) }()
	require.Eventually(t, runner.IsReady, 2*time.Second, 10*time.Millisecond)

	client := &http.Client{Timeout: time.Second}
	check := func() {
		t.Helper()
		resp, err := client.Get("http://" + runner.ListenAddr() + "/")
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		ctx := <-received
		assert.Equal(t, "from run", ctx.Value(runKey))
		assert.Equal(t, version, ctx.Value(configKey))
		assert.Equal(t, "configured", ctx.Value(sharedKey))
	}
	check()
	version = "second"
	require.NoError(t, runner.Reload(t.Context()))
	check()

	// Request contexts also end on handler return. Check the replacement's
	// base context directly to distinguish that from parent cancellation.
	base := runner.instance.Load().server.(*http.Server).BaseContext(nil)
	require.NoError(t, base.Err())
	require.NoError(t, context.Cause(base))
	cancel()
	require.ErrorIs(t, base.Err(), context.Canceled)
	require.ErrorIs(t, context.Cause(base), context.Canceled)
	require.NoError(t, <-done)
}

func TestConfigEqualWithNonComparableContext(t *testing.T) {
	type customContext struct {
		context.Context
		_ []byte // Make the custom context non-comparable.
	}
	cfg := createReloadTestConfig(t, "127.0.0.1:0", "/", time.Second)
	cfg.context = customContext{Context: t.Context()}
	other := *cfg
	assert.True(t, cfg.Equal(cfg))
	assert.False(t, cfg.Equal(&other))
}
