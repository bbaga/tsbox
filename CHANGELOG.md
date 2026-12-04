# Changelog

All notable changes to this project are documented here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/). Before v1.0.0, minor versions may contain breaking changes.

## [Unreleased]

### Changed
- **New engine, not shipped in the Go module.** Scripts now run in tsbox's own engine (QuickJS-ng v0.18.0 plus [`engine/tsbox_engine.c`](engine/tsbox_engine.c), built for WebAssembly with wasi-sdk 34) instead of `github.com/fastschema/qjs`. The module contains no binaries. Install `tsbox-engine.wasm` from the GitHub release or build it with `make engine`, then point tsbox at it (`Config.EnginePath`, `Config.Engine` or `TSBOX_ENGINE_PATH`). The file is verified against a pinned SHA-256 at start-up. See [Installing the engine](README.md#installing-the-engine).
- **Timeouts stop scripts cleanly** with an uncatchable interrupt instead of killing the instance. Out of memory is also uncatchable.
- **Smaller sandbox surface.** There are no `std`/`os` modules, module loader, timers or filesystem mount at all. Dynamic `import()` always fails. `setTimeout`/`setInterval` no longer exist.
- **Faster:** about 1 ms per HTTP round trip (p50), down from about 1.75 ms. The fixed part of the prelude now runs when the pool creates an instance.
- `MemoryLimit` must be at least 16 MiB. `MaxStackSize` is capped at 3 MiB.

### Added
- `Config.Engine`, `Config.EnginePath`, `Config.EngineSHA256`, the `TSBOX_ENGINE_PATH` / `TSBOX_ENGINE_SHA256` environment variables, and the `EngineVersion` / `EngineSHA256` constants.
- `Config.Now` and `FixedClock` for a deterministic `Date`.
- `WithPrincipal`, for unit-testing handlers with a caller in the context.
- `Config.MaxAbandoned` and `Sandbox.Stats()`: runs stuck in handlers that didn't return by the deadline are counted per function, and new runs fail fast with `sandbox overloaded` once `MaxAbandoned` are stuck. `GET /stats` serves the full `Stats`.
- `console.info`, `warn`, `error` and `debug` (all captured into `logs`).
- `engine/` sources, `make engine`, `make engine-hash`, and CI that builds the engine on Linux and macOS, compares the hashes, and checks the pinned hash. A release workflow attaches the engine to GitHub releases.
- Docs: [script reference](docs/scripting.md), [engine internals](docs/engine.md), [comparison with Cloudflare](docs/comparison.md), and a [docs index](docs/README.md).

### Removed
- Dependency on `github.com/fastschema/qjs`, the vendored `qjs.wasm`, and the memory-section patching that worked around it.

### Fixed
- **A handler that ignores its context no longer holds a run past its timeout.** Runs now return `execution timed out (handler X did not return in time; it may still complete)` at the deadline and free their concurrency slot. Previously a hanging handler kept the run and its `MaxConcurrent` slot until it returned, and enough of them stalled the whole sandbox. No new API calls start after the deadline.
- The array-of-union TypeScript rendering: `[]*T` is now `(T | null)[]`.
- A run for a principal with no permitted functions no longer fails in the prelude.

## [0.1.0]

First public version: sandboxed TypeScript execution for Go services, with role-based access, a script cache, a pre-created instance pool, a mountable HTTP handler (`httpapi`), unit and e2e test suites, and CI.
