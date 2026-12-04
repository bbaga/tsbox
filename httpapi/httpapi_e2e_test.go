//go:build e2e

package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bbaga/tsbox"
	"github.com/bbaga/tsbox/httpapi"
)

type getIn struct {
	ID string `json:"id"`
}
type item struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type forbidden struct{}

func (forbidden) Error() string   { return "suspended" }
func (forbidden) StatusCode() int { return http.StatusForbidden }

func newSandbox(t *testing.T) *tsbox.Sandbox {
	t.Helper()
	reg := tsbox.NewRegistry()
	tsbox.Register(reg, tsbox.Spec{Name: "getItem", Requires: "items:read", Doc: "Get an item."},
		func(ctx context.Context, in getIn) (item, error) {
			if in.ID == "" {
				return item{}, errors.New("id required")
			}
			return item{ID: in.ID, Name: "item " + in.ID}, nil
		})
	tsbox.Register(reg, tsbox.Spec{Name: "deleteItem", Requires: "items:delete"},
		func(ctx context.Context, in getIn) (bool, error) { return true, nil })
	sb, err := tsbox.New(reg, tsbox.Policy{"reader": {"items:read"}, "admin": {"*"}}, tsbox.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	return sb
}

func auth(r *http.Request) (tsbox.Principal, error) {
	switch r.Header.Get("Authorization") {
	case "Bearer reader":
		return tsbox.Principal{ID: "r", Roles: []string{"reader"}}, nil
	case "Bearer admin":
		return tsbox.Principal{ID: "a", Roles: []string{"admin"}}, nil
	case "Bearer suspended":
		return tsbox.Principal{}, forbidden{}
	}
	return tsbox.Principal{}, errors.New("missing or invalid token")
}

type client struct {
	t    *testing.T
	base string
}

func (c client) do(method, path, token, body string) (int, string) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func field(t *testing.T, body, key string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("not JSON: %s", body)
	}
	return string(m[key])
}

func TestMountUnderPrefix(t *testing.T) {
	var mu sync.Mutex
	var audited []string
	h, err := httpapi.New(newSandbox(t), httpapi.Options{
		Authenticate: auth,
		OnResult: func(r *http.Request, p tsbox.Principal, res tsbox.Result) {
			mu.Lock()
			audited = append(audited, p.ID)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /other", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "service route") })
	h.Mount(mux, "/internal/code/") // trailing slash is normalized
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := client{t, srv.URL}

	if code, body := c.do("GET", "/other", "", ""); code != 200 || body != "service route" {
		t.Fatalf("service route broken: %d %s", code, body)
	}

	// Auth
	if code, body := c.do("POST", "/internal/code/execute", "", `{"code":"return 1"}`); code != 401 || !strings.Contains(body, "invalid token") {
		t.Fatalf("no token: %d %s", code, body)
	}
	if code, _ := c.do("POST", "/internal/code/execute", "suspended", `{"code":"return 1"}`); code != 403 {
		t.Fatalf("custom status not used: %d", code)
	}

	// Declarations are per role
	_, d := c.do("GET", "/internal/code/api.d.ts", "reader", "")
	if !strings.Contains(d, "getItem(input: getIn): Promise<item>") || strings.Contains(d, "deleteItem") {
		t.Fatalf("reader declarations:\n%s", d)
	}
	_, d = c.do("GET", "/internal/code/api.d.ts", "admin", "")
	if !strings.Contains(d, "deleteItem") {
		t.Fatalf("admin declarations:\n%s", d)
	}

	// One request: code + input
	code, body := c.do("POST", "/internal/code/execute", "reader",
		`{"code":"const it = await api.getItem({ id: input.id }); return it.name;","input":{"id":"42"}}`)
	if code != 200 || field(t, body, "result") != `"item 42"` {
		t.Fatalf("execute: %d %s", code, body)
	}
	scriptID := strings.Trim(field(t, body, "scriptId"), `"`)

	// Script errors are 200 with an error field
	code, body = c.do("POST", "/internal/code/execute", "reader", `{"code":"return await api.deleteItem({ id: \"1\" })"}`)
	if code != 200 || field(t, body, "error") == "" {
		t.Fatalf("forbidden call: %d %s", code, body)
	}

	// Register then run; the id from /execute is the same content hash
	code, body = c.do("POST", "/internal/code/scripts", "reader",
		`{"code":"const it = await api.getItem({ id: input.id }); return it.name;"}`)
	if code != 200 || strings.Trim(field(t, body, "scriptId"), `"`) != scriptID {
		t.Fatalf("prepare: %d %s (want id %s)", code, body, scriptID)
	}
	for _, id := range []string{"1", "2"} {
		code, body = c.do("POST", "/internal/code/scripts/"+scriptID+"/run", "reader", fmt.Sprintf(`{"input":{"id":%q}}`, id))
		if code != 200 || field(t, body, "result") != fmt.Sprintf(`"item %s"`, id) {
			t.Fatalf("run %s: %d %s", id, code, body)
		}
	}

	// Transport errors
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/internal/code/scripts/doesnotexist/run", `{"input":null}`, 404},
		{"POST", "/internal/code/scripts", `{"code":"const x: = 1"}`, 422},
		{"POST", "/internal/code/execute", `{"code":`, 400},
		{"POST", "/internal/code/execute", `{"code":"return 1","extra":1}`, 400},
		{"POST", "/internal/code/execute", `{}`, 400},
		{"POST", "/internal/code/execute", `{"code":"` + strings.Repeat("x", 300<<10) + `"}`, 413},
		{"GET", "/internal/code/execute", ``, 405},
	} {
		if code, body := c.do(tc.method, tc.path, "reader", tc.body); code != tc.want {
			t.Errorf("%s %s: got %d want %d (%.100s)", tc.method, tc.path, code, tc.want, body)
		}
	}

	if code, body := c.do("GET", "/internal/code/stats", "reader", ""); code != 200 || field(t, body, "cachedScripts") == "" {
		t.Fatalf("stats: %d %s", code, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(audited) != 4 { // 2 executes + 2 runs
		t.Fatalf("OnResult called %d times: %v", len(audited), audited)
	}
}

func TestServeHTTPWithStripPrefix(t *testing.T) {
	h, _ := httpapi.New(newSandbox(t), httpapi.Options{Authenticate: auth})
	// How you'd mount it on a non-ServeMux router (chi, gorilla, ...).
	srv := httptest.NewServer(http.StripPrefix("/code", h))
	defer srv.Close()
	c := client{t, srv.URL}
	code, body := c.do("POST", "/code/execute", "reader", `{"code":"return (await api.getItem({ id: input })).name","input":"7"}`)
	if code != 200 || field(t, body, "result") != `"item 7"` {
		t.Fatalf("%d %s", code, body)
	}
	id := strings.Trim(field(t, body, "scriptId"), `"`)
	if code, body := c.do("POST", "/code/scripts/"+id+"/run", "reader", `{"input":"8"}`); code != 200 || field(t, body, "result") != `"item 8"` {
		t.Fatalf("%d %s", code, body)
	}
}

func TestDisableScripts(t *testing.T) {
	h, _ := httpapi.New(newSandbox(t), httpapi.Options{Authenticate: auth, DisableScripts: true})
	srv := httptest.NewServer(h)
	defer srv.Close()
	c := client{t, srv.URL}
	if code, _ := c.do("POST", "/scripts", "reader", `{"code":"return 1"}`); code != 404 {
		t.Fatalf("scripts endpoint still mounted: %d", code)
	}
	if code, _ := c.do("POST", "/execute", "reader", `{"code":"return 1"}`); code != 200 {
		t.Fatalf("execute broken: %d", code)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := httpapi.New(newSandbox(t), httpapi.Options{}); err == nil {
		t.Fatal("missing Authenticate accepted")
	}
	if _, err := httpapi.New(nil, httpapi.Options{Authenticate: auth}); err == nil {
		t.Fatal("nil sandbox accepted")
	}
}

// Values your middleware puts in the request context reach registered
// handlers (the documented way to resolve tenants and similar user data).
func TestRequestContextReachesHandlers(t *testing.T) {
	type tenantKey struct{}
	reg := tsbox.NewRegistry()
	tsbox.Register(reg, tsbox.Spec{Name: "tenant", Requires: "me:read"},
		func(ctx context.Context, in struct{}) (string, error) {
			v, _ := ctx.Value(tenantKey{}).(string)
			return v, nil
		})
	sb, err := tsbox.New(reg, tsbox.Policy{"user": {"me:read"}}, tsbox.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	h, _ := httpapi.New(sb, httpapi.Options{Authenticate: func(r *http.Request) (tsbox.Principal, error) {
		return tsbox.Principal{ID: "u1", Roles: []string{"user"}}, nil
	}})
	mux := http.NewServeMux()
	h.Mount(mux, "/code")
	withTenant := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tenantKey{}, "acme")))
	})
	srv := httptest.NewServer(withTenant)
	defer srv.Close()
	c := client{t, srv.URL}
	if code, body := c.do("POST", "/code/execute", "", `{"code":"return await api.tenant({})"}`); code != 200 || field(t, body, "result") != `"acme"` {
		t.Fatalf("%d %s", code, body)
	}
}
