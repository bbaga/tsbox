# Design and tool choices

This document explains why tsbox is built the way it is: why it runs code at all, why TypeScript, why WebAssembly, and how each technology choice serves the goal. For integration steps see [onboarding.md](onboarding.md). For access control see [permissions.md](permissions.md). For the engine's internals see [engine.md](engine.md). For a comparison with Cloudflare's offering see [comparison.md](comparison.md).

## The goal

Let a Go service run code it receives **per request**, often written by an LLM, with four guarantees:

1. **Contained.** The code can't read files or environment variables, open connections, or touch the host process's memory.
2. **Capability-limited.** The code can only do what the service explicitly offers, and only what the caller's role allows.
3. **Fast enough to be on demand.** Code and arguments arrive in one request, and the answer comes back in milliseconds.
4. **Easy to embed.** It's a Go library: `go get`, no cgo, no sidecar, no container runtime.

## Why code instead of tool calls

The idea comes from Cloudflare's [Code Mode](https://blog.cloudflare.com/code-mode/). Instead of exposing dozens of tools to an agent, you expose **one** "execute code" tool plus a typed API description, and the agent writes a short program against it:

- **Chaining stays in the sandbox.** With tool calls, every intermediate result travels back through the model just to be copied into the next call. A script does `search → fetch → compute` in one round trip and returns only the final answer.
- **Models write code well.** They've seen far more TypeScript than tool-call syntax, so they handle many and complex functions better as an API.
- **API descriptions are compact.** A `.d.ts` file describes an API in far fewer tokens than per-tool JSON schemas.

## Why TypeScript (and JavaScript under the hood)

- **LLMs are fluent in it,** and `async/await` maps naturally onto API calls.
- **TypeScript declarations are the API documentation.** tsbox generates them from your Go types (`json` and `doc` struct tags), so the documentation can't drift from the implementation.
- **No ahead-of-time build.** This is the decisive reason. JavaScript is interpreted from source, so new code can run immediately. A compiled language such as Go needs a `go build` per new program (hundreds of milliseconds to seconds), which rules out "code and arguments in one request".

TypeScript is only **type-stripped**, not type-checked, before running (see [esbuild](#esbuild-typescript--javascript)).

## Isolation options considered

| Option | Isolation | Start-up per run | Embeds in Go | Why not / why |
|---|---|---|---|---|
| Container / gVisor / Firecracker per run | Strong (kernel or VM) | 100 ms – seconds | No, needs infrastructure | Too slow and heavy per request. Still recommended *around* the whole service (see [Threat model](#threat-model)) |
| Separate process per run (nsjail, seccomp) | Strong | ~10 ms + process management | Partly, Linux only | Platform-specific, and the code still needs an interpreter |
| V8 isolates (`workerd`, `v8go`) | Strong (what Cloudflare uses) | ~ms | cgo or a C++ sidecar | Cloudflare's hardening layers aren't open source, and `workerd`'s README says it is "not a hardened sandbox" on its own. Large C++ attack surface with a JIT. See [comparison.md](comparison.md) |
| goja (JavaScript interpreter in Go) | Weak: same Go heap, no memory cap, hard to interrupt | ~µs | Yes | No memory isolation or limits. A bug in it is a bug in your process |
| Yaegi (Go interpreter) | Weak, same as goja | ~ms | Yes | Same problems. Users would also have to write Go scripts |
| Go compiled to WebAssembly | Strong | Needs `go build` per program | Yes (wazero) | The compile step makes on-demand execution impossible |
| **QuickJS-ng compiled to WebAssembly (tsbox's own build), on wazero** ✅ | **Strong (wasm memory sandbox)** | **~1–3 ms** | **Yes, pure Go** (engine file installed separately) | Chosen |

## Why WebAssembly

WebAssembly gives the property that matters most, **memory and system isolation by construction**, without leaving the Go process:

- **Linear memory.** The guest can only read and write its own memory array. It can't address the host's heap, so a memory-corruption bug in the JavaScript engine stays inside the sandbox.
- **No ambient system access.** A wasm module can only call the functions the host imports into it. The tsbox engine imports four functions of tsbox's own (host call, log, interrupt check, response copy) plus WASI, which wasi-libc links against. tsbox grants WASI nothing: no preopened directories, no environment, no arguments. When loading the engine, tsbox rejects any module that imports anything else.
- **Hard limits the guest can't negotiate.** wazero caps each instance's linear memory, and the host can stop execution at any instruction.
- **Portable and cgo-free.** The same binary runs on Linux, macOS and Windows, on amd64 and arm64.

The trade-off is speed. QuickJS is an interpreter, and running it inside WebAssembly adds overhead. Code Mode scripts are short glue code that mostly waits on API calls, so in practice execution takes about 0.1 ms and isn't the bottleneck.

## Why wazero

[wazero](https://wazero.io) is a WebAssembly runtime written in pure Go, with no cgo:

- **Plain Go dependency.** It cross-compiles and needs no shared libraries.
- **Fast.** It compiles the module to machine code once per process, and every later runtime reuses that compiled code.
- **Timeouts that work.** `WithCloseOnContextDone` aborts a running guest, even one stuck in `while (true) {}`, when its `context.Context` is cancelled. That's how tsbox's timeout and request cancellation work.

## Why QuickJS-ng, built by tsbox

[QuickJS-ng](https://github.com/quickjs-ng/quickjs) is a small, embeddable JavaScript engine supporting ES2023:

- **No JIT,** so there's much less attack surface than in V8 or JavaScriptCore.
- **Small and quick to start:** about 1 MB of wasm.
- **Embedding hooks we need:** a heap limit, a stack limit, an interrupt handler, and `JS_NewContextRaw` for choosing built-ins individually.

### The engine (`engine/`)

tsbox builds its own engine instead of using a prebuilt one. [`engine/tsbox_engine.c`](../engine/tsbox_engine.c) is a ~200-line wrapper compiled together with QuickJS-ng's single-file ("amalgamated") source by [`engine/build.sh`](../engine/build.sh):

- **Built without `quickjs-libc`**, QuickJS's system library. That removes the `std`/`os` modules, the module loader, timers, files, the network and process access from the binary entirely, rather than relying on sandbox configuration to make them harmless.
- **Exports** `tsbox_init(memory_limit, stack_limit)` and `tsbox_eval(code)`, which evaluates a script, runs all pending promise jobs, and reports the settled result or error.
- **Imports** only `tsbox.host_call` (the bridge to your Go functions), `tsbox.host_take` (copies the response into guest memory), `tsbox.log` and `tsbox.interrupt`.
- **The interrupt check** runs every few thousand bytecode instructions and asks the host whether the run's context is done. A timeout therefore stops a script with an **uncatchable** "interrupted" error, even inside `try/catch` or an endless chain of promises, and the result is reported cleanly. wazero's context cancellation stays as a backstop.
- **The memory limit:** QuickJS's heap limit is set just below the wazero cap, so a script that allocates too much ends with an "out of memory" error before linear memory runs out. Like the timeout interrupt, QuickJS-ng makes this error **uncatchable**, so a script can't swallow it and keep allocating.
- **The clock** comes from the host (WASI clock functions), so `Config.Now` can freeze it for deterministic scripts.

**Inputs are pinned and verified.** The build uses a pinned wasi-sdk release (clang and the WASI sysroot) and a pinned QuickJS-ng release, both checked by SHA-256, with deterministic compiler flags.

Details of its host interface, run lifecycle, build and release process are in [engine.md](engine.md).

**The binary isn't shipped in the Go module.** Each tsbox version pins the engine's SHA-256 (`EngineSHA256`), and `tsbox.New` refuses any other file unless you explicitly trust your own build's hash. Releases attach the CI-built engine. See the README's [Installing the engine](../README.md#installing-the-engine).

### Why not a prebuilt engine binding

An earlier version used [`github.com/fastschema/qjs`](https://github.com/fastschema/qjs), which ships a prebuilt QuickJS wasm with Go bindings. It worked, but it embeds its binary in every consumer's build and needed several workarounds:
- Its memory limit wasn't enforced, so a guest could grow to the full 4 GiB.
- Results needed stringifying inside the sandbox, because its JSON conversion corrupted short strings.
- It mounted a directory and exposed `std`/`os`.
- Its execution-time option was ignored.

Owning the ~200-line wrapper removes all of these and keeps the sandbox's interface to the host exactly as small as tsbox needs.

## esbuild: TypeScript → JavaScript

[esbuild](https://esbuild.github.io) is written in Go and used here as a library. It strips TypeScript types and checks syntax in about **0.25 ms**, in-process. tsbox wraps the user's code in `__run(async () => { … })`, so scripts can use `await` and `return`. The engine runs the promise to completion. Static `import` and `export` are rejected as syntax errors.

Running the real TypeScript compiler (`tsc`) to *type-check* would need a JavaScript runtime and take hundreds of milliseconds, so it's not done. Type errors show up at run time as JavaScript errors.

## Capabilities, not allowlists

tsbox does **not** try to filter which JavaScript features a script may use (`Math`, `Array`, `JSON` and so on). Those are pure computation inside the sandbox and can't affect anything outside it. Security instead comes from **what the sandbox is given**:

- The **only** route out of the sandbox is the global `api` object.
- `api` contains only the functions the caller's roles permit. Functions that aren't permitted don't exist in the sandbox at all, and the host checks the permission again on every call.
- Everything crosses the boundary as **JSON**. No Go pointers, handles or objects reach the guest, and inputs are decoded strictly (unknown fields rejected).
- **Credentials stay in Go.** A handler that calls a third-party API holds the key itself. The script only sees the result.

This follows Cloudflare's principle: "no API means no access." See [permissions.md](permissions.md).

## Lifecycle: a fresh runtime for every run

Each execution gets a **never-used** engine instance (its own wasm memory, QuickJS runtime and context), which is destroyed afterwards. Nothing (globals, prototype changes, leftover promises) can leak from one run, or one user, to the next. Creating an instance takes a few milliseconds, so two optimizations keep it fast without reusing instances:

- **Pre-created pool.** Background goroutines build `PoolSize` runtimes ahead of demand. A request takes one, uses it once, and it's destroyed in the background. If the pool is empty, a runtime is created inline.
- **Script cache.** Transpiled scripts are cached by SHA-256 of the source, in an LRU cache with a byte budget (`MaxCacheBytes`). This serves both "send code with every request" and "register once, run many times".

Each instance runs the fixed part of the prelude (capturing the bridges, defining `console` and helpers) **when it is created**, in the background for pooled instances. A request then only needs a tiny `__setup(names, input)` call that installs its `api` and `input` and deletes itself. Moving that work off the request path cut paced latency roughly fourfold.

Measured on an Apple M-series laptop (tsbox engine, QuickJS-ng v0.18.0):

| Stage | Cost |
|---|---|
| New engine instance (instantiate + engine init + setup script) | ~1.5 ms (hidden by the pool) |
| TypeScript transpile | ~0.25 ms (skipped on a cache hit) |
| `Execute`, back to back, in-process | ~0.7 ms |
| HTTP round trip, same code with different input (p50) | 0.57 ms |
| HTTP round trip, new code every request (p50 / p95) | 0.78 / 1.39 ms |
| HTTP round trip, requests paced 5 ms apart (p50 / p95) | 0.98 / 1.42 ms |

For comparison, the previous prebuilt-engine binding measured 1.75 ms (p50) for paced requests. On laptops, the first request after an idle period is slower while the CPU ramps up from a low-power state.

## Limits and how each is enforced

| Limit | Enforced by |
|---|---|
| Wall-clock timeout, including host calls | `context.WithTimeout`. The engine's interrupt check stops the script cleanly, and wazero closes the instance if it doesn't stop. The run executes in its own goroutine, so the caller is answered at the deadline even while a Go handler is still running |
| Handlers that ignore `ctx` | Can't be stopped (Go can't kill goroutines). After a 50 ms grace period, the run is **abandoned**: it frees its concurrency slot and is counted per function. At `MaxAbandoned`, new runs fail fast with `sandbox overloaded`. The instance is closed when the handler finally returns |
| Memory | wazero's per-instance memory cap, with QuickJS's heap limit just below it |
| Stack depth | QuickJS's stack limit (the engine is linked with a 4 MiB stack) |
| Host calls per run | Counter in the bridge function |
| Code, input, result and log sizes | Checked in Go before or after the run. Logs go to a bounded writer |
| Concurrency | Semaphore (`MaxConcurrent`). Extra runs wait or fail when the caller's context ends |
| Request body size (HTTP) | `http.MaxBytesReader` |

## Threat model

**In scope:** malicious or buggy scripts trying to read or write host data, reach the network, escalate privileges through the API, exhaust memory, loop forever, flood output, or tamper with the sandbox's own setup (for example by overriding `JSON` or reassigning `api`).

**Out of scope, so add these yourself in production:**
- **Bugs in wazero or Go.** WebAssembly isolation depends on the runtime being correct. For hostile code at scale, run the service in its own container or VM with seccomp or gVisor, no outbound network except what handlers need, and resource limits. This is the second layer Cloudflare uses.
- **CPU fairness.** The timeout is wall-clock time, not CPU time. Use `MaxConcurrent` and per-user rate limiting in front of the handler.
- **Side channels.** The real clock is visible to scripts unless `Config.Now` freezes it, and `performance.now()` always measures elapsed time. This is low risk for an interpreter in WebAssembly, but not eliminated.
- **Your handlers.** A handler that does something dangerous with its input is a hole tsbox can't close. Validate inputs and check permissions per record (see [permissions.md](permissions.md)).
- **Handlers that never return.** tsbox answers callers at the deadline and bounds how many stuck runs may pile up (`MaxAbandoned`), but the stuck goroutine and whatever it holds stay until the handler returns. Handlers must pass `ctx` to their I/O, and write handlers should be idempotent, because a timed-out run's write may still complete.

## Future work

- Pre-initialized engine snapshots (Wizer, now `wasmtime wizer`) to cut instance start-up further.
- Approval hooks for risky functions, and a `search()` tool for very large APIs (see [comparison.md](comparison.md#possible-tsbox-additions-inspired-by-code-mode)).
- An instruction budget (CPU limit) on top of the wall-clock timeout, using the interrupt hook.
- Optional type-checking against the generated declarations, to give models better errors.
- Source maps, so error line numbers match the original script.
