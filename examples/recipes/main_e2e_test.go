//go:build e2e

// Black-box end-to-end test: builds the example service binary, starts it on
// a free port, and drives it over real HTTP like a client would.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type service struct {
	t    *testing.T
	base string
	logs *syncBuffer
}

func startService(t *testing.T) *service {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "recipes")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("build: %v", err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	logs := &syncBuffer{}
	cmd := exec.Command(bin, "-addr", addr)
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("service logs:\n%s", logs.String())
		}
	})

	s := &service{t: t, base: "http://" + addr}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if resp, err := http.Get(s.base + "/healthz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("service did not become healthy; logs:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.logs = logs
	return s
}

// syncBuffer is safe for the exec copier goroutine and the test to share.
// The buffer is a named field, not embedded: embedding would promote
// bytes.Buffer.ReadFrom, which io.Copy would use to write around the lock.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type response struct {
	Status    int
	ScriptID  string          `json:"scriptId"`
	Result    json.RawMessage `json:"result"`
	Error     string          `json:"error"`
	Logs      string          `json:"logs"`
	HostCalls int             `json:"hostCalls"`
	Body      string
}

func (s *service) call(method, path, user string, body any) response {
	s.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, s.base+path, r)
	if user != "" {
		req.Header.Set("X-User", user)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := response{Status: resp.StatusCode, Body: string(raw)}
	_ = json.Unmarshal(raw, &out)
	return out
}

func (s *service) execute(user, code string, input any) response {
	s.t.Helper()
	return s.call("POST", "/v1/code/execute", user, map[string]any{"code": code, "input": input})
}

func TestRecipesService(t *testing.T) {
	s := startService(t)

	t.Run("declarations per role", func(t *testing.T) {
		viewer := s.call("GET", "/v1/code/api.d.ts", "vera", nil).Body
		admin := s.call("GET", "/v1/code/api.d.ts", "alice", nil).Body
		if !strings.Contains(viewer, "getRecipe(") || strings.Contains(viewer, "deleteRecipe(") {
			t.Fatalf("viewer:\n%s", viewer)
		}
		if !strings.Contains(admin, "deleteRecipe(") || !strings.Contains(admin, "interface Recipe") {
			t.Fatalf("admin:\n%s", admin)
		}
	})

	t.Run("one request: code and input", func(t *testing.T) {
		code := `const r = await api.getRecipe({ id: input.id }); return r.name;`
		for id, want := range map[string]string{"r1": `"Tomato soup"`, "r2": `"Mushroom risotto"`} {
			r := s.execute("vera", code, map[string]string{"id": id})
			if r.Status != 200 || string(r.Result) != want {
				t.Fatalf("%s: %+v", id, r)
			}
		}
	})

	t.Run("register then run", func(t *testing.T) {
		reg := s.call("POST", "/v1/code/scripts", "vera", map[string]string{"code": `return (await api.getRecipe({ id: input })).servings`})
		if reg.Status != 200 || reg.ScriptID == "" {
			t.Fatalf("register: %+v", reg)
		}
		run := s.call("POST", "/v1/code/scripts/"+reg.ScriptID+"/run", "vera", map[string]any{"input": "r2"})
		if run.Status != 200 || string(run.Result) != "2" {
			t.Fatalf("run: %+v", run)
		}
		if r := s.call("POST", "/v1/code/scripts/0000/run", "vera", map[string]any{"input": nil}); r.Status != 404 {
			t.Fatalf("unknown id: %+v", r)
		}
	})

	t.Run("multi-call script with logs", func(t *testing.T) {
		r := s.execute("eddie", `
			const [soup] = await api.searchRecipes({ query: "soup" });
			const prices = await Promise.all(soup.ingredients.map(i => api.getIngredientPrice({ name: i.name })));
			console.log("priced", prices.length);
			return prices.map(p => p.currency);`, nil)
		if r.Status != 200 || string(r.Result) != `["EUR","EUR"]` || r.HostCalls != 3 || !strings.Contains(r.Logs, "priced 2") {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("role enforcement", func(t *testing.T) {
		cases := []struct {
			user, code string
			allowed    bool
		}{
			{"vera", `return await api.deleteRecipe({ id: "r9" })`, false},
			{"vera", `return await api.getIngredientPrice({ name: "salt" })`, false},
			{"eddie", `return (await api.updateServings({ id: "r1", servings: 3 })).servings`, true},
			{"eddie", `return await api.createRecipe({ name: "x", servings: 1, ingredients: [] })`, false},
			{"alice", `return (await api.createRecipe({ name: "Pancakes", servings: 2, ingredients: [] })).name`, true},
		}
		for _, c := range cases {
			r := s.execute(c.user, c.code, nil)
			if r.Status != 200 || (r.Error == "") != c.allowed {
				t.Errorf("%s: %s -> %+v (allowed=%v)", c.user, c.code, r, c.allowed)
			}
		}
	})

	t.Run("auth and transport errors", func(t *testing.T) {
		if r := s.execute("", "return 1", nil); r.Status != 401 {
			t.Errorf("anonymous: %+v", r)
		}
		if r := s.execute("mallory", "return 1", nil); r.Status != 401 {
			t.Errorf("unknown user: %+v", r)
		}
		if r := s.call("POST", "/v1/code/execute", "vera", "not an object"); r.Status != 400 {
			t.Errorf("bad body: %+v", r)
		}
		if r := s.call("POST", "/execute", "vera", map[string]string{"code": "return 1"}); r.Status != 404 {
			t.Errorf("routes must only exist under the mount prefix: %+v", r)
		}
	})

	t.Run("sandbox containment", func(t *testing.T) {
		r := s.execute("alice", `
			let imported = "no";
			try { await import("qjs:std"); imported = "yes"; } catch {}
			return [typeof fetch, typeof process, typeof (globalThis as any).std, imported];`, nil)
		if string(r.Result) != `["undefined","undefined","undefined","no"]` {
			t.Fatalf("%+v", r)
		}
		start := time.Now()
		if r := s.execute("alice", `while (true) {}`, nil); r.Error != "execution timed out" || time.Since(start) > 10*time.Second {
			t.Fatalf("infinite loop: %+v", r)
		}
		// Service still healthy afterwards.
		if r := s.execute("vera", `return 1`, nil); string(r.Result) != "1" {
			t.Fatalf("after timeout: %+v", r)
		}
	})

	t.Run("concurrent clients", func(t *testing.T) {
		var wg sync.WaitGroup
		errs := make(chan string, 40)
		for i := range 40 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := []string{"r1", "r2"}[i%2]
				r := s.execute("vera", `return (await api.getRecipe({ id: input })).id`, id)
				if string(r.Result) != fmt.Sprintf("%q", id) {
					errs <- fmt.Sprintf("%s: %+v", id, r)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Error(e)
		}
	})

	t.Run("audit log", func(t *testing.T) {
		s.execute("alice", `return await api.deleteRecipe({ id: "r2" })`, nil)
		time.Sleep(50 * time.Millisecond)
		if !strings.Contains(s.logs.String(), "audit: alice deleted recipe r2") {
			t.Fatalf("audit line missing:\n%s", s.logs.String())
		}
	})
}
