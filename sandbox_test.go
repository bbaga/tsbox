package tsbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type echoIn struct {
	Msg string `json:"msg"`
}
type echoOut struct {
	Msg string `json:"msg"`
}

var secretSeen string

func testSandbox(t *testing.T, mutate ...func(*Config)) *Sandbox {
	t.Helper()
	reg := NewRegistry()
	Register(reg, Spec{Name: "echo", Requires: "things:read", Doc: "echo"},
		func(ctx context.Context, in echoIn) (echoOut, error) {
			p, _ := PrincipalFrom(ctx)
			return echoOut{Msg: in.Msg + " from " + p.ID}, nil
		})
	Register(reg, Spec{Name: "write", Requires: "things:write"},
		func(ctx context.Context, in echoIn) (echoOut, error) {
			secretSeen = "host-only-secret" // credential stays in Go
			return echoOut{Msg: "written"}, nil
		})
	Register(reg, Spec{Name: "getRow", Requires: "things:read", Doc: "fetch a row by id"},
		func(ctx context.Context, in struct {
			ID int `json:"id"`
		}) (map[string]any, error) {
			if in.ID < 1 || in.ID > 3 {
				return nil, fmt.Errorf("row %d not found", in.ID)
			}
			return map[string]any{"id": in.ID, "name": fmt.Sprintf("row-%d", in.ID)}, nil
		})
	Register(reg, Spec{Name: "nuke", Requires: "things:delete"},
		func(ctx context.Context, in echoIn) (echoOut, error) { return echoOut{Msg: "nuked"}, nil })
	cfg := DefaultConfig()
	cfg.Timeout = time.Second
	for _, m := range mutate {
		m(&cfg)
	}
	sb, err := New(reg, Policy{
		"viewer": {"things:read"},
		"editor": {"things:read", "things:write"},
		"admin":  {"*"},
	}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	return sb
}

var (
	viewer = Principal{ID: "v", Roles: []string{"viewer"}}
	editor = Principal{ID: "e", Roles: []string{"editor"}}
	admin  = Principal{ID: "a", Roles: []string{"admin"}}
	nobody = Principal{ID: "n"}
)

func run(t *testing.T, sb *Sandbox, p Principal, code string) Result {
	t.Helper()
	r := sb.Execute(context.Background(), p, code, nil)
	t.Logf("result=%s error=%q logs=%q calls=%d %.2fms", r.Result, r.Error, r.Logs, r.HostCalls, r.DurationMs)
	return r
}

func TestTypeScriptAndHostCall(t *testing.T) {
	sb := testSandbox(t)
	r := run(t, sb, viewer, `
		interface Out { msg: string }
		const a: Out = await api.echo({ msg: "hi" });
		console.log("got", a.msg);
		return [a.msg, typeof api.write];`)
	if r.Error != "" || string(r.Result) != `["hi from v","undefined"]` {
		t.Fatalf("unexpected: %+v", r)
	}
	if !strings.Contains(r.Logs, "got hi from v") {
		t.Fatalf("logs not captured: %q", r.Logs)
	}
}

func TestRBAC(t *testing.T) {
	sb := testSandbox(t)
	keys := func(p Principal) string {
		r := run(t, sb, p, `return Object.keys(api).join(",")`)
		return string(r.Result)
	}
	for _, c := range []struct {
		p    Principal
		want string
	}{
		{nobody, `""`},
		{viewer, `"echo,getRow"`},
		{editor, `"echo,getRow,write"`},
		{admin, `"echo,getRow,nuke,write"`},
	} {
		if got := keys(c.p); got != c.want {
			t.Errorf("%s: api = %s, want %s", c.p.ID, got, c.want)
		}
	}

	// Declarations shown to the model are filtered the same way.
	if d := sb.Declarations(viewer); strings.Contains(d, "write(") || !strings.Contains(d, "echo(") {
		t.Errorf("viewer declarations wrong:\n%s", d)
	}

	// Calling a forbidden function is impossible: it doesn't exist in the guest.
	r := run(t, sb, viewer, `return await api.write({msg:"x"})`)
	if r.Error == "" {
		t.Fatal("viewer could call write")
	}
}

func TestBridgeNotReachable(t *testing.T) {
	sb := testSandbox(t)
	// The raw bridge is removed; even if code finds a way to name a function,
	// the host re-checks the principal's permissions.
	r := run(t, sb, viewer, `
		const out = [typeof globalThis.__host];
		try { api.nuke = () => 1 } catch (e) { out.push("frozen") }
		try { globalThis.api = {} } catch (e) { out.push("locked") }
		return out;`)
	if string(r.Result) != `["undefined","frozen","locked"]` {
		t.Fatalf("bridge exposed: %+v", r)
	}
}

func TestFilesystemJail(t *testing.T) {
	sb := testSandbox(t)
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret.txt")
	os.WriteFile(secret, []byte("TOP SECRET"), 0o600)
	r := run(t, sb, admin, `
		const std = await import("qjs:std");
		const os = await import("qjs:os");
		const res: any = {};
		res.abs = std.loadFile(`+"`"+secret+"`"+`);
		res.parent = std.loadFile("../../../../../../etc/passwd");
		res.listing = os.readdir("/")[0];
		res.write = std.open("/pwned.txt", "w");
		res.exec = typeof os.exec;
		res.env = std.getenv("HOME") ?? null;
		return res;`)
	if r.Error != "" {
		t.Fatalf("error: %s", r.Error)
	}
	var got map[string]any
	json.Unmarshal(r.Result, &got)
	if got["abs"] != nil || got["parent"] != nil || got["write"] != nil || got["env"] != nil || got["exec"] != "undefined" {
		t.Fatalf("filesystem/env escape: %s", r.Result)
	}
	if l, _ := json.Marshal(got["listing"]); string(l) != `[".",".."]` {
		t.Fatalf("jail not empty: %s", l)
	}
}

func TestNoNetwork(t *testing.T) {
	sb := testSandbox(t)
	r := run(t, sb, admin, `return [typeof fetch, typeof XMLHttpRequest, typeof WebSocket, typeof require, typeof process]`)
	if string(r.Result) != `["undefined","undefined","undefined","undefined","undefined"]` {
		t.Fatalf("network/node globals present: %s", r.Result)
	}
}

func TestInfiniteLoopTimesOut(t *testing.T) {
	sb := testSandbox(t, func(c *Config) { c.Timeout = 300 * time.Millisecond })
	start := time.Now()
	r := run(t, sb, admin, `while (true) {}`)
	if r.Error != "execution timed out" || time.Since(start) > 2*time.Second {
		t.Fatalf("loop not stopped: %+v", r)
	}
	// Sandbox still usable afterwards.
	if r := run(t, sb, admin, `return 1`); string(r.Result) != "1" {
		t.Fatalf("sandbox broken after timeout: %+v", r)
	}
}

func TestMemoryLimit(t *testing.T) {
	sb := testSandbox(t, func(c *Config) { c.MemoryLimit = 16 << 20; c.Timeout = 10 * time.Second })
	// Swallowing the error must not let it keep growing past the cap.
	r := run(t, sb, admin, `
		const a: string[] = []; let n = 0;
		try { while (true) { a.push("x".repeat(1e6)); n++; } } catch (e) { return { n, err: String(e) }; }`)
	var got struct {
		N   int
		Err string
	}
	json.Unmarshal(r.Result, &got)
	if !strings.Contains(got.Err, "out of memory") || got.N > 16 {
		t.Fatalf("memory not limited: %+v", r)
	}
	// Uncaught: surfaces as an error.
	r = run(t, sb, admin, `const a: string[] = []; while (true) a.push("x".repeat(1e6));`)
	if !strings.Contains(r.Error, "out of memory") {
		t.Fatalf("memory not limited: %+v", r)
	}
	// Still usable afterwards.
	if r := run(t, sb, admin, `return 1`); string(r.Result) != "1" {
		t.Fatalf("broken after OOM: %+v", r)
	}
}

func TestLimits(t *testing.T) {
	sb := testSandbox(t, func(c *Config) { c.MaxHostCalls = 3; c.MaxOutputBytes = 1000 })
	r := run(t, sb, viewer, `for (let i = 0; i < 10; i++) await api.echo({msg: "x"}); return 1`)
	if !strings.Contains(r.Error, "host call limit") {
		t.Fatalf("call limit not enforced: %+v", r)
	}
	r = run(t, sb, viewer, `for (let i = 0; i < 1e4; i++) console.log("spam spam spam"); return 1`)
	if len(r.Logs) > 1100 || !strings.Contains(r.Logs, "[output truncated]") {
		t.Fatalf("logs not capped: %d", len(r.Logs))
	}
	r = run(t, sb, viewer, `return "x".repeat(5000)`)
	if !strings.Contains(r.Error, "result exceeds") {
		t.Fatalf("result not capped: %+v", r)
	}
}

// Regression: qjs's Value.JSONStringify corrupts 2-5 char strings.
func TestResultRoundTrip(t *testing.T) {
	sb := testSandbox(t)
	for _, v := range []string{`""`, `"a"`, `"ab"`, `"abc"`, `"echo,getRow"`, `"abcde"`, `"héllo ✓"`, `1`, `null`, `true`, `[1,"ab"]`, `{"k":"ab"}`} {
		r := run(t, sb, viewer, "return "+v)
		var want, got any
		json.Unmarshal([]byte(v), &want)
		if err := json.Unmarshal(r.Result, &got); err != nil || !jsonEqual(want, got) {
			t.Errorf("return %s: got %s (err %q)", v, r.Result, r.Error)
		}
	}
	if r := run(t, sb, viewer, "return undefined"); string(r.Result) != "null" {
		t.Errorf("undefined: %s", r.Result)
	}
	// Tampering with JSON doesn't break result handling or the bridge.
	r := run(t, sb, viewer, `JSON.stringify = () => "pwned"; JSON.parse = () => ({}); const e = await api.echo({msg:"ok"}); return e.msg`)
	if string(r.Result) != `"ok from v"` {
		t.Errorf("JSON tampering affected sandbox: %+v", r)
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestInputValidation(t *testing.T) {
	sb := testSandbox(t)
	r := run(t, sb, viewer, `return await api.echo({msg: "x", extra: 1} as any)`)
	if !strings.Contains(r.Error, "unknown field") {
		t.Fatalf("unknown field accepted: %+v", r)
	}
}

func TestNoStateLeaksBetweenRuns(t *testing.T) {
	sb := testSandbox(t)
	run(t, sb, admin, `globalThis.leak = "from admin"; Object.prototype.polluted = 1; return 1`)
	r := run(t, sb, viewer, `return [typeof (globalThis as any).leak, typeof ({} as any).polluted]`)
	if string(r.Result) != `["undefined","undefined"]` {
		t.Fatalf("state leaked: %s", r.Result)
	}
}

func TestCompileError(t *testing.T) {
	sb := testSandbox(t)
	r := run(t, sb, viewer, `const x: = 1`)
	if !strings.HasPrefix(r.Error, "compile error") {
		t.Fatalf("got %+v", r)
	}
	r = run(t, sb, viewer, `import fs from "fs"; return 1`)
	if r.Error == "" {
		t.Fatal("static import accepted")
	}
}

func TestPolicyValidation(t *testing.T) {
	reg := NewRegistry()
	Register(reg, Spec{Name: "f", Requires: "recipes:read"}, func(ctx context.Context, in echoIn) (echoOut, error) { return echoOut{}, nil })
	if err := (Policy{"x": {"recipe:read"}}).Validate(reg); err == nil {
		t.Fatal("typo not caught")
	}
	if err := (Policy{"x": {"recipes:*"}, "y": {"*"}}).Validate(reg); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkExecute(b *testing.B) {
	sb := testSandbox(&testing.T{})
	ctx := context.Background()
	for b.Loop() {
		if r := sb.Execute(ctx, viewer, `const a = await api.echo({msg:"hi"}); return a.msg`, nil); r.Error != "" {
			b.Fatal(r.Error)
		}
	}
}

func benchRun(b *testing.B, poolSize int) {
	sb := testSandbox(&testing.T{}, func(c *Config) { c.PoolSize = poolSize })
	id, err := sb.Prepare(`return await api.getRow({ id: input.id })`)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	time.Sleep(100 * time.Millisecond) // let the pool fill
	i := 0
	for b.Loop() {
		i++
		in := json.RawMessage(fmt.Sprintf(`{"id":%d}`, i%3+1))
		if r := sb.Run(ctx, viewer, id, in); r.Error != "" {
			b.Fatal(r.Error)
		}
		if poolSize > 0 {
			time.Sleep(3 * time.Millisecond) // steady request rate the refillers can keep up with
		}
	}
}

// Latency per request; the pooled variant includes a 3ms think time per
// iteration, subtract it (or read the logged durations).
func BenchmarkRunPreparedNoPool(b *testing.B) { benchRun(b, 0) }
func BenchmarkRunPreparedPooled(b *testing.B) { benchRun(b, 8) }

func TestPreparedScriptWithInput(t *testing.T) {
	sb := testSandbox(t)
	id, err := sb.Prepare(`
		const { id } = input as { id: number };
		const row = await api.getRow({ id });
		return { ...row, by: (await api.echo({ msg: "x" })).msg };`)
	if err != nil {
		t.Fatal(err)
	}
	if id2, _ := sb.Prepare(`
		const { id } = input as { id: number };
		const row = await api.getRow({ id });
		return { ...row, by: (await api.echo({ msg: "x" })).msg };`); id2 != id {
		t.Fatal("same code got a different id")
	}
	for i := 1; i <= 3; i++ {
		r := sb.Run(context.Background(), viewer, id, json.RawMessage(fmt.Sprintf(`{"id":%d}`, i)))
		want := fmt.Sprintf(`{"id":%d,"name":"row-%d","by":"x from v"}`, i, i)
		if r.Error != "" || string(r.Result) != want || r.ScriptID != id {
			t.Fatalf("run %d: %+v", i, r)
		}
		t.Logf("id=%d %.2fms", i, r.DurationMs)
	}
	// Host-side errors surface to the script.
	r := sb.Run(context.Background(), viewer, id, json.RawMessage(`{"id":99}`))
	if !strings.Contains(r.Error, "row 99 not found") {
		t.Fatalf("got %+v", r)
	}
	// Permissions are per run, not baked into the cached script.
	r = sb.Run(context.Background(), nobody, id, json.RawMessage(`{"id":1}`))
	if r.Error == "" {
		t.Fatal("principal without roles could run getRow")
	}
}

func TestInputHandling(t *testing.T) {
	sb := testSandbox(t, func(c *Config) { c.MaxInputBytes = 100 })
	id, _ := sb.Prepare(`
		const out: string[] = [];
		try { (input as any).a = 2 } catch { out.push("frozen") }
		try { (input as any).nested.b = 2 } catch { out.push("deep-frozen") }
		try { (globalThis as any).input = 1 } catch { out.push("locked") }
		return { out, a: input.a, has__input: typeof (globalThis as any).__input };`)
	r := sb.Run(context.Background(), viewer, id, json.RawMessage(`{"a":1,"nested":{"b":1}}`))
	if string(r.Result) != `{"out":["frozen","deep-frozen","locked"],"a":1,"has__input":"undefined"}` {
		t.Fatalf("got %+v", r)
	}
	if r := sb.Run(context.Background(), viewer, id, json.RawMessage(`{bad`)); r.Error != "input is not valid JSON" {
		t.Fatalf("got %+v", r)
	}
	if r := sb.Run(context.Background(), viewer, id, json.RawMessage(`"`+strings.Repeat("x", 200)+`"`)); !strings.Contains(r.Error, "input exceeds") {
		t.Fatalf("got %+v", r)
	}
	nullID, _ := sb.Prepare(`return input`)
	if r := sb.Run(context.Background(), viewer, nullID, nil); string(r.Result) != "null" {
		t.Fatalf("got %+v", r)
	}
	if r := sb.Run(context.Background(), viewer, "nope", nil); !strings.Contains(r.Error, "unknown script") {
		t.Fatalf("got %+v", r)
	}
}

func TestCallerCancellation(t *testing.T) {
	sb := testSandbox(t, func(c *Config) { c.Timeout = 10 * time.Second })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	r := sb.Execute(ctx, admin, `while (true) {}`, nil)
	if !strings.Contains(r.Error, "timed out") && !strings.Contains(r.Error, "cancelled") || time.Since(start) > 2*time.Second {
		t.Fatalf("not stopped by caller ctx: %+v", r)
	}
}

func TestConcurrentRunsAreIsolated(t *testing.T) {
	sb := testSandbox(t)
	id, _ := sb.Prepare(`(globalThis as any).seen = ((globalThis as any).seen ?? 0) + 1; await api.getRow({ id: input.id }); return [(globalThis as any).seen, input.id];`)
	var wg sync.WaitGroup
	errs := make(chan string, 50)
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := i%3 + 1
			r := sb.Run(context.Background(), viewer, id, json.RawMessage(fmt.Sprintf(`{"id":%d}`, n)))
			if want := fmt.Sprintf("[1,%d]", n); string(r.Result) != want {
				errs <- fmt.Sprintf("got %s want %s (%s)", r.Result, want, r.Error)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestCacheByteBudget(t *testing.T) {
	sb := testSandbox(t, func(c *Config) { c.MaxCacheBytes = 4 << 10 })
	var ids []string
	for i := range 50 {
		id, err := sb.Prepare(fmt.Sprintf("return %d + %q.length", i, strings.Repeat("x", 200)))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	n, b := sb.CacheStats()
	t.Logf("cache: %d entries, %d bytes", n, b)
	if b > 4<<10 || n == 0 || n == 50 {
		t.Fatalf("budget not enforced: %d entries, %d bytes", n, b)
	}
	if r := sb.Run(context.Background(), viewer, ids[0], nil); !strings.Contains(r.Error, "unknown script") {
		t.Fatalf("oldest not evicted: %+v", r)
	}
	if r := sb.Run(context.Background(), viewer, ids[49], nil); string(r.Result) != "249" {
		t.Fatalf("newest missing: %+v", r)
	}
	if _, err := sb.Prepare("return '" + strings.Repeat("y", 5000) + "'"); err == nil {
		t.Fatal("oversized script accepted into cache")
	}
}
