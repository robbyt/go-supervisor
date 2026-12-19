//go:build unix

// Run with go run ./examples/http. Send SIGHUP to the printed process ID to reload.
package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/robbyt/go-supervisor/v2/middleware"
	"github.com/robbyt/go-supervisor/v2/runnables/httpserver"
	"github.com/robbyt/go-supervisor/v2/supervisor"
)

func load(ctx context.Context) (httpserver.Config, error) {
	mux := http.NewServeMux()
	loaded := time.Now()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "Loaded %s\n", loaded.Format(time.RFC3339))
	})
	logger := slog.Default()
	handler := middleware.Log(logger, middleware.Recover(logger, middleware.Security(mux)))
	return httpserver.Config{Addr: "127.0.0.1:8080", Handler: handler, DrainTimeout: 5 * time.Second}, ctx.Err()
}

func main() {
	app := supervisor.New(supervisor.Config{})
	api := httpserver.NewDynamic(load)
	if err := app.Add("api", api); err != nil {
		log.Fatal(err)
	}
	log.Printf("PID %d serving http://127.0.0.1:8080", os.Getpid())
	if err := app.RunWithSignals(context.Background()); err != nil {
		log.Fatal(err)
	}
}
