package httpapi_test

import (
	"errors"
	"log"
	"log/slog"
	"net/http"

	"github.com/bbaga/tsbox"
	"github.com/bbaga/tsbox/httpapi"
)

// Mount the endpoints under a prefix of your choice, next to your own routes.
// (Examples are compiled but not run by `go test`: they need the engine.)
func Example() {
	var sb *tsbox.Sandbox // from tsbox.New

	h, err := httpapi.New(sb, httpapi.Options{
		Authenticate: func(r *http.Request) (tsbox.Principal, error) {
			user := r.Header.Get("X-User") // use your real authentication here
			if user == "" {
				return tsbox.Principal{}, errors.New("unauthenticated") // → 401
			}
			return tsbox.Principal{ID: user, Roles: []string{"viewer"}}, nil
		},
		OnResult: func(r *http.Request, p tsbox.Principal, res tsbox.Result) {
			slog.Info("tsbox run", "user", p.ID, "script", res.ScriptID, "ms", res.DurationMs, "error", res.Error)
		},
	})
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {})
	h.Mount(mux, "/v1/code") // → /v1/code/execute, /v1/code/api.d.ts, …
	log.Fatal(http.ListenAndServe(":8080", mux))
}

// With routers other than http.ServeMux, use the Handler with StripPrefix.
func ExampleHandler_ServeHTTP() {
	var h *httpapi.Handler    // from httpapi.New
	mux := http.NewServeMux() // stands in for chi, gorilla, …
	mux.Handle("/v1/code/", http.StripPrefix("/v1/code", h))
}
