// Package tsbox runs untrusted TypeScript inside a hardened, per-execution
// sandbox embedded in a Go process, in the spirit of Cloudflare's Code Mode:
// the caller gets one "execute" entry point plus TypeScript declarations for
// an API, and the code it writes can reach that API and nothing else.
//
// Isolation layers, from the inside out:
//
//  1. Capability API with role-based access: the only bridge to the host is
//     the frozen global `api` object, containing just the functions the
//     principal's roles grant (others don't exist in the sandbox, and the host
//     re-checks on every call). Calls cross as JSON; host functions hold
//     credentials, so guest code never sees them.
//  2. The engine (QuickJS-ng compiled to WebAssembly, see engine/): no std/os
//     modules, no filesystem, network, environment or timers; a JS heap limit,
//     a stack limit, and an interrupt check that stops scripts cleanly.
//  3. WebAssembly (wazero): the guest can only touch its own linear memory,
//     capped by the runtime; the only imports are tsbox's own and WASI with
//     nothing granted.
//  4. Lifecycle: every execution gets a never-used engine instance that is
//     destroyed afterwards (instances are pre-created in a pool, never
//     reused), a hard wall-clock timeout, call/input/output/code size caps,
//     and a bound on concurrent executions.
//
// The engine module is not part of the Go module: see EnginePath.
//
// Scripts are transpiled once and cached by content hash (Prepare), so a
// script can be run many times with only its `input` changing (Run).
package tsbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	esbuild "github.com/evanw/esbuild/pkg/api"
)

type Config struct {
	// Engine: exactly where the engine module comes from (see README,
	// "Installing the engine"). Bytes take precedence over a path; the path
	// defaults to $TSBOX_ENGINE_PATH. The module is verified against
	// EngineSHA256 (default: the official build for this tsbox version, or
	// $TSBOX_ENGINE_SHA256).
	Engine       []byte
	EnginePath   string
	EngineSHA256 string

	Timeout        time.Duration // wall clock per execution, including host calls
	MemoryLimit    int           // max linear memory per execution (engine + JS heap)
	MaxStackSize   int           // JS stack bytes (at most 3 MiB)
	MaxCodeBytes   int
	MaxInputBytes  int
	MaxOutputBytes int // cap for console output and for the JSON result, each
	MaxHostCalls   int // per execution
	MaxConcurrent  int
	// MaxAbandoned bounds runs whose deadline passed while a registered
	// handler was still running (Go can't stop a handler that ignores ctx).
	// Such runs return "execution timed out" at the deadline and free their
	// MaxConcurrent slot; while this many are still stuck, new runs fail fast
	// with "sandbox overloaded". 0 means MaxConcurrent.
	MaxAbandoned  int
	PoolSize      int              // pre-created engine instances kept ready; 0 disables the pool
	MaxCacheBytes int              // in-memory budget for prepared (transpiled) scripts
	Now           func() time.Time // clock seen by scripts (Date); nil = real time. See FixedClock
}

func DefaultConfig() Config {
	return Config{
		Timeout:        5 * time.Second,
		MemoryLimit:    64 << 20,
		MaxStackSize:   1 << 20,
		MaxCodeBytes:   64 << 10,
		MaxInputBytes:  64 << 10,
		MaxOutputBytes: 256 << 10,
		MaxHostCalls:   100,
		MaxConcurrent:  16,
		PoolSize:       8,
		MaxCacheBytes:  32 << 20,
	}
}

type Sandbox struct {
	cfg     Config
	reg     *Registry
	policy  Policy
	eng     *engine
	sem     chan struct{}
	scripts *lru
	ready   chan *instance
	done    chan struct{}
	wg      sync.WaitGroup

	abandonedMu    sync.Mutex
	abandoned      map[string]int // stuck runs by the handler they're stuck in
	abandonedNow   int
	abandonedTotal int
}

// abandonGrace is how long Run waits after the deadline before abandoning a
// run. Scripts in pure JS stop within milliseconds via the engine's
// interrupt; only runs stuck inside a Go handler outlast it.
const abandonGrace = 50 * time.Millisecond

// Stats is a snapshot of a sandbox's state, for metrics and health checks.
type Stats struct {
	CachedScripts int `json:"cachedScripts"`
	CacheBytes    int `json:"cacheBytes"`
	// Abandoned is the number of runs that timed out while a handler kept
	// running and whose handler hasn't returned yet. Non-zero means a
	// handler ignores its context; AbandonedByFunction says which.
	Abandoned           int            `json:"abandonedRuns"`
	AbandonedByFunction map[string]int `json:"abandonedByFunction,omitempty"`
	AbandonedTotal      int            `json:"abandonedRunsTotal"`
}

// Result of one execution. Script failures (exceptions, timeouts, permission
// errors, invalid input) are reported in Error; Result is set on success.
type Result struct {
	ScriptID   string          `json:"scriptId,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Logs       string          `json:"logs,omitempty"`
	Error      string          `json:"error,omitempty"`
	HostCalls  int             `json:"hostCalls"`
	DurationMs float64         `json:"durationMs"`

	err error // typed cause when one exists (e.g. ErrUnknownScript)
}

// ErrUnknownScript is returned by Run for an ID that was never prepared or
// has been evicted from the cache; the client should prepare it again.
var ErrUnknownScript = errors.New("unknown script id (not prepared or evicted)")

// Err returns the execution's error, or nil on success. Use errors.Is with
// ErrUnknownScript to detect cache misses.
func (r Result) Err() error {
	if r.err != nil {
		return r.err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}

func New(reg *Registry, policy Policy, cfg Config) (*Sandbox, error) {
	if err := policy.Validate(reg); err != nil {
		return nil, err
	}
	if cfg.MemoryLimit < 16<<20 {
		return nil, fmt.Errorf("tsbox: MemoryLimit must be at least 16 MiB")
	}
	bin, err := loadEngine(cfg)
	if err != nil {
		return nil, err
	}
	eng, err := newEngine(context.Background(), bin, cfg, preludeSetup)
	if err != nil {
		return nil, err
	}
	s := &Sandbox{
		cfg: cfg, reg: reg, policy: policy, eng: eng,
		sem:       make(chan struct{}, cfg.MaxConcurrent),
		scripts:   newLRU(cfg.MaxCacheBytes),
		abandoned: map[string]int{},
		ready:     make(chan *instance, max(cfg.PoolSize, 0)),
		done:      make(chan struct{}),
	}
	// Fail fast if the engine can't start.
	in, err := eng.newInstance(context.Background())
	if err != nil {
		eng.close(context.Background())
		return nil, fmt.Errorf("tsbox: starting engine: %w", err)
	}
	in.close()
	if cfg.PoolSize > 0 {
		for range 2 { // background refillers
			s.wg.Add(1)
			go s.refill()
		}
	}
	return s, nil
}

func (s *Sandbox) Close() error {
	close(s.done)
	s.wg.Wait()
	for {
		select {
		case in := <-s.ready:
			in.close()
		default:
			return s.eng.close(context.Background())
		}
	}
}

// Declarations returns the TypeScript API surface this principal may use:
// show it to the model in the execute tool's description.
func (s *Sandbox) Declarations(pr Principal) string {
	return s.reg.declarations(s.reg.allowed(s.policy.Resolve(pr))) +
		"/** JSON input of this run (null if none). Deeply frozen. */\ndeclare const input: any;\n"
}

// ---- Instance pool: pre-created, single-use engine instances ----

func (s *Sandbox) refill() {
	defer s.wg.Done()
	for {
		select {
		case <-s.done:
			return
		default:
		}
		in, err := s.eng.newInstance(context.Background())
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		select {
		case s.ready <- in:
		case <-s.done:
			in.close()
			return
		}
	}
}

// acquire returns a never-used instance: from the pool if one is ready,
// otherwise created on the spot.
func (s *Sandbox) acquire(ctx context.Context) (*instance, error) {
	select {
	case in := <-s.ready:
		return in, nil
	default:
		return s.eng.newInstance(ctx)
	}
}

// ---- Script cache ----

// Prepare validates and transpiles code once and caches it. The returned ID
// is the content hash, so preparing the same code twice is free.
func (s *Sandbox) Prepare(code string) (string, error) {
	if len(code) > s.cfg.MaxCodeBytes {
		return "", fmt.Errorf("code exceeds %d bytes", s.cfg.MaxCodeBytes)
	}
	sum := sha256.Sum256([]byte(code))
	id := hex.EncodeToString(sum[:16])
	if _, ok := s.scripts.get(id); ok {
		return id, nil
	}
	js, err := transpile(code)
	if err != nil {
		return "", err
	}
	if !s.scripts.add(id, js) {
		return "", errors.New("script too large for the cache")
	}
	return id, nil
}

// CacheStats reports the prepared-script cache's entry count and byte size.
func (s *Sandbox) CacheStats() (entries, bytes int) { return s.scripts.stats() }

// Stats returns cache and abandoned-run statistics.
func (s *Sandbox) Stats() Stats {
	st := Stats{}
	st.CachedScripts, st.CacheBytes = s.scripts.stats()
	s.abandonedMu.Lock()
	defer s.abandonedMu.Unlock()
	st.Abandoned, st.AbandonedTotal = s.abandonedNow, s.abandonedTotal
	if len(s.abandoned) > 0 {
		st.AbandonedByFunction = make(map[string]int, len(s.abandoned))
		for k, v := range s.abandoned {
			st.AbandonedByFunction[k] = v
		}
	}
	return st
}

func (s *Sandbox) maxAbandoned() int {
	if s.cfg.MaxAbandoned > 0 {
		return s.cfg.MaxAbandoned
	}
	return max(s.cfg.MaxConcurrent, 1)
}

// overloaded returns a non-empty message while too many runs are stuck.
func (s *Sandbox) overloaded() string {
	s.abandonedMu.Lock()
	defer s.abandonedMu.Unlock()
	if s.abandonedNow < s.maxAbandoned() {
		return ""
	}
	var parts []string
	for fn, n := range s.abandoned {
		parts = append(parts, fmt.Sprintf("%s: %d", fn, n))
	}
	sort.Strings(parts)
	return fmt.Sprintf("sandbox overloaded: %d handler calls haven't returned after their run timed out (%s)",
		s.abandonedNow, strings.Join(parts, ", "))
}

func (s *Sandbox) markAbandoned(fn string, delta int) {
	s.abandonedMu.Lock()
	defer s.abandonedMu.Unlock()
	s.abandonedNow += delta
	s.abandoned[fn] += delta
	if s.abandoned[fn] <= 0 {
		delete(s.abandoned, fn)
	}
	if delta > 0 {
		s.abandonedTotal += delta
	}
}

// Execute prepares (or reuses) code and runs it once with input.
func (s *Sandbox) Execute(ctx context.Context, pr Principal, code string, input json.RawMessage) Result {
	start := time.Now()
	id, err := s.Prepare(code)
	if err != nil {
		return Result{Error: err.Error(), DurationMs: ms(time.Since(start))}
	}
	res := s.Run(ctx, pr, id, input)
	res.DurationMs = ms(time.Since(start))
	return res
}

// Run executes a prepared script as pr with the given JSON input, available
// to the script as the global `input`. The script body may use `await` and
// `return`s a JSON-serializable result. Only functions pr's roles grant are
// callable. Permissions are applied per run, so one cached script can safely
// be shared by principals with different roles.
func (s *Sandbox) Run(ctx context.Context, pr Principal, scriptID string, input json.RawMessage) (res Result) {
	start := time.Now()
	res.ScriptID = scriptID
	defer func() { res.DurationMs = ms(time.Since(start)) }()

	js, ok := s.scripts.get(scriptID)
	if !ok {
		res.err = ErrUnknownScript
		res.Error = ErrUnknownScript.Error()
		return res
	}
	if len(input) == 0 {
		input = json.RawMessage("null")
	}
	if len(input) > s.cfg.MaxInputBytes {
		res.Error = fmt.Sprintf("input exceeds %d bytes", s.cfg.MaxInputBytes)
		return res
	}
	if !json.Valid(input) {
		res.Error = "input is not valid JSON"
		return res
	}

	if msg := s.overloaded(); msg != "" {
		res.Error = msg
		return res
	}
	select {
	case s.sem <- struct{}{}:
		// Freed when Run returns, which is at the deadline at the latest,
		// even if a handler is still running (see MaxAbandoned).
		defer func() { <-s.sem }()
	case <-ctx.Done():
		res.Error = "sandbox busy: " + ctx.Err().Error()
		return res
	}

	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	ctx = WithPrincipal(ctx, pr)
	perms := s.policy.Resolve(pr)

	in, err := s.acquire(ctx)
	if err != nil {
		res.Error = classify(ctx, err)
		return res
	}

	logs := &lockedBuffer{}
	var calls atomic.Int32
	var inHandler atomic.Pointer[string] // name of the handler currently running, if any
	st := &runState{
		ctx:  ctx,
		logs: &limitedWriter{buf: logs, max: s.cfg.MaxOutputBytes},
		call: func(ctx context.Context, name string, payload []byte) ([]byte, error) {
			if ctx.Err() != nil {
				return nil, errors.New("execution timed out") // no new handler calls after the deadline
			}
			if int(calls.Add(1)) > s.cfg.MaxHostCalls {
				return nil, fmt.Errorf("host call limit (%d) exceeded", s.cfg.MaxHostCalls)
			}
			fn, ok := s.reg.funcs[name]
			if !ok || !perms.Has(fn.Requires) { // re-check: never trust the guest-side api object
				return nil, errors.New("permission denied: " + name)
			}
			inHandler.Store(&name)
			defer inHandler.Store(nil)
			return fn.call(ctx, payload)
		},
	}

	// The script runs in its own goroutine so Run can return at the deadline
	// even if a handler ignores ctx and keeps running.
	type outcome struct {
		out, scriptErr string
		err            error
	}
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		defer func() {
			if r := recover(); r != nil {
				o = outcome{err: fmt.Errorf("%w: %v", errEngine, r)}
			}
			done <- o
		}()
		if _, scriptErr, err := in.evalJS(ctx, st, preludeRun(s.reg.allowed(perms), input)); err != nil || scriptErr != "" {
			o = outcome{err: fmt.Errorf("prelude: %v%s", err, scriptErr)}
			return
		}
		o.out, o.scriptErr, o.err = in.evalJS(ctx, st, js)
	}()

	var o outcome
	select {
	case o = <-done:
	case <-ctx.Done():
		grace := time.NewTimer(abandonGrace)
		select {
		case o = <-done:
			grace.Stop()
		case <-grace.C:
			// Stuck in a handler that ignores ctx: answer now, clean up when
			// (if ever) the handler returns.
			fn := "unknown"
			if p := inHandler.Load(); p != nil {
				fn = *p
			}
			s.markAbandoned(fn, 1)
			go func() {
				<-done
				in.close()
				s.markAbandoned(fn, -1)
			}()
			res.Logs = logs.String()
			res.HostCalls = int(calls.Load())
			res.Error = fmt.Sprintf("execution timed out (handler %s did not return in time; it may still complete)", fn)
			return res
		}
	}
	go in.close() // single use; destroyed in the background
	res.Logs = logs.String()
	res.HostCalls = int(calls.Load())

	switch {
	case o.err != nil:
		res.Error = classify(ctx, o.err)
		return res
	case o.scriptErr != "":
		res.Error = classify(ctx, errors.New(o.scriptErr))
		return res
	}
	if !json.Valid([]byte(o.out)) {
		res.Error = "result is not JSON-serializable"
		return res
	}
	if len(o.out) > s.cfg.MaxOutputBytes {
		res.Error = fmt.Sprintf("result exceeds %d bytes", s.cfg.MaxOutputBytes)
		return res
	}
	res.Result = json.RawMessage(o.out)
	return res
}

func classify(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "execution timed out"
	}
	if ctx.Err() != nil {
		return "execution cancelled"
	}
	return err.Error()
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// transpile strips TypeScript types (no type-checking) and wraps the body in
// an async function handed to the prelude's __run, so `await` and `return`
// work. Static imports are a syntax error inside the wrapper, which is
// intended.
func transpile(code string) (string, error) {
	wrapped := "__run(async () => {" + code + "\n});"
	r := esbuild.Transform(wrapped, esbuild.TransformOptions{
		Loader:     esbuild.LoaderTS,
		Target:     esbuild.ES2022,
		Sourcefile: "script.ts",
	})
	if len(r.Errors) > 0 {
		var msgs []string
		for _, e := range r.Errors {
			if e.Location != nil {
				msgs = append(msgs, fmt.Sprintf("line %d:%d: %s", e.Location.Line, e.Location.Column, e.Text))
			} else {
				msgs = append(msgs, e.Text)
			}
		}
		return "", errors.New("compile error: " + strings.Join(msgs, "; "))
	}
	return string(r.Code), nil
}

// preludeSetup runs once in every new engine instance, when it is created
// (in the background, for pooled instances). It captures the engine's private
// __host/__log bridges in closures and removes them, defines the frozen
// globals every run needs (console, __run), and leaves a one-shot __setup
// that installs the per-run globals.
const preludeSetup = `(() => {
  "use strict";
  const host = globalThis.__host, log = globalThis.__log;
  delete globalThis.__host;
  delete globalThis.__log;
  // Captured now so user code can't tamper with them later.
  const stringify = JSON.stringify, parse = JSON.parse, toString = String;
  const freeze = Object.freeze, isFrozen = Object.isFrozen, values = Object.values;
  const defineProperty = Object.defineProperty, create = Object.create;
  const lock = (name, value) => defineProperty(globalThis, name, {
    value, writable: false, configurable: false, enumerable: false,
  });

  const fmt = (v) => {
    if (typeof v === "string") return v;
    try { const s = stringify(v); return s === undefined ? toString(v) : s; } catch { return toString(v); }
  };
  const out = (...args) => log(args.map(fmt).join(" "));
  lock("console", freeze({ log: out, info: out, warn: out, error: out, debug: out }));

  lock("__run", (fn) => fn().then((v) => stringify(v === undefined ? null : v)));

  const deepFreeze = (o) => {
    if (o !== null && typeof o === "object" && !isFrozen(o)) {
      freeze(o);
      for (const v of values(o)) deepFreeze(v);
    }
    return o;
  };

  // One-shot: called by preludeRun right before the user's script, then gone.
  defineProperty(globalThis, "__setup", {
    configurable: true, enumerable: false,
    value: (names, rawInput) => {
      delete globalThis.__setup;
      lock("input", deepFreeze(parse(rawInput)));
      const api = create(null);
      for (const name of names) {
        api[name] = async (arg) => parse(host(name, stringify(arg === undefined ? null : arg)));
      }
      lock("api", freeze(api));
    },
  });
})();`

// preludeRun installs this run's globals: the permitted api functions and
// the input (embedded as a JSON string literal, then parsed; never as code).
func preludeRun(names []string, input json.RawMessage) string {
	if names == nil {
		names = []string{} // marshal as [], not null
	}
	j, _ := json.Marshal(names)
	in, _ := json.Marshal(string(input))
	return "__setup(" + string(j) + ", " + string(in) + ");"
}

// lockedBuffer is a bytes.Buffer safe for one writer goroutine (the running
// script) and a concurrent reader (Run returning at the deadline).
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) WriteString(s string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.WriteString(s)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type limitedWriter struct {
	mu  sync.Mutex
	buf interface {
		Len() int
		Write([]byte) (int, error)
		WriteString(string) (int, error)
	}
	max       int
	truncated bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if room := w.max - w.buf.Len(); room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
		} else {
			w.buf.Write(p)
		}
	}
	if w.buf.Len() >= w.max && !w.truncated {
		w.truncated = true
		w.buf.WriteString("\n[output truncated]")
	}
	return len(p), nil
}
