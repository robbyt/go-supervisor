// Run with go run ./examples/httpcluster. Both listeners use assigned ports.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"

	"github.com/robbyt/go-supervisor/v2/runnables/httpcluster"
	"github.com/robbyt/go-supervisor/v2/runnables/httpserver"
	"github.com/robbyt/go-supervisor/v2/supervisor"
)

type configure struct{ cluster *httpcluster.Runner }

func (c configure) Run(ctx context.Context) error {
	desired := make(map[string]httpserver.Config)
	for _, id := range []string{"public", "admin"} {
		desired[id] = httpserver.Config{Addr: "127.0.0.1:0", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "%s\n", id)
		})}
	}
	if err := c.cluster.Apply(ctx, desired); err != nil {
		return err
	}
	for id, addr := range c.cluster.Addresses() {
		log.Printf("%s at http://%s", id, addr)
	}
	<-ctx.Done()
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	app := supervisor.New(supervisor.Config{})
	cluster := httpcluster.New(httpcluster.Config{})
	if err := app.Add("cluster", cluster); err != nil {
		log.Fatal(err)
	}
	// The supervisor starts configuration after the cluster is ready to accept it.
	if err := app.Add("configure", configure{cluster}); err != nil {
		log.Fatal(err)
	}
	if err := app.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
