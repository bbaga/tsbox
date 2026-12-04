// Package httpapi exposes a tsbox.Sandbox over HTTP so a service can mount
// the endpoints under any path it chooses.
//
// Routes, relative to the mount prefix:
//
//	GET  /api.d.ts            TypeScript declarations for the caller's role
//	POST /execute             {"code", "input"?} -> tsbox.Result  (one request, on demand)
//	POST /scripts             {"code"} -> {"scriptId"}            (register once...)
//	POST /scripts/{id}/run    {"input"?} -> tsbox.Result          (...run many times)
//	GET  /stats               cache statistics
//
// Script failures (exceptions, timeouts, permission errors) are reported in
// the Result's "error" field with status 200: the request itself succeeded.
// Transport-level problems use status codes: 400 bad body, 401/403 from the
// Authenticate hook, 404 unknown (or evicted) script id, 413 body too large,
// 422 code that doesn't compile when registering.
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/bbaga/tsbox"
)

// AuthFunc identifies the caller. Typically it reads the user your own
// middleware put in r.Context() and maps it to roles. Returning an error
// rejects the request with 401, or with the error's status code if it
// implements interface{ StatusCode() int }.
type AuthFunc func(r *http.Request) (tsbox.Principal, error)

type Options struct {
	// Authenticate is required: there is no anonymous access.
	Authenticate AuthFunc
	// MaxBodyBytes caps request bodies. Default 256 KiB.
	MaxBodyBytes int64
	// DisableScripts turns off the register-then-run endpoints, leaving only
	// /execute and /api.d.ts.
	DisableScripts bool
	// OnResult, if set, is called after every execution (audit logs, metrics).
	OnResult func(r *http.Request, p tsbox.Principal, res tsbox.Result)
}

type Handler struct {
	sb   *tsbox.Sandbox
	opts Options
	mux  *http.ServeMux
}

// New wraps a sandbox. The sandbox stays owned by the caller (Close it on shutdown).
func New(sb *tsbox.Sandbox, opts Options) (*Handler, error) {
	if sb == nil {
		return nil, errors.New("httpapi: nil sandbox")
	}
	if opts.Authenticate == nil {
		return nil, errors.New("httpapi: Options.Authenticate is required")
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 256 << 10
	}
	h := &Handler{sb: sb, opts: opts, mux: http.NewServeMux()}
	h.Mount(h.mux, "")
	return h, nil
}

// Mount registers the routes on mux under prefix, e.g. "/internal/code".
// Use "" to mount at the root.
func (h *Handler) Mount(mux *http.ServeMux, prefix string) {
	prefix = strings.TrimRight(prefix, "/")
	if prefix != "" && !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	mux.HandleFunc("GET "+prefix+"/api.d.ts", h.authed(h.declarations))
	mux.HandleFunc("POST "+prefix+"/execute", h.authed(h.execute))
	mux.HandleFunc("GET "+prefix+"/stats", h.authed(h.stats))
	if !h.opts.DisableScripts {
		mux.HandleFunc("POST "+prefix+"/scripts", h.authed(h.prepare))
		mux.HandleFunc("POST "+prefix+"/scripts/{id}/run", h.authed(h.run))
	}
}

// ServeHTTP serves the routes relative to "/". For routers other than
// http.ServeMux, mount it with http.StripPrefix, e.g. with chi:
//
//	r.Mount("/code", http.StripPrefix("/code", h))
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

type authedFunc func(w http.ResponseWriter, r *http.Request, p tsbox.Principal)

func (h *Handler) authed(fn authedFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := h.opts.Authenticate(r)
		if err != nil {
			status := http.StatusUnauthorized
			var sc interface{ StatusCode() int }
			if errors.As(err, &sc) {
				status = sc.StatusCode()
			}
			writeError(w, status, err.Error())
			return
		}
		fn(w, r, p)
	}
}

func (h *Handler) declarations(w http.ResponseWriter, r *http.Request, p tsbox.Principal) {
	w.Header().Set("Content-Type", "application/typescript; charset=utf-8")
	_, _ = w.Write([]byte(h.sb.Declarations(p)))
}

type executeRequest struct {
	Code  string          `json:"code"`
	Input json.RawMessage `json:"input,omitempty"`
}

func (h *Handler) execute(w http.ResponseWriter, r *http.Request, p tsbox.Principal) {
	var req executeRequest
	if !h.decode(w, r, &req) {
		return
	}
	if req.Code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	h.result(w, r, p, h.sb.Execute(r.Context(), p, req.Code, req.Input))
}

func (h *Handler) prepare(w http.ResponseWriter, r *http.Request, p tsbox.Principal) {
	var req struct {
		Code string `json:"code"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	if req.Code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	id, err := h.sb.Prepare(req.Code)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"scriptId": id})
}

func (h *Handler) run(w http.ResponseWriter, r *http.Request, p tsbox.Principal) {
	var req struct {
		Input json.RawMessage `json:"input"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	res := h.sb.Run(r.Context(), p, r.PathValue("id"), req.Input)
	if errors.Is(res.Err(), tsbox.ErrUnknownScript) {
		writeError(w, http.StatusNotFound, res.Error)
		return
	}
	h.result(w, r, p, res)
}

func (h *Handler) stats(w http.ResponseWriter, r *http.Request, p tsbox.Principal) {
	n, b := h.sb.CacheStats()
	writeJSON(w, http.StatusOK, map[string]int{"cachedScripts": n, "cacheBytes": b})
}

func (h *Handler) result(w http.ResponseWriter, r *http.Request, p tsbox.Principal, res tsbox.Result) {
	if h.opts.OnResult != nil {
		h.opts.OnResult(r, p, res)
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, h.opts.MaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
