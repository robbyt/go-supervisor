// Run with go run ./examples/composite. The program applies two revisions,
// observes the lifecycle and exits.
package main

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/robbyt/go-supervisor/v2/runnables/composite"
	"github.com/robbyt/go-supervisor/v2/supervisor"
)

type worker string

func (w worker) Run(ctx context.Context) error {
	log.Println("started", w)
	<-ctx.Done()
	log.Println("stopped", w)
	return nil
}

func run(ctx context.Context) error {
	g := composite.New(composite.Config{})
	updates := make(chan supervisor.State, 1)
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- g.Watch(ctx, updates)
		close(updates)
	}()
	done := make(chan error, 1)
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { done <- g.Run(work) }()
	select {
	case <-g.Ready():
	case err := <-done:
		return err
	}
	var err error
	for _, revision := range []string{"one", "two"} {
		member := composite.Member{Revision: revision, New: func() supervisor.Runnable { return worker(revision) }}
		if err = g.Apply(ctx, map[string]composite.Member{"job": member}); err != nil {
			break
		}
	}
	cancel()
	for state := range updates {
		log.Println("group", state)
	}
	return errors.Join(err, <-done, <-watchDone)
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}
