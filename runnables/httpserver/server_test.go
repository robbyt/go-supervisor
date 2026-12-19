package httpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

func config(body string) Config {
	return Config{Addr: "127.0.0.1:0", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, "%s", body) })}
}

func run(t *testing.T, r *Runner) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	select {
	case <-r.Ready():
	case err := <-done:
		t.Fatalf("startup failed: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return cancel, done
}

func get(t *testing.T, r *Runner, want string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+r.ListenAddr(), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := http.Client{Timeout: time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Error(closeErr)
	}
	if err != nil || string(b) != want {
		t.Fatalf("body %q, err %v", b, err)
	}
}

func TestReload(t *testing.T) {
	var n atomic.Int32
	bad := errors.New("unreadable")
	d := NewDynamic(func(context.Context) (Config, error) {
		switch n.Add(1) {
		case 1:
			return config("first"), nil
		case 2:
			return Config{}, bad
		}
		return config("updated"), nil
	})
	cancel, done := run(t, d.Runner)
	get(t, d.Runner, "first")
	if err := d.Reload(t.Context()); !errors.Is(err, bad) {
		t.Fatal(err)
	}
	if s := d.Status(); !s.Ready || !errors.Is(s.LastError, bad) {
		t.Fatal(s)
	}
	get(t, d.Runner, "first")
	ctx, stop := context.WithCancel(t.Context())
	if err := d.Reload(ctx); err != nil {
		t.Error(err)
	}
	stop()
	if d.Status().LastError != nil {
		t.Fatal(d.Status())
	}
	get(t, d.Runner, "updated")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if d.ListenAddr() != "" || d.Status().Ready {
		t.Fatal("stale listener")
	}
	if !errors.Is(d.Reload(t.Context()), supervisor.ErrNotRunning) {
		t.Fatal("reload after shutdown")
	}
}

func TestInvalidPortKeepsListener(t *testing.T) {
	r := New(config("original"))
	cancel, done := run(t, r)
	addr := r.ListenAddr()
	for _, invalid := range []string{"127.0.0.1:65536", "127.0.0.1:-1"} {
		next := config("updated")
		next.Addr = invalid
		if err := r.Apply(t.Context(), next); err == nil || !r.Status().Ready || r.ListenAddr() != addr {
			t.Fatalf("invalid replacement %s, status %+v, err %v", next.Addr, r.Status(), err)
		}
		get(t, r, "original")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestFailedReplacement(t *testing.T) {
	a := New(config("a"))
	b := New(config("b"))
	stopA, doneA := run(t, a)
	_, doneB := run(t, b)
	if err := b.Apply(t.Context(), Config{}); err == nil || !b.Status().Ready {
		t.Fatal("invalid configuration stopped server")
	}
	next := config("new")
	next.Addr = a.ListenAddr()
	err := b.Apply(t.Context(), next)
	var op *net.OpError
	if !errors.As(err, &op) || !errors.As(<-doneB, &op) {
		t.Fatal(err)
	}
	if b.Status().Ready || b.State() != supervisor.Failed || b.ListenAddr() != "" {
		t.Fatal(b.Status())
	}
	get(t, a, "a")
	stopA()
	if err := <-doneA; err != nil {
		t.Fatal(err)
	}
}

func TestCancelWhileLoading(t *testing.T) {
	entered := make(chan struct{})
	first := true
	d := NewDynamic(func(ctx context.Context) (Config, error) {
		if first {
			first = false
			return config("ok"), nil
		}
		close(entered)
		<-ctx.Done()
		return Config{}, ctx.Err()
	})
	cancel, done := run(t, d.Runner)
	result := make(chan error, 1)
	go func() { result <- d.Reload(t.Context()) }()
	<-entered
	if !errors.Is(d.Apply(t.Context(), config("x")), supervisor.ErrBusy) {
		t.Fatal("overlap accepted")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("dropped update")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked loader")
	}
}

func TestDrain(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprint(shutdown), func(t *testing.T) {
			entered, released := make(chan struct{}), make(chan struct{})
			defer close(released)
			cfg := config("")
			cfg.DrainTimeout = 30 * time.Millisecond
			cfg.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				if shutdown {
					<-r.Context().Done()
				} else {
					<-released
				}
			})
			r := New(cfg)
			cancel, done := run(t, r)
			addr := r.ListenAddr()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr, nil)
			if err != nil {
				t.Fatal(err)
			}
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				if resp, err := http.DefaultClient.Do(req); err == nil {
					if err := resp.Body.Close(); err != nil {
						t.Error(err)
					}
				}
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("missing request")
			}
			if shutdown {
				cancel()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			} else {
				err := r.Apply(t.Context(), config("next"))
				if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(<-done, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				if r.Status().Ready {
					t.Fatal("ready after timeout")
				}
			}
			<-finished
		})
	}
}
