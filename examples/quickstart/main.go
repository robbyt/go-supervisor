// Run with go run ./examples/quickstart. Press Ctrl+C to stop.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/robbyt/go-supervisor/v2/supervisor"
)

type worker struct{}

func (worker) Run(ctx context.Context) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			log.Print("working")
		}
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	app := supervisor.New(supervisor.Config{ShutdownTimeout: 10 * time.Second})
	if err := app.Add("worker", worker{}); err != nil {
		log.Fatal(err)
	}
	if err := app.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
