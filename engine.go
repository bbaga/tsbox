package tsbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// EngineVersion identifies the engine build this version of tsbox expects
// (see engine/build.sh). The engine module is not shipped with the Go module;
// download it from the GitHub release or build it, then point tsbox at it
// with Config.EnginePath, Config.Engine or the TSBOX_ENGINE_PATH variable.
const EngineVersion = "tsbox-engine-1 (QuickJS-ng v0.18.0, wasi-sdk 34)"

// EngineSHA256 is the SHA-256 of the official engine build for this version.
// The engine is verified against it at startup unless Config.EngineSHA256 or
// TSBOX_ENGINE_SHA256 says otherwise (e.g. for your own build).
const EngineSHA256 = "" // set when the first official engine is released

const (
	envEnginePath   = "TSBOX_ENGINE_PATH"
	envEngineSHA256 = "TSBOX_ENGINE_SHA256"
	engineHelp      = "see https://github.com/bbaga/tsbox#installing-the-engine"
)

// loadEngine resolves, reads and verifies the engine module.
func loadEngine(cfg Config) ([]byte, error) {
	bin := cfg.Engine
	src := "Config.Engine"
	if bin == nil {
		path := cfg.EnginePath
		src = "Config.EnginePath"
		if path == "" {
			path = os.Getenv(envEnginePath)
			src = envEnginePath
		}
		if path == "" {
			return nil, fmt.Errorf("tsbox: no engine configured: set Config.EnginePath, Config.Engine or %s (%s)", envEnginePath, engineHelp)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("tsbox: reading engine from %s: %w (%s)", src, err, engineHelp)
		}
		bin = b
	}

	want := cfg.EngineSHA256
	if want == "" {
		want = os.Getenv(envEngineSHA256)
	}
	if want == "" {
		want = EngineSHA256
	}
	sum := sha256.Sum256(bin)
	got := hex.EncodeToString(sum[:])
	switch {
	case want == "":
		return nil, fmt.Errorf("tsbox: no expected engine hash; set Config.EngineSHA256 or %s to %s if you trust this file", envEngineSHA256, got)
	case !strings.EqualFold(want, got):
		return nil, fmt.Errorf("tsbox: engine from %s has sha256 %s, want %s (%s expects %s; %s)", src, got, want, "this tsbox version", EngineVersion, engineHelp)
	}
	return bin, nil
}

// engine is a compiled engine module plus the wazero runtime that hosts it.
// One per Sandbox; safe for concurrent use. Each execution uses its own
// instance (see newInstance).
type engine struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	cfg      Config
	setup    string // JS evaluated in every new instance before it is used
}

// runState is the per-execution state the host functions act on. It travels
// in the context of each guest call.
type runState struct {
	ctx     context.Context // the execution's context (timeout, principal)
	call    func(ctx context.Context, name string, payload []byte) ([]byte, error)
	logs    io.Writer
	pending []byte
}

type runStateKey struct{}

func stateFrom(ctx context.Context) *runState {
	st, _ := ctx.Value(runStateKey{}).(*runState)
	return st
}

var allowedImportModules = map[string]bool{"tsbox": true, "wasi_snapshot_preview1": true}

func newEngine(ctx context.Context, bin []byte, cfg Config, setup string) (*engine, error) {
	pages := uint32(cfg.MemoryLimit / (64 << 10))
	rc := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(pages). // hard cap on the instance's linear memory
		WithCloseOnContextDone(true) // backstop: cancelling a call kills the instance
	rt := wazero.NewRuntimeWithConfig(ctx, rc)

	// WASI is only instantiated because wasi-libc links against it. Module
	// configs below grant no filesystem, environment or arguments.
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		rt.Close(ctx)
		return nil, err
	}
	if err := instantiateHostModule(ctx, rt); err != nil {
		rt.Close(ctx)
		return nil, err
	}
	compiled, err := rt.CompileModule(ctx, bin)
	if err != nil {
		rt.Close(ctx)
		return nil, fmt.Errorf("tsbox: compiling engine: %w", err)
	}
	for _, f := range compiled.ImportedFunctions() {
		mod, name, _ := f.Import()
		if !allowedImportModules[mod] {
			rt.Close(ctx)
			return nil, fmt.Errorf("tsbox: engine imports unexpected function %s.%s", mod, name)
		}
	}
	for _, name := range []string{"tsbox_init", "tsbox_eval", "tsbox_alloc", "tsbox_free", "tsbox_result_ptr", "tsbox_result_len"} {
		if _, ok := compiled.ExportedFunctions()[name]; !ok {
			rt.Close(ctx)
			return nil, fmt.Errorf("tsbox: engine does not export %s; is it a tsbox engine? (%s)", name, engineHelp)
		}
	}
	return &engine{rt: rt, compiled: compiled, cfg: cfg, setup: setup}, nil
}

func (e *engine) close(ctx context.Context) error { return e.rt.Close(ctx) }

func instantiateHostModule(ctx context.Context, rt wazero.Runtime) error {
	_, err := rt.NewHostModuleBuilder("tsbox").
		NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, namePtr, nameLen, payloadPtr, payloadLen uint32) int32 {
		st := stateFrom(ctx)
		if st == nil {
			return errorResponse(nil, "host call outside execution")
		}
		name, ok1 := m.Memory().Read(namePtr, nameLen)
		payload, ok2 := m.Memory().Read(payloadPtr, payloadLen)
		if !ok1 || !ok2 {
			return errorResponse(st, "bad host call")
		}
		out, err := st.call(st.ctx, string(name), append([]byte(nil), payload...))
		if err != nil {
			return errorResponse(st, err.Error())
		}
		st.pending = out
		return int32(len(out))
	}).Export("host_call").
		NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, dst uint32) {
		if st := stateFrom(ctx); st != nil {
			m.Memory().Write(dst, st.pending)
			st.pending = nil
		}
	}).Export("host_take").
		NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, ptr, n uint32) {
		if st := stateFrom(ctx); st != nil && st.logs != nil {
			if b, ok := m.Memory().Read(ptr, n); ok {
				st.logs.Write(b)
				st.logs.Write([]byte{'\n'})
			}
		}
	}).Export("log").
		NewFunctionBuilder().WithFunc(func(ctx context.Context) int32 {
		if st := stateFrom(ctx); st != nil && st.ctx.Err() != nil {
			return 1 // QuickJS raises an uncatchable "interrupted" error
		}
		return 0
	}).Export("interrupt").
		Instantiate(ctx)
	return err
}

func errorResponse(st *runState, msg string) int32 {
	if st != nil {
		st.pending = []byte(msg)
	}
	return -int32(len(msg)) - 1
}

// instance is one engine instance: a fresh QuickJS runtime and context in its
// own linear memory. Used for exactly one execution, then closed.
type instance struct {
	mod                                   api.Module
	alloc, free, eval, resultPtr, resultN api.Function
	closeOnce                             sync.Once
}

func (e *engine) newInstance(ctx context.Context) (*instance, error) {
	mc := wazero.NewModuleConfig().
		WithName(""). // anonymous: many instances may coexist
		WithStartFunctions("_initialize").
		WithRandSource(rand.Reader)
	if e.cfg.Now != nil {
		now := e.cfg.Now
		mc = mc.WithWalltime(func() (int64, int32) {
			t := now()
			return t.Unix(), int32(t.Nanosecond())
		}, 1000).WithNanotime(func() int64 { return now().UnixNano() }, 1000)
	} else {
		mc = mc.WithSysWalltime().WithSysNanotime()
	}
	mod, err := e.rt.InstantiateModule(ctx, e.compiled, mc)
	if err != nil {
		return nil, fmt.Errorf("instantiating engine: %w", err)
	}
	in := &instance{
		mod:       mod,
		alloc:     mod.ExportedFunction("tsbox_alloc"),
		free:      mod.ExportedFunction("tsbox_free"),
		eval:      mod.ExportedFunction("tsbox_eval"),
		resultPtr: mod.ExportedFunction("tsbox_result_ptr"),
		resultN:   mod.ExportedFunction("tsbox_result_len"),
	}
	// QuickJS heap limit below the wasm cap, leaving room for the C stack and
	// allocator overhead, so scripts get a clean "out of memory" error (which
	// QuickJS-ng makes uncatchable) before linear memory is exhausted.
	jsLimit := max(e.cfg.MemoryLimit-8<<20, e.cfg.MemoryLimit/2)
	stack := min(e.cfg.MaxStackSize, 3<<20) // the engine is linked with a 4 MiB stack
	res, err := mod.ExportedFunction("tsbox_init").Call(ctx, uint64(jsLimit), uint64(stack))
	if err != nil || int32(res[0]) != 0 {
		in.close()
		return nil, fmt.Errorf("initializing engine: %v (code %v)", err, res)
	}
	if e.setup != "" {
		_, scriptErr, err := in.evalJS(ctx, &runState{ctx: ctx}, e.setup)
		if err != nil || scriptErr != "" {
			in.close()
			return nil, fmt.Errorf("engine setup script: %v%s", err, scriptErr)
		}
	}
	return in, nil
}

func (in *instance) close() {
	in.closeOnce.Do(func() { _ = in.mod.Close(context.Background()) })
}

// errEngine marks failures of the engine itself (traps, closed instance), as
// opposed to errors raised by the script.
var errEngine = errors.New("engine failure")

// evalJS runs code in the instance. On success it returns the script's
// completion value as a string; scriptErr is set when the script threw.
func (in *instance) evalJS(ctx context.Context, st *runState, code string) (out string, scriptErr string, err error) {
	ctx = context.WithValue(ctx, runStateKey{}, st)
	n := uint64(len(code))
	res, err := in.alloc.Call(ctx, n+1)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", errEngine, err)
	}
	ptr := res[0]
	if ptr == 0 {
		return "", "", fmt.Errorf("%w: out of memory loading script", errEngine)
	}
	buf := make([]byte, n+1)
	copy(buf, code)
	if !in.mod.Memory().Write(uint32(ptr), buf) {
		return "", "", fmt.Errorf("%w: writing script", errEngine)
	}
	res, err = in.eval.Call(ctx, ptr, n)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", errEngine, err)
	}
	status := int32(res[0])
	_, _ = in.free.Call(ctx, ptr)

	p, err1 := in.resultPtr.Call(ctx)
	l, err2 := in.resultN.Call(ctx)
	if err1 != nil || err2 != nil {
		return "", "", fmt.Errorf("%w: reading result", errEngine)
	}
	b, ok := in.mod.Memory().Read(uint32(p[0]), uint32(l[0]))
	if !ok {
		return "", "", fmt.Errorf("%w: reading result", errEngine)
	}
	if status != 0 {
		return "", string(b), nil
	}
	return string(b), "", nil
}

// FixedClock returns a Config.Now clock that never moves, for deterministic scripts.
func FixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }
