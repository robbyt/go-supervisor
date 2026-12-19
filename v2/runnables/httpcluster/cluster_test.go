package httpcluster

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/robbyt/go-supervisor/v2/runnables/httpserver"
)

func TestApply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := New(Config{})
	if r.Apply(ctx, nil) == nil {
		t.Fatal("accepted before Run")
	}
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	select {
	case <-r.Ready():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	good := httpserver.Config{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler()}
	if err := r.Apply(ctx, map[string]httpserver.Config{"a": good}); err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(ctx)
	stop()
	if err := r.Apply(stopped, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	busy, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := busy.Close(); err != nil {
			t.Error(err)
		}
	}()
	bad := good
	bad.Addr = busy.Addr().String()
	if err := r.Apply(ctx, map[string]httpserver.Config{"a": good, "b": bad}); err == nil {
		t.Fatal("expected bind error")
	}
	if st := r.Status(); st.LastError == nil || !st.Ready || len(r.States()) != 1 {
		t.Fatal(st)
	}
	if err := r.Apply(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if r.Status().LastError != nil {
		t.Fatal("stale error")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := r.Apply(t.Context(), nil); err == nil {
		t.Fatal("accepted after shutdown")
	}
}
