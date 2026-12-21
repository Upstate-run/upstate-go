package upstate_test

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Upstate-run/upstate-go"
)

func Example() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := load(r.PathValue("id")); err != nil {
			upstate.Notify(err, r) // a handled error, with this request's route and id
			http.Error(w, "not found", http.StatusNotFound)
		}
	})

	srv := &http.Server{Addr: ":8080", Handler: upstate.Middleware(mux)}
	go srv.ListenAndServe()

	// At shutdown, send what is still queued.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	_ = upstate.Flush(ctx)
}

func load(string) error { return errors.New("not found") }
