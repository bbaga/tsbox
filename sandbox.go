// Package tsbox runs untrusted TypeScript inside a hardened, per-execution
// sandbox embedded in a Go process, in the spirit of Cloudflare's Code Mode:
// the model gets one "execute" tool plus TypeScript declarations for an API,
// and the code it writes can reach that API and nothing else.
//
// Isolation layers, from the inside out:
//
//  1. Capability API with role-based access: the only bridge to the host is
//     the frozen global `api` object, containing just the functions the
//     principal's roles grant (others don't exist in the sandbox, and the host
//     re-checks on every call). Calls cross as JSON; host functions hold
//     credentials, so guest code never sees them.
//  2. QuickJS engine: a stack cap; console output is captured into a bounded
//     buffer.
//  3. WebAssembly (wazero): QuickJS is compiled to wasm, so the guest can only
//     touch its own linear memory, whose maximum size is patched into the
//     module (see withMemoryMax). There are no sockets and no env vars, and
//     the only filesystem is an empty, read-only directory.
//  4. Lifecycle: every execution gets a never-used runtime that is destroyed
//     afterwards (runtimes are pre-created in a pool, never reused), a hard
//     wall-clock timeout that tears the wasm instance down, call/input/output/
//     code size caps, and a bound on concurrent executions.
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
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	esbuild "github.com/evanw/esbuild/pkg/api"
	"github.com/fastschema/qjs"
)

type Config struct {
	Timeout        time.Duration // wall clock per execution, including host calls
	MemoryLimit    int           // max wasm linear memory per execution (whole QuickJS heap)
	MaxStackSize   int           // QuickJS stack bytes
	MaxCodeBytes   int
	MaxInputBytes  int
	MaxOutputBytes int // cap for console output and for the JSON result, each
	MaxHostCalls   int // per execution
	MaxConcurrent  int
	PoolSize       int // pre-created runtimes kept ready; 0 disables the pool
	MaxCacheBytes  int // in-memory budget for prepared (transpiled) scripts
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
	jail    string // empty read-only dir: the only "filesystem" the guest sees
	wasm    []byte // qjs.wasm with the memory maximum applied
	sem     chan struct{}
	scripts *lru
	ready   chan *warmRuntime
	done    chan struct{}
	wg      sync.WaitGroup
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
	wasm, err := withMemoryMax(qjsWasm, cfg.MemoryLimit)
	if err != nil {
		return nil, fmt.Errorf("patching qjs.wasm: %w", err)
	}
	jail, err := os.MkdirTemp("", "tsbox-jail-")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(jail, 0o500); err != nil {
		return nil, err
	}
	s := &Sandbox{
		cfg: cfg, reg: reg, policy: policy, jail: jail, wasm: wasm,
		sem:     make(chan struct{}, cfg.MaxConcurrent),
		scripts: newLRU(cfg.MaxCacheBytes),
		ready:   make(chan *warmRuntime, max(cfg.PoolSize, 0)),
		done:    make(chan struct{}),
	}
	// Create one runtime synchronously first: it compiles the QuickJS module
	// (cached for all later runtimes), and CloseOnContextDone is part of qjs's
	// process-wide wazero config, fixed by the first qjs.New in the process.
	w, err := s.newWarmRuntime()
	if err != nil {
		return nil, err
	}
	w.dispose()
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
		case w := <-s.ready:
			w.dispose()
		default:
			_ = os.Chmod(s.jail, 0o700)
			return os.RemoveAll(s.jail)
		}
	}
}

// Declarations returns the TypeScript API surface this principal may use:
// show it to the model in the execute tool's description.
func (s *Sandbox) Declarations(pr Principal) string {
	return s.reg.declarations(s.reg.allowed(s.policy.Resolve(pr))) +
		"/** JSON input of this run (null if none). Deeply frozen. */\ndeclare const input: any;\n"
}

// ---- Runtime pool: pre-created, single-use runtimes ----

type warmRuntime struct {
	rt     *qjs.Runtime
	cancel context.CancelCauseFunc // closes the wasm instance (also mid-execution)
	out    *switchWriter
}

func (s *Sandbox) newWarmRuntime() (*warmRuntime, error) {
	// The runtime's context is owned by the pool entry; an execution cancels it
	// on timeout or request cancellation, which makes wazero abort the guest.
	ctx, cancel := context.WithCancelCause(context.Background())
	out := &switchWriter{}
	rt, err := qjs.New(qjs.Option{
		Context:            ctx,
		CloseOnContextDone: true,
		CWD:                s.jail,
		QuickJSWasmBytes:   s.wasm,
		MaxStackSize:       s.cfg.MaxStackSize,
		Stdout:             out,
		Stderr:             out,
	})
	if err != nil {
		cancel(nil)
		return nil, err
	}
	return &warmRuntime{rt: rt, cancel: cancel, out: out}, nil
}

func (w *warmRuntime) dispose() {
	defer func() { _ = recover() }() // Close panics if the module was already torn down
	w.cancel(nil)
	w.rt.Close()
}

func (s *Sandbox) refill() {
	defer s.wg.Done()
	for {
		select {
		case <-s.done:
			return
		default:
		}
		w, err := s.newWarmRuntime()
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		select {
		case s.ready <- w:
		case <-s.done:
			w.dispose()
			return
		}
	}
}

// acquire returns a never-used runtime: from the pool if one is ready,
// otherwise created on the spot.
func (s *Sandbox) acquire() (*warmRuntime, error) {
	select {
	case w := <-s.ready:
		return w, nil
	default:
		return s.newWarmRuntime()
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
// to the script as the global `input`. The script body may use top-level
// `await` and `return`s a JSON-serializable result. Only functions pr's roles
// grant are callable. Permissions are applied per run, so one cached script
// can safely be shared by principals with different roles.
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

	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		res.Error = "sandbox busy: " + ctx.Err().Error()
		return res
	}

	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	ctx = context.WithValue(ctx, principalKey{}, pr)
	perms := s.policy.Resolve(pr)
	allowed := s.reg.allowed(perms)

	w, err := s.acquire()
	if err != nil {
		res.Error = "creating runtime: " + err.Error()
		return res
	}
	// Single use: always destroyed afterwards, in the background.
	defer func() { go w.dispose() }()
	// Timeout or caller cancellation kills the wasm instance immediately.
	stop := context.AfterFunc(ctx, func() { w.cancel(context.Cause(ctx)) })
	defer stop()

	var logs bytes.Buffer
	w.out.set(&limitedWriter{buf: &logs, max: s.cfg.MaxOutputBytes})
	var calls atomic.Int32
	defer func() {
		w.out.set(nil)
		res.Logs = logs.String()
		res.HostCalls = int(calls.Load())
		if r := recover(); r != nil { // qjs panics if wazero closes the module mid-call
			res.Result = nil
			res.Error = classify(ctx, fmt.Errorf("%v", r))
		}
	}()

	jsctx := w.rt.Context()

	// Single private bridge function; the prelude captures it in a closure and
	// deletes the global so user code can only go through `api`.
	jsctx.SetAsyncFunc("__host", func(this *qjs.This) {
		p := this.Promise()
		reject := func(msg string) { _ = p.Reject(this.Context().NewError(errors.New(msg))) }
		args := this.Args()
		if len(args) != 2 {
			reject("bad host call")
			return
		}
		name, input := args[0].String(), args[1].String()
		if int(calls.Add(1)) > s.cfg.MaxHostCalls {
			reject(fmt.Sprintf("host call limit (%d) exceeded", s.cfg.MaxHostCalls))
			return
		}
		fn, ok := s.reg.funcs[name]
		if !ok || !perms.Has(fn.Requires) { // re-check: never trust the guest-side api object
			reject("permission denied: " + name)
			return
		}
		out, err := fn.call(ctx, []byte(input))
		if err != nil {
			reject(err.Error())
			return
		}
		_ = p.Resolve(this.Context().NewString(string(out)))
	})
	jsctx.Global().SetPropertyStr("__input", jsctx.NewString(string(input)))

	if v, err := jsctx.Eval("prelude.js", qjs.Code(prelude(allowed))); err != nil {
		res.Error = "prelude: " + err.Error()
		return res
	} else {
		v.Free()
	}

	v, err := jsctx.Eval("script.js", qjs.Code(js), qjs.FlagAsync())
	if err != nil {
		res.Error = classify(ctx, err)
		return res
	}
	defer v.Free()

	// Serialized inside the guest by the prelude's captured JSON.stringify:
	// qjs v0.0.6's Value.JSONStringify corrupts short strings, String() doesn't.
	out := "null"
	if v.IsString() {
		out = v.String()
	}
	if !json.Valid([]byte(out)) {
		res.Error = "result is not JSON-serializable"
		return res
	}
	if len(out) > s.cfg.MaxOutputBytes {
		res.Error = fmt.Sprintf("result exceeds %d bytes", s.cfg.MaxOutputBytes)
		return res
	}
	res.Result = json.RawMessage(out)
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
// an async function so top-level await and return work. Static imports are a
// syntax error inside the wrapper, which is intended.
func transpile(code string) (string, error) {
	wrapped := "__serialize(await (async () => {" + code + "\n})());"
	r := esbuild.Transform(wrapped, esbuild.TransformOptions{
		Loader:     esbuild.LoaderTS,
		Format:     esbuild.FormatESModule, // permits the top-level await above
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

func prelude(names []string) string {
	j, _ := json.Marshal(names)
	return `(() => {
  "use strict";
  const host = globalThis.__host;
  delete globalThis.__host;
  // Captured now so user code can't tamper with them later.
  const stringify = JSON.stringify, parse = JSON.parse;
  const freeze = Object.freeze, isFrozen = Object.isFrozen, values = Object.values;
  const lock = (name, value) => Object.defineProperty(globalThis, name, {
    value, writable: false, configurable: false, enumerable: false,
  });
  lock("__serialize", (v) => stringify(v === undefined ? null : v));

  const deepFreeze = (o) => {
    if (o !== null && typeof o === "object" && !isFrozen(o)) {
      freeze(o);
      for (const v of values(o)) deepFreeze(v);
    }
    return o;
  };
  const rawInput = globalThis.__input;
  delete globalThis.__input;
  lock("input", deepFreeze(parse(rawInput)));

  const api = Object.create(null);
  for (const name of ` + string(j) + `) {
    api[name] = (input) => host(name, stringify(input === undefined ? null : input)).then((r) => parse(r));
  }
  lock("api", freeze(api));
})();`
}

// switchWriter lets a pre-created runtime's stdout be pointed at the current
// execution's log buffer.
type switchWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *switchWriter) set(w io.Writer) {
	s.mu.Lock()
	s.w = w
	s.mu.Unlock()
}

func (s *switchWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.w == nil {
		return len(p), nil
	}
	return s.w.Write(p)
}

type limitedWriter struct {
	buf       *bytes.Buffer
	max       int
	truncated bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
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
