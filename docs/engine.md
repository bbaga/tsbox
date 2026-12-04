# The engine: internals, building and releasing

tsbox runs scripts in `tsbox-engine.wasm`: [QuickJS-ng](https://github.com/quickjs-ng/quickjs) plus a small C wrapper, compiled to WebAssembly. This document is for maintainers and for anyone auditing or rebuilding the engine. To *install* it in a service, see the README's [Installing the engine](../README.md#installing-the-engine). For why it exists, see [design.md](design.md#why-quickjs-ng-built-by-tsbox).

## Files

| File | Purpose |
|---|---|
| [`engine/tsbox_engine.c`](../engine/tsbox_engine.c) | The wrapper: tsbox's interface between the host and QuickJS |
| [`engine/build.sh`](../engine/build.sh) | Downloads pinned, verified inputs and compiles the engine |
| [`engine.go`](../engine.go) | Go side: loading, hash verification, wazero setup, host functions, instances |
| `engine/build/tsbox-engine.wasm` | Build output (git-ignored; never committed) |
| `engine/.cache/` | Downloaded toolchain and sources (git-ignored) |

## The host interface

The engine's whole contract with the outside world is the list below. tsbox refuses to load a module that imports anything other than `tsbox.*` and `wasi_snapshot_preview1.*`, or that lacks any of the exports.

**Imports (implemented by tsbox in Go, module `tsbox`):**

| Function | Signature | Purpose |
|---|---|---|
| `host_call` | `(name_ptr, name_len, payload_ptr, payload_len) → i32` | Call a registered Go function. Returns the response length, or `-(len+1)` if the call failed (the response is then the error message) |
| `host_take` | `(dst_ptr)` | Copy the pending response into guest memory at `dst_ptr` |
| `log` | `(ptr, len)` | One line of console output |
| `interrupt` | `() → i32` | Polled by QuickJS's interrupt handler. Non-zero means stop (the run's context is done) |

WASI is present only because wasi-libc links against it. The current build imports exactly `clock_time_get` (the clock) and `fd_write`, `fd_seek`, `fd_close` and `fd_fdstat_get` (C standard I/O, which tsbox discards). tsbox instantiates WASI with **no preopened directories, no environment and no arguments**. The clock is either the real one or `Config.Now`. QuickJS seeds `Math.random` from the clock, so with a fixed clock, `Math.random()` yields the same sequence in every run. That's useful for determinism, but never use `Math.random` for secrets. QuickJS derives its internal hash seed from the same value, so with a fixed clock a script could craft colliding property keys to slow itself down. That stays bounded by the run's timeout and affects only that run.

**Exports (called by tsbox):**

| Function | Purpose |
|---|---|
| `_initialize` | WASI reactor start-up (wasi-libc constructors) |
| `tsbox_init(memory_limit, stack_limit) → i32` | Create the QuickJS runtime and context, set the heap and stack limits and the interrupt handler, and install the private `__host`/`__log` bridge functions |
| `tsbox_eval(code_ptr, len) → i32` | Evaluate a NUL-terminated script, run the job queue until empty, and settle the completion value (awaiting it if it's a promise). Returns 0 on success or 1 if the script threw. The result or error text is then readable from the two exports below |
| `tsbox_result_ptr() / tsbox_result_len()` | The last result: a string (JSON, for scripts run through `__run`) or an error message with stack |
| `tsbox_alloc(n) / tsbox_free(p)` | Guest memory for passing code in |

## Lifecycle of a run

```
 pool (background)                          request
 ─────────────────                          ───────
 InstantiateModule (fresh linear memory)
 _initialize
 tsbox_init(heap limit, stack limit)
 tsbox_eval(preludeSetup)  ← captures __host/__log, defines
                             console, __run, one-shot __setup
            ──── instance waits in pool ────▶ acquire
                                             tsbox_eval(`__setup(names, inputJSON)`)
                                               → api (only permitted functions), input
                                             tsbox_eval(transpiled script)
                                               → __run(async () => { … }) → JSON string
                                             read result, close instance (background)
```

- **Instances are never reused.** A new instance is created for every run, mostly ahead of time by the pool.
- **Timeouts:** every guest call uses the run's context. When it ends, `interrupt()` returns 1, and QuickJS throws an uncatchable `InternalError: interrupted`, which tsbox reports as `execution timed out`. wazero's `WithCloseOnContextDone` is the backstop if the guest is stuck outside the interpreter.
- **Stuck handlers:** the interrupt can't fire while a Go handler is running. tsbox runs the guest in its own goroutine and answers the caller at the deadline anyway. If the handler is still running 50 ms later, the run is abandoned and counted against `MaxAbandoned`, and its instance is closed when the handler returns.
- **Memory:** wazero caps linear memory at `Config.MemoryLimit`, and the QuickJS heap limit is `MemoryLimit − 8 MiB` (at least half of it), leaving room for the 4 MiB C stack and allocator overhead. QuickJS-ng makes `out of memory` uncatchable.
- **Engine failures** (a wasm trap, or an instance closed mid-call) are reported as errors, and the instance is thrown away like any other.

## Building

```sh
make engine        # → engine/build/tsbox-engine.wasm
make engine-hash   # sha256 of the build
```

`engine/build.sh`:
1. Picks the wasi-sdk asset for the build host (Linux or macOS, x86_64 or arm64) and downloads it plus the QuickJS-ng amalgamated source (`quickjs-amalgam.zip`) from their GitHub releases.
2. **Checks each download against the SHA-256 pinned in the script** and aborts on mismatch.
3. Compiles with `clang --target=wasm32-wasip1 -O2 -g0 -mexec-model=reactor`, a 4 MiB stack, symbols stripped, and `-ffile-prefix-map` so no local paths end up in the binary.

It doesn't define `QJS_BUILD_LIBC`, so QuickJS's `std`/`os` system library is never compiled in.

Requirements: `bash`, `curl`, `tar`, `unzip`, and about 200 MB of disk for the toolchain cache. No Docker.

### Reproducibility

The inputs are pinned and the flags are deterministic, so the same host type produces the same bytes. CI builds on Linux and macOS and compares the hashes. The Linux x86_64 build is canonical for releases. If the hosts disagree, CI only warns, because the hash that matters is the one pinned in `engine.go`, which comes from the canonical build.

## Hash pinning and verification

`engine.go` has two constants:

```go
const EngineVersion = "tsbox-engine-1 (QuickJS-ng v0.18.0, wasi-sdk 34)"
const EngineSHA256  = "<sha256 of the canonical build>"
```

At `tsbox.New`, the engine file is hashed and compared with, in order: `Config.EngineSHA256`, then `$TSBOX_ENGINE_SHA256`, then `EngineSHA256`. A mismatch is a start-up error that names both hashes. An empty expected hash is also an error: tsbox never runs an unverified engine.

## Upgrading QuickJS-ng or wasi-sdk

1. In `engine/build.sh`, update `QUICKJS_NG_VERSION` and `QUICKJS_NG_AMALGAM_SHA256` (the release asset's checksum, from `gh api repos/quickjs-ng/quickjs/releases/tags/<tag>`), and/or `WASI_SDK_VERSION` and the per-host `sdk_sha` values.
2. Check the C API used by `tsbox_engine.c` still matches the new `quickjs.h` (`JS_SetInterruptHandler`, `JS_PromiseState`, `JS_ToCStringLen2`, …).
3. Run `make test-e2e`. The e2e suite is the contract: containment, limits, interrupts, results and roles.
4. Bump `EngineVersion` and update `THIRD_PARTY_NOTICES` if licences changed.
5. Release as below.

## Releasing

1. Merge the change. CI's engine job prints each host's hash in the run summary.
2. Set `EngineSHA256` in `engine.go` to the **Linux** hash and merge. CI then also checks the pin against the build.
3. Tag `vX.Y.Z` and push the tag. [`release.yml`](../.github/workflows/release.yml) rebuilds on Linux, **refuses to publish if the build doesn't match the pinned hash**, and attaches `tsbox-engine.wasm` and `tsbox-engine.wasm.sha256` to the GitHub release.

Services upgrading tsbox must also update their engine file. A mismatch is caught at start-up with a message pointing to the install docs.

## Custom builds

You can change the wrapper (for example to drop built-ins with `JS_NewContextRaw` and selected `JS_AddIntrinsic*` calls) or the flags. Build with `make engine` and configure the service with your hash:

```go
cfg.EnginePath = "/opt/tsbox/engine.wasm"
cfg.EngineSHA256 = "<your build's sha256>"
```

Keep the import and export interface above unchanged, because tsbox checks it at load time. Run the e2e suite against your build:

```sh
TSBOX_ENGINE_PATH=$PWD/engine/build/tsbox-engine.wasm \
TSBOX_ENGINE_SHA256=$(shasum -a 256 engine/build/tsbox-engine.wasm | cut -d' ' -f1) \
go test -tags e2e ./...
```

## Licences

The engine contains QuickJS-ng (MIT) and wasi-libc (Apache-2.0 WITH LLVM-exception / MIT). See [THIRD_PARTY_NOTICES](../THIRD_PARTY_NOTICES). Distribute that notice with the engine file.
