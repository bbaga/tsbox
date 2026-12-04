package tsbox

// Unit tests: pure Go logic only, no QuickJS runtime is started.
// Tests that execute code in the sandbox live in *_e2e_test.go (-tags e2e).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- lru ----

func TestLRUEvictsLeastRecentlyUsedByBytes(t *testing.T) {
	c := newLRU(30) // each entry below is 10 bytes (key 1 + val 9)
	c.add("a", "aaaaaaaaa")
	c.add("b", "bbbbbbbbb")
	c.add("c", "ccccccccc")
	if _, ok := c.get("a"); !ok { // touch a: b is now least recently used
		t.Fatal("a missing")
	}
	c.add("d", "ddddddddd")
	if _, ok := c.get("b"); ok {
		t.Fatal("b should have been evicted")
	}
	for _, k := range []string{"a", "c", "d"} {
		if _, ok := c.get(k); !ok {
			t.Fatalf("%s evicted", k)
		}
	}
	if n, b := c.stats(); n != 3 || b != 30 {
		t.Fatalf("stats = %d entries, %d bytes", n, b)
	}
}

func TestLRURejectsOversizedAndDedupes(t *testing.T) {
	c := newLRU(10)
	if c.add("k", strings.Repeat("x", 10)) {
		t.Fatal("entry larger than budget was cached")
	}
	if !c.add("k", "v") || !c.add("k", "other") {
		t.Fatal("add failed")
	}
	if v, _ := c.get("k"); v != "v" {
		t.Fatalf("re-adding an existing key must keep the original, got %q", v)
	}
	if n, b := c.stats(); n != 1 || b != 2 {
		t.Fatalf("stats = %d entries, %d bytes", n, b)
	}
}

// ---- rbac ----

func TestPermissionSetHas(t *testing.T) {
	cases := []struct {
		grants []Permission
		want   Permission
		ok     bool
	}{
		{[]Permission{"recipes:read"}, "recipes:read", true},
		{[]Permission{"recipes:read"}, "recipes:write", false},
		{[]Permission{"recipes:*"}, "recipes:delete", true},
		{[]Permission{"recipes:*"}, "prices:read", false},
		{[]Permission{"*"}, "anything:at_all", true},
		{nil, "recipes:read", false},
		{[]Permission{"recipes"}, "recipes:read", false},
	}
	for _, c := range cases {
		set := PermissionSet{}
		for _, g := range c.grants {
			set[g] = struct{}{}
		}
		if got := set.Has(c.want); got != c.ok {
			t.Errorf("%v.Has(%q) = %v, want %v", c.grants, c.want, got, c.ok)
		}
	}
}

func TestPolicyResolve(t *testing.T) {
	p := Policy{"viewer": {"a:read"}, "editor": {"a:read", "a:write"}}
	set := p.Resolve(Principal{Roles: []string{"viewer", "editor", "ghost"}})
	if len(set) != 2 || !set.Has("a:write") {
		t.Fatalf("union of roles wrong: %v", set)
	}
	if len(p.Resolve(Principal{Roles: []string{"ghost"}})) != 0 {
		t.Fatal("unknown role granted something")
	}
}

func TestPolicyValidate(t *testing.T) {
	reg := NewRegistry()
	Register(reg, Spec{Name: "f", Requires: "recipes:read"}, func(ctx context.Context, in struct{}) (int, error) { return 0, nil })
	for _, bad := range []Policy{{"x": {"recipe:read"}}, {"x": {"prices:*"}}, {"x": {"recipes"}}} {
		if err := bad.Validate(reg); err == nil {
			t.Errorf("%v: typo not caught", bad)
		}
	}
	if err := (Policy{"x": {"recipes:*"}, "y": {"*"}, "z": {"recipes:read"}}).Validate(reg); err != nil {
		t.Fatal(err)
	}
}

func TestPrincipalFromContext(t *testing.T) {
	if _, ok := PrincipalFrom(context.Background()); ok {
		t.Fatal("principal in empty context")
	}
	ctx := WithPrincipal(context.Background(), Principal{ID: "u"})
	if p, ok := PrincipalFrom(ctx); !ok || p.ID != "u" {
		t.Fatal("principal not found")
	}
}

// ---- registry ----

func TestRegisterValidatesSpec(t *testing.T) {
	noop := func(ctx context.Context, in struct{}) (int, error) { return 0, nil }
	for name, spec := range map[string]Spec{
		"bad name":   {Name: "has space", Requires: "a:b"},
		"leading 1":  {Name: "1abc", Requires: "a:b"},
		"no perm":    {Name: "ok"},
		"empty name": {Requires: "a:b"},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic")
				}
			}()
			Register(NewRegistry(), spec, noop)
		})
	}
	t.Run("duplicate", func(t *testing.T) {
		reg := NewRegistry()
		Register(reg, Spec{Name: "f", Requires: "a:b"}, noop)
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic")
			}
		}()
		Register(reg, Spec{Name: "f", Requires: "a:b"}, noop)
	})
}

func TestHostFuncCallDecodesJSON(t *testing.T) {
	type in struct {
		ID int `json:"id"`
	}
	reg := NewRegistry()
	Register(reg, Spec{Name: "get", Requires: "a:read"}, func(ctx context.Context, in in) (map[string]int, error) {
		if in.ID < 0 {
			return nil, errors.New("negative")
		}
		return map[string]int{"double": in.ID * 2}, nil
	})
	call := reg.funcs["get"].call
	ctx := context.Background()

	if out, err := call(ctx, []byte(`{"id":21}`)); err != nil || string(out) != `{"double":42}` {
		t.Fatalf("got %s, %v", out, err)
	}
	if _, err := call(ctx, []byte(`{"id":1,"extra":true}`)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown field accepted: %v", err)
	}
	if _, err := call(ctx, []byte(`{"id":"x"}`)); err == nil {
		t.Fatal("wrong type accepted")
	}
	if _, err := call(ctx, []byte(`{"id":-1}`)); err == nil || err.Error() != "negative" {
		t.Fatalf("handler error not propagated: %v", err)
	}
}

func TestAllowedFiltersAndSorts(t *testing.T) {
	reg := NewRegistry()
	noop := func(ctx context.Context, in struct{}) (int, error) { return 0, nil }
	Register(reg, Spec{Name: "zeta", Requires: "a:read"}, noop)
	Register(reg, Spec{Name: "alpha", Requires: "a:read"}, noop)
	Register(reg, Spec{Name: "drop", Requires: "a:delete"}, noop)
	got := reg.allowed(PermissionSet{"a:read": {}})
	if strings.Join(got, ",") != "alpha,zeta" {
		t.Fatalf("got %v", got)
	}
}

// ---- tsgen ----

type tsNode struct {
	Name     string            `json:"name" doc:"Display name"`
	Children []*tsNode         `json:"children,omitempty"`
	Meta     map[string]string `json:"meta"`
	Created  time.Time         `json:"created"`
	Raw      []byte            `json:"raw"`
	Times    []time.Time       `json:"times"`
	Score    float64           `json:"score,omitzero"`
	Ignored  string            `json:"-"`
	NoTag    bool
	private  int
	Any      any `json:"any"`
}

func TestDeclarations(t *testing.T) {
	_ = tsNode{}.private // unexported fields must never be declared
	reg := NewRegistry()
	Register(reg, Spec{Name: "getNode", Requires: "n:read", Doc: "Fetch a node. */ injection attempt"},
		func(ctx context.Context, in struct {
			ID string `json:"id"`
		}) (tsNode, error) {
			return tsNode{}, nil
		})
	Register(reg, Spec{Name: "count", Requires: "n:read"},
		func(ctx context.Context, in []int) (int, error) { return 0, nil })
	d := reg.declarations([]string{"count", "getNode"})

	for _, want := range []string{
		"interface tsNode {",
		"  /** Display name */\n  name: string;",
		"  children?: (tsNode | null)[];",
		"  meta: Record<string, string>;",
		"  created: string /* RFC 3339 */;",
		"  raw: string /* base64 */;",
		"  times: (string /* RFC 3339 */)[];",
		"  score?: number;",
		"  NoTag: boolean;",
		"  any: unknown;",
		"  count(input: number[]): Promise<number>;",
		"  getNode(input: {\n  id: string;\n}): Promise<tsNode>;",
		"/** Fetch a node. * / injection attempt */",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("missing %q in:\n%s", want, d)
		}
	}
	for _, unwanted := range []string{"Ignored", "private"} {
		if strings.Contains(d, unwanted) {
			t.Errorf("%s leaked into declarations:\n%s", unwanted, d)
		}
	}
	if strings.Count(d, "interface tsNode") != 1 {
		t.Errorf("recursive type emitted more than once:\n%s", d)
	}
}

// ---- engine loading (no real engine needed) ----

// Minimal hand-assembled wasm modules.
var (
	wasmEmpty = []byte("\x00asm\x01\x00\x00\x00")
	// (module (import "env" "foo" (func)))
	wasmForeignImport = []byte("\x00asm\x01\x00\x00\x00" +
		"\x01\x04\x01\x60\x00\x00" + // type section: () -> ()
		"\x02\x0b\x01\x03env\x03foo\x00\x00") // import section: env.foo
)

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestLoadEngineSources(t *testing.T) {
	t.Setenv(envEnginePath, "")
	t.Setenv(envEngineSHA256, "")

	if _, err := loadEngine(Config{}); err == nil || !strings.Contains(err.Error(), "no engine configured") {
		t.Fatalf("missing engine: %v", err)
	}

	// Bytes, with an explicit hash.
	if b, err := loadEngine(Config{Engine: wasmEmpty, EngineSHA256: sha(wasmEmpty)}); err != nil || !bytes.Equal(b, wasmEmpty) {
		t.Fatalf("bytes: %v", err)
	}

	// Path from config and from the environment; hash from the environment.
	path := filepath.Join(t.TempDir(), "engine.wasm")
	os.WriteFile(path, wasmEmpty, 0o644)
	if _, err := loadEngine(Config{EnginePath: path, EngineSHA256: sha(wasmEmpty)}); err != nil {
		t.Fatalf("path: %v", err)
	}
	t.Setenv(envEnginePath, path)
	t.Setenv(envEngineSHA256, strings.ToUpper(sha(wasmEmpty)))
	if _, err := loadEngine(Config{}); err != nil {
		t.Fatalf("env: %v", err)
	}

	// Missing file.
	if _, err := loadEngine(Config{EnginePath: path + ".missing", EngineSHA256: sha(wasmEmpty)}); err == nil || !strings.Contains(err.Error(), "installing-the-engine") {
		t.Fatalf("missing file should point to install docs: %v", err)
	}
}

func TestLoadEngineVerifiesHash(t *testing.T) {
	t.Setenv(envEnginePath, "")
	t.Setenv(envEngineSHA256, "")
	_, err := loadEngine(Config{Engine: wasmEmpty, EngineSHA256: strings.Repeat("0", 64)})
	if err == nil || !strings.Contains(err.Error(), sha(wasmEmpty)) {
		t.Fatalf("tampered engine accepted or error lacks actual hash: %v", err)
	}
	if EngineSHA256 == "" {
		// Until an official engine is pinned, a hash must always be given.
		if _, err := loadEngine(Config{Engine: wasmEmpty}); err == nil {
			t.Fatal("engine accepted without any expected hash")
		}
	}
}

func TestNewEngineRejectsForeignModules(t *testing.T) {
	cfg := DefaultConfig()
	ctx := context.Background()
	if _, err := newEngine(ctx, wasmEmpty, cfg, ""); err == nil || !strings.Contains(err.Error(), "does not export tsbox_init") {
		t.Fatalf("module without tsbox exports: %v", err)
	}
	if _, err := newEngine(ctx, wasmForeignImport, cfg, ""); err == nil || !strings.Contains(err.Error(), "env.foo") {
		t.Fatalf("module with foreign import: %v", err)
	}
	if _, err := newEngine(ctx, []byte("garbage"), cfg, ""); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestFixedClock(t *testing.T) {
	ts := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := FixedClock(ts)(); !got.Equal(ts) {
		t.Fatal(got)
	}
}

// ---- transpile / prelude ----

func TestTranspile(t *testing.T) {
	js, err := transpile(`interface X { a: number } const x: X = { a: 1 }; return x.a as number;`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(js, "interface") || strings.Contains(js, ": X") || !strings.Contains(js, "__run(async") {
		t.Fatalf("types not stripped or wrapper missing:\n%s", js)
	}
	for _, bad := range []string{`const x: = 1`, `import fs from "fs"; return 1`, `export const a = 1`} {
		if _, err := transpile(bad); err == nil || !strings.HasPrefix(err.Error(), "compile error") {
			t.Errorf("%q: got %v", bad, err)
		}
	}
}

func TestPreludeRunEmbedsNamesAndInputAsData(t *testing.T) {
	p := preludeRun([]string{"getA", "listB"}, json.RawMessage(`{"q":"it's \"quoted\" </script>\u2028"}`))
	want := `__setup(["getA","listB"], "{\"q\":\"it's \\\"quoted\\\" \u003c/script\u003e\\u2028\"}");`
	if p != want {
		t.Fatalf("got  %s\nwant %s", p, want)
	}
	if got := preludeRun(nil, json.RawMessage("null")); got != `__setup([], "null");` {
		t.Fatalf("empty allowlist: %s", got)
	}
}

func TestPreludeSetupRemovesBridges(t *testing.T) {
	for _, want := range []string{"delete globalThis.__host", "delete globalThis.__log", "delete globalThis.__setup", `lock("api"`, `lock("input"`} {
		if !strings.Contains(preludeSetup, want) {
			t.Errorf("preludeSetup missing %q", want)
		}
	}
}

// ---- small helpers ----

func TestLimitedWriter(t *testing.T) {
	var buf bytes.Buffer
	w := &limitedWriter{buf: &buf, max: 10}
	for range 5 {
		if n, err := w.Write([]byte("abcd")); n != 4 || err != nil {
			t.Fatal("writer must report full writes to avoid breaking callers")
		}
	}
	if buf.String() != "abcdabcdab\n[output truncated]" {
		t.Fatalf("got %q", buf.String())
	}
}

func TestResultErr(t *testing.T) {
	if (Result{Result: json.RawMessage("1")}).Err() != nil {
		t.Fatal("success has error")
	}
	if err := (Result{Error: "boom"}).Err(); err == nil || err.Error() != "boom" {
		t.Fatalf("got %v", err)
	}
	if err := (Result{err: ErrUnknownScript, Error: ErrUnknownScript.Error()}).Err(); !errors.Is(err, ErrUnknownScript) {
		t.Fatalf("typed error lost: %v", err)
	}
}

func TestClassify(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	<-ctx.Done()
	if got := classify(ctx, errors.New("x")); got != "execution timed out" {
		t.Fatal(got)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if got := classify(ctx2, errors.New("x")); got != "execution cancelled" {
		t.Fatal(got)
	}
	if got := classify(context.Background(), errors.New("x")); got != "x" {
		t.Fatal(got)
	}
}
