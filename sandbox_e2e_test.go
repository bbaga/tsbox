//go:build e2e

package tsbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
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
	if os.Getenv("TSBOX_ENGINE_PATH") == "" {
		t.Fatal("e2e tests need the engine: run `make test-e2e`, or build it with engine/build.sh and set TSBOX_ENGINE_PATH and TSBOX_ENGINE_SHA256")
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

func TestNoHostModulesOrIO(t *testing.T) {
	sb := testSandbox(t)
	// The engine has no module loader: every dynamic import fails.
	for _, spec := range []string{"qjs:std", "qjs:os", "std", "os", "fs", "./x.js", "/etc/passwd"} {
		r := run(t, sb, admin, `try { await import(`+"`"+spec+"`"+`); return "loaded"; } catch (e) { return "rejected"; }`)
		if string(r.Result) != `"rejected"` {
			t.Errorf("import(%q): %+v", spec, r)
		}
	}
	r := run(t, sb, admin, `const g = globalThis as any; return [typeof g.std, typeof g.os, typeof g.scriptArgs, typeof g.print,
		typeof g.setTimeout, typeof g.setInterval, typeof g.__host, typeof g.__log, typeof g.Worker, typeof g.__setup]`)
	if string(r.Result) != `["undefined","undefined","undefined","undefined","undefined","undefined","undefined","undefined","undefined","undefined"]` {
		t.Fatalf("unexpected globals: %s (%s)", r.Result, r.Error)
	}
}

func TestInterruptCannotBeCaught(t *testing.T) {
	sb := testSandbox(t, func(c *Config) { c.Timeout = 200 * time.Millisecond })
	r := run(t, sb, admin, `try { while (true) {} } catch (e) { return "caught"; } finally { }`)
	if r.Error != "execution timed out" {
		t.Fatalf("interrupt swallowed: %+v", r)
	}
	r = run(t, sb, admin, `const spin = async () => { for (;;) { await null; } }; await spin();`)
	if r.Error != "execution timed out" {
		t.Fatalf("microtask loop not stopped: %+v", r)
	}
}

func TestStackOverflowIsAScriptError(t *testing.T) {
	sb := testSandbox(t)
	r := run(t, sb, admin, `const f = (n: number): number => f(n + 1) + 1; try { f(0) } catch (e) { return String(e) }`)
	if !strings.Contains(string(r.Result), "stack") {
		t.Fatalf("expected a catchable stack overflow: %+v", r)
	}
	if r := run(t, sb, admin, `return 1`); string(r.Result) != "1" {
		t.Fatalf("broken after overflow: %+v", r)
	}
}

func TestFixedClockConfig(t *testing.T) {
	ts := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	sb := testSandbox(t, func(c *Config) { c.Now = FixedClock(ts) })
	r := run(t, sb, admin, `return [Date.now(), new Date().toISOString()]`)
	if string(r.Result) != fmt.Sprintf(`[%d,"2030-01-02T03:04:05.000Z"]`, ts.UnixMilli()) {
		t.Fatalf("clock not fixed: %+v", r)
	}
}

func TestConsoleFormatting(t *testing.T) {
	sb := testSandbox(t)
	r := run(t, sb, admin, `console.log("a", 1, {b: [2]}, null, undefined); console.error("e"); return 1`)
	if r.Logs != "a 1 {\"b\":[2]} null undefined\ne\n" {
		t.Fatalf("logs: %q", r.Logs)
	}
}

func TestNoNetwork(t *testing.T) {
	sb := testSandbox(t)
	r := run(t, sb, admin, `return [typeof fetch, typeof XMLHttpRequest, typeof WebSocket, typeof require, typeof process,
		typeof (globalThis as any).std, typeof (globalThis as any).os, typeof (globalThis as any).scriptArgs]`)
	if string(r.Result) != `["undefined","undefined","undefined","undefined","undefined","undefined","undefined","undefined"]` {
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
	// Out of memory is uncatchable in QuickJS-ng (like the timeout interrupt):
	// a script can't swallow it and keep allocating; the run ends with the error.
	r := run(t, sb, admin, `
		const a: string[] = [];
		try { while (true) a.push("x".repeat(1e6)); } catch (e) { return "caught"; }`)
	if !strings.Contains(r.Error, "out of memory") {
		t.Fatalf("out of memory was caught or not raised: %+v", r)
	}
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

// Results of every shape round-trip exactly (an earlier engine binding
// corrupted 2-5 character strings).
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

// Handlers see the values of the context passed to Execute/Run (e.g. the
// user your auth middleware stored), plus the principal. Services rely on
// this to resolve tenants and other user data tsbox doesn't model.
func TestHandlerContextInheritsCallerValues(t *testing.T) {
	type tenantKey struct{}
	reg := NewRegistry()
	Register(reg, Spec{Name: "whoami", Requires: "me:read"},
		func(ctx context.Context, in struct{}) (map[string]string, error) {
			p, _ := PrincipalFrom(ctx)
			tenant, _ := ctx.Value(tenantKey{}).(string)
			return map[string]string{"user": p.ID, "tenant": tenant}, nil
		})
	sb, err := New(reg, Policy{"user": {"me:read"}}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	ctx := context.WithValue(context.Background(), tenantKey{}, "acme")
	r := sb.Execute(ctx, Principal{ID: "u1", Roles: []string{"user"}}, `return await api.whoami({})`, nil)
	if string(r.Result) != `{"tenant":"acme","user":"u1"}` {
		t.Fatalf("%+v", r)
	}
}

// ---- Handlers that outlive the deadline ----

// hangSandbox registers "hang" (blocks until released, ignoring ctx),
// "polite" (returns when ctx is done) and "fast".
func hangSandbox(t *testing.T, mutate func(*Config)) (*Sandbox, Principal) {
	t.Helper()
	release := make(chan struct{})
	reg := NewRegistry()
	Register(reg, Spec{Name: "hang", Requires: "x:read"}, func(ctx context.Context, in struct{}) (int, error) {
		<-release // deliberately ignores ctx
		return 1, nil
	})
	Register(reg, Spec{Name: "polite", Requires: "x:read"}, func(ctx context.Context, in struct{}) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	})
	Register(reg, Spec{Name: "fast", Requires: "x:read"}, func(ctx context.Context, in struct{}) (int, error) { return 2, nil })
	cfg := DefaultConfig()
	cfg.Timeout = 300 * time.Millisecond
	if mutate != nil {
		mutate(&cfg)
	}
	sb, err := New(reg, Policy{"r": {"x:read"}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(release)
		waitAbandoned(t, sb, 0)
		sb.Close()
	})
	return sb, Principal{ID: "u", Roles: []string{"r"}}
}

func waitAbandoned(t *testing.T, sb *Sandbox, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for sb.Stats().Abandoned != want {
		if time.Now().After(deadline) {
			t.Fatalf("abandoned = %d, want %d", sb.Stats().Abandoned, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTimeoutReturnsWhileHandlerHangs(t *testing.T) {
	sb, p := hangSandbox(t, nil)
	start := time.Now()
	r := sb.Execute(context.Background(), p, `console.log("before"); return await api.hang({})`, nil)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("run held for %v by a hanging handler (timeout 300ms)", elapsed)
	}
	if !strings.HasPrefix(r.Error, "execution timed out") || !strings.Contains(r.Error, "handler hang") || r.Logs != "before\n" {
		t.Fatalf("got %+v", r)
	}
	st := sb.Stats()
	if st.Abandoned != 1 || st.AbandonedByFunction["hang"] != 1 || st.AbandonedTotal != 1 {
		t.Fatalf("stats: %+v", st)
	}
}

func TestStuckHandlersDontBlockOtherRuns(t *testing.T) {
	sb, p := hangSandbox(t, func(c *Config) { c.MaxConcurrent = 2; c.MaxAbandoned = 4 })
	var wg sync.WaitGroup
	for range 2 { // as many stuck runs as there are concurrency slots
		wg.Add(1)
		go func() { defer wg.Done(); sb.Execute(context.Background(), p, `return await api.hang({})`, nil) }()
	}
	wg.Wait()
	waitAbandoned(t, sb, 2)
	start := time.Now()
	r := sb.Execute(context.Background(), p, `return await api.fast({})`, nil)
	if string(r.Result) != "2" || time.Since(start) > 200*time.Millisecond {
		t.Fatalf("fast run blocked by stuck handlers: %+v after %v", r, time.Since(start))
	}
}

func TestFailFastWhenTooManyAbandoned(t *testing.T) {
	sb, p := hangSandbox(t, func(c *Config) { c.MaxAbandoned = 1 })
	sb.Execute(context.Background(), p, `return await api.hang({})`, nil)
	waitAbandoned(t, sb, 1)

	start := time.Now()
	r := sb.Execute(context.Background(), p, `return await api.fast({})`, nil)
	if !strings.HasPrefix(r.Error, "sandbox overloaded: 1 handler calls") || !strings.Contains(r.Error, "hang: 1") {
		t.Fatalf("expected fail-fast overload error, got %+v", r)
	}
	if time.Since(start) > 50*time.Millisecond {
		t.Fatalf("overloaded run wasn't rejected fast: %v", time.Since(start))
	}
	if !strings.Contains(sb.Declarations(p), "fast(") {
		t.Fatal("declarations should still work while overloaded")
	}
}

func TestRecoversWhenStuckHandlerReturns(t *testing.T) {
	release := make(chan struct{})
	reg := NewRegistry()
	Register(reg, Spec{Name: "hang", Requires: "x:read"}, func(ctx context.Context, in struct{}) (int, error) { <-release; return 1, nil })
	Register(reg, Spec{Name: "fast", Requires: "x:read"}, func(ctx context.Context, in struct{}) (int, error) { return 2, nil })
	cfg := DefaultConfig()
	cfg.Timeout = 200 * time.Millisecond
	cfg.MaxAbandoned = 1
	sb, err := New(reg, Policy{"r": {"x:read"}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	p := Principal{ID: "u", Roles: []string{"r"}}

	sb.Execute(context.Background(), p, `return await api.hang({})`, nil)
	if r := sb.Execute(context.Background(), p, `return await api.fast({})`, nil); !strings.HasPrefix(r.Error, "sandbox overloaded") {
		t.Fatalf("expected overload, got %+v", r)
	}
	close(release) // the stuck handler finally returns; its late result is discarded
	waitAbandoned(t, sb, 0)
	if r := sb.Execute(context.Background(), p, `return await api.fast({})`, nil); string(r.Result) != "2" {
		t.Fatalf("not recovered: %+v", r)
	}
	if st := sb.Stats(); st.AbandonedTotal != 1 || len(st.AbandonedByFunction) != 0 {
		t.Fatalf("stats after recovery: %+v", st)
	}
}

func TestHandlerRespectingContextIsNotAbandoned(t *testing.T) {
	sb, p := hangSandbox(t, nil)
	start := time.Now()
	r := sb.Execute(context.Background(), p, `return await api.polite({})`, nil)
	if r.Error != "execution timed out" || time.Since(start) > time.Second {
		t.Fatalf("got %+v after %v", r, time.Since(start))
	}
	if st := sb.Stats(); st.AbandonedTotal != 0 {
		t.Fatalf("a ctx-respecting handler was counted as abandoned: %+v", st)
	}
}
