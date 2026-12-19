package supervisor_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/robbyt/go-supervisor/v2/runnables/composite"
	"github.com/robbyt/go-supervisor/v2/runnables/httpcluster"
	"github.com/robbyt/go-supervisor/v2/runnables/httpserver"
	"github.com/robbyt/go-supervisor/v2/supervisor"
)

type observed interface {
	supervisor.Runnable
	supervisor.Stateful
	supervisor.Ready
	Status() supervisor.Status
}

var (
	_ supervisor.Configurable[httpserver.Config]            = httpserver.New(httpserver.Config{})
	_ supervisor.Configurable[map[string]httpserver.Config] = httpcluster.New(httpcluster.Config{})
	_ supervisor.Configurable[map[string]composite.Member]  = composite.New(composite.Config{})
	_ supervisor.Reloadable                                 = (*httpserver.Dynamic)(nil)
)

// All built-in services should support the same single-use lifecycle. Test
// through the public interface so this also checks aliases and forwarding.
func TestServiceContract(t *testing.T) {
	for name, r := range map[string]observed{
		"supervisor": supervisor.New(supervisor.Config{}),
		"composite":  composite.New(composite.Config{}),
		"cluster":    httpcluster.New(httpcluster.Config{}),
		"http":       httpserver.New(httpserver.Config{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler()}),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			ch := make(chan supervisor.State)
			watched := make(chan error, 1)
			go func() { watched <- r.Watch(ctx, ch); close(ch) }()
			if phase := <-ch; phase != supervisor.Idle {
				t.Fatal(phase)
			}
			run, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- r.Run(run) }()
			select {
			case <-r.Ready():
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case err := <-done:
				t.Fatalf("early exit %v", err)
			}
			if !r.Status().Ready || r.State() != supervisor.Running {
				t.Fatal(r.Status())
			}
			if err := r.Run(ctx); err == nil {
				t.Fatal("concurrent Run accepted")
			}
			cancel()
			// No reader is available during shutdown.
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var final supervisor.State
			for phase := range ch {
				final = phase
			}
			if err := <-watched; err != nil {
				t.Fatal(err)
			}
			if final != supervisor.Stopped || r.Status().Ready {
				t.Fatal(final, r.Status())
			}
		})
	}
}

func TestShutdownWhileLoading(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	app := supervisor.New(supervisor.Config{})
	entered := make(chan struct{})
	first := true
	r := httpserver.NewDynamic(func(ctx context.Context) (httpserver.Config, error) {
		if first {
			first = false
			return httpserver.Config{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler()}, nil
		}
		close(entered)
		<-ctx.Done()
		return httpserver.Config{}, ctx.Err()
	})
	if err := app.Add("web", r); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- app.Run(run) }()
	select {
	case <-app.Ready():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	result := make(chan error, 1)
	go func() { result <- app.Reload(ctx) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if r.ListenAddr() != "" || app.Status().Ready {
		t.Fatal("serving after shutdown")
	}
}
