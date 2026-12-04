# tsbox

[![CI](https://github.com/bbaga/tsbox/actions/workflows/ci.yml/badge.svg)](https://github.com/bbaga/tsbox/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/bbaga/tsbox.svg)](https://pkg.go.dev/github.com/bbaga/tsbox)

Run untrusted TypeScript inside your Go service, in a hardened per-request sandbox, against an API you define. It follows the idea behind Cloudflare's *Code Mode*: instead of exposing many tools, you give a caller (often an LLM) TypeScript declarations for your API and one endpoint that runs code. The code can call your API and nothing else.

- **Pure Go, no cgo, no binaries in the module.** Scripts run in a small JavaScript engine (QuickJS-ng compiled to WebAssembly) on [wazero](https://wazero.io), and TypeScript is transpiled in-process by [esbuild](https://esbuild.github.io). The engine file is installed separately and verified by hash (see [Installing the engine](#installing-the-engine)).
- **Capability-based.** The sandbox has no network, no filesystem, no environment variables and no Node APIs. It can only call the Go functions you register, and those keep any credentials to themselves.
- **Role-based access.** Each function requires a permission and roles grant permissions. Callers only see, and can only call, what their roles allow.
- **Fast.** An HTTP round trip takes about 1 ms (p50), because single-use engine instances are created ahead of time in a pool and transpiled scripts are cached by content hash.

## Documentation

- **[Onboarding](docs/onboarding.md):** integrate tsbox into a service step by step: install the engine, register functions, mount endpoints, connect an LLM, tune, test, and a production checklist.
- **[Permissions](docs/permissions.md):** roles and permissions, granting whole groups or single functions, per-record and field-level control, databases through pre-registered functions, and testing your access model.
- **[Script reference](docs/scripting.md):** what scripts can use, limits, every error message, and tips for LLM prompts.
- **[Design and tool choices](docs/design.md):** why code instead of tool calls, why TypeScript, why WebAssembly, wazero, QuickJS-ng and esbuild, alternatives considered, the threat model, and performance.
- **[The engine](docs/engine.md):** its host interface, how runs work, building, reproducibility, hash pinning, upgrades and releases.
- **[Comparison with Cloudflare](docs/comparison.md):** tsbox and Cloudflare's Code Mode stack side by side.

Also: [CHANGELOG](CHANGELOG.md) · [Security policy](SECURITY.md) · [Go reference](https://pkg.go.dev/github.com/bbaga/tsbox)

## Install

```sh
go get github.com/bbaga/tsbox
```

The Go module contains only source code. The JavaScript engine is a separate file you install next to your service, as described below.

## Installing the engine

tsbox runs scripts in `tsbox-engine.wasm`: QuickJS-ng plus a small C wrapper ([`engine/`](engine/)), compiled to WebAssembly. It's about 1 MB, and each tsbox release names the exact engine build it expects (`tsbox.EngineVersion`) and pins its SHA-256 (`tsbox.EngineSHA256`). **tsbox refuses to start with any other file**, so a swapped or corrupted engine is caught at startup.

### 1. Get the engine

**Download it** from the [GitHub release](https://github.com/bbaga/tsbox/releases) matching your tsbox version, and verify it:

```sh
TSBOX_VERSION=v0.2.0   # the tsbox version in your go.mod
curl -fsSLO https://github.com/bbaga/tsbox/releases/download/$TSBOX_VERSION/tsbox-engine.wasm
curl -fsSLO https://github.com/bbaga/tsbox/releases/download/$TSBOX_VERSION/tsbox-engine.wasm.sha256
sha256sum -c tsbox-engine.wasm.sha256        # macOS: shasum -a 256 -c tsbox-engine.wasm.sha256
```

**Or fetch it in your Dockerfile**, with the version as a build argument:

```dockerfile
FROM alpine:3 AS tsbox-engine
ARG TSBOX_VERSION                # required: the tsbox version in go.mod, e.g. v0.2.0
ARG TSBOX_ENGINE_SHA256=""       # optional: also verify the download at build time
RUN test -n "$TSBOX_VERSION" || { echo "set --build-arg TSBOX_VERSION" >&2; exit 1; } \
 && apk add --no-cache curl \
 && curl -fsSL -o /engine.wasm \
      "https://github.com/bbaga/tsbox/releases/download/${TSBOX_VERSION}/tsbox-engine.wasm" \
 && if [ -n "$TSBOX_ENGINE_SHA256" ]; then echo "$TSBOX_ENGINE_SHA256  /engine.wasm" | sha256sum -c -; fi

FROM your-runtime-image
# … your service …
COPY --from=tsbox-engine /engine.wasm /opt/tsbox/engine.wasm
ENV TSBOX_ENGINE_PATH=/opt/tsbox/engine.wasm
```

Take the version from your `go.mod`, so nothing in the Dockerfile changes when you upgrade tsbox:

```sh
docker build --build-arg TSBOX_VERSION="$(go list -m -f '{{.Version}}' github.com/bbaga/tsbox)" .
```

You don't need to hardcode the hash anywhere. At start-up, tsbox checks the file against the `EngineSHA256` built into the exact version you compiled with, and refuses to run a mismatched or tampered engine. Pass `TSBOX_ENGINE_SHA256` only if you want a mismatch to fail the build instead of the deploy.

**Or build it from source.** The build downloads a pinned wasi-sdk and pinned QuickJS-ng source, verifies both checksums, and compiles. It runs on Linux and macOS and needs `bash`, `curl`, `tar` and `unzip`, but no Docker:

```sh
git clone https://github.com/bbaga/tsbox && cd tsbox
git checkout v0.2.0
make engine          # → engine/build/tsbox-engine.wasm
make engine-hash     # should print tsbox.EngineSHA256 for this version
```

### 2. Point tsbox at it

Use one of these, in order of precedence:

| Option | Example |
|---|---|
| `Config.Engine` (bytes) | `cfg.Engine = engineBytes` (for example from your own `//go:embed`) |
| `Config.EnginePath` | `cfg.EnginePath = "/opt/tsbox/engine.wasm"` |
| `TSBOX_ENGINE_PATH` environment variable | `TSBOX_ENGINE_PATH=/opt/tsbox/engine.wasm ./my-service` |

```go
cfg := tsbox.DefaultConfig()
cfg.EnginePath = "/opt/tsbox/engine.wasm" // or leave empty and set TSBOX_ENGINE_PATH
sb, err := tsbox.New(reg, policy, cfg)
if err != nil {
	log.Fatal(err) // explains what's missing or which hash didn't match
}
```

### Using your own engine build

If you modify `engine/` or build with other flags, tell tsbox which hash to trust with `Config.EngineSHA256` or `TSBOX_ENGINE_SHA256`. The engine is still verified, just against your hash instead of the official one.

### Troubleshooting

| Error from `tsbox.New` | Fix |
|---|---|
| `no engine configured` | Set `Config.EnginePath`, `Config.Engine` or `TSBOX_ENGINE_PATH` |
| `reading engine from …: no such file` | The path is wrong inside the container or host |
| `engine … has sha256 X, want Y` | The file is from a different tsbox version, corrupted, or your own build. Download the matching release, or set `EngineSHA256` for your own build |
| `engine does not export tsbox_init` | That isn't a tsbox engine (for example a plain QuickJS build) |

## Quick start

```go
import (
	"github.com/bbaga/tsbox"
	"github.com/bbaga/tsbox/httpapi"
)

// 1. Register the functions sandboxed code may call. Input/output types become
//    TypeScript interfaces (json tags are respected; `doc` tags become JSDoc).
reg := tsbox.NewRegistry()
tsbox.Register(reg, tsbox.Spec{Name: "getRecipe", Requires: "recipes:read", Doc: "Get a recipe by id."},
	func(ctx context.Context, in struct{ ID string `json:"id"` }) (Recipe, error) {
		p, _ := tsbox.PrincipalFrom(ctx) // who is calling, for row-level checks / audit
		return store.Get(ctx, p, in.ID)
	})

// 2. Map roles to permissions ("resource:action", "resource:*" or "*").
policy := tsbox.Policy{
	"viewer": {"recipes:read"},
	"editor": {"recipes:read", "recipes:update"},
	"admin":  {"*"},
}

// 3. Create the sandbox once at startup; Close it on shutdown.
sb, err := tsbox.New(reg, policy, tsbox.DefaultConfig())
defer sb.Close()

// 4. Mount the HTTP endpoints wherever you like.
h, err := httpapi.New(sb, httpapi.Options{
	Authenticate: func(r *http.Request) (tsbox.Principal, error) {
		u, ok := userFromContext(r.Context()) // your auth middleware
		if !ok {
			return tsbox.Principal{}, errors.New("unauthenticated") // -> 401
		}
		return tsbox.Principal{ID: u.ID, Roles: u.Roles}, nil
	},
})
h.Mount(mux, "/v1/code") // net/http ServeMux
// or, for chi/gorilla/etc: router.Mount("/v1/code", http.StripPrefix("/v1/code", h))
```

The sandbox can also be used without HTTP: `sb.Execute(ctx, principal, code, input)`, `sb.Prepare(code)`, `sb.Run(ctx, principal, id, input)`, `sb.Declarations(principal)`.

See [`examples/recipes`](examples/recipes/main.go) for a complete service: `go run ./examples/recipes`.

## Writing scripts

A script is the body of an async function: it can `await` and must `return` a JSON-serializable value. The global `api` holds the functions the caller is allowed to use, and `input` holds the request's JSON input (read-only).

```ts
const recipe = await api.getRecipe({ id: input.id });
const prices = await Promise.all(recipe.ingredients.map(i => api.getIngredientPrice({ name: i.name })));
console.log(`priced ${prices.length} ingredients`);   // captured into "logs"
return { name: recipe.name, total: prices.reduce((s, p) => s + p.pricePerKg, 0) };
```

Imports aren't allowed, and there are no timers, network, files or environment. Types are stripped but not checked. The [script reference](docs/scripting.md) lists everything that's available, the limits, and every error message.

## HTTP endpoints

Paths are relative to the mount prefix.

| Method & path | Body | Response |
|---|---|---|
| `GET /api.d.ts` | | TypeScript declarations for the caller's role. Give these to the LLM or client |
| `POST /execute` | `{"code": "...", "input": any}` | `Result`. One request, on demand (code is cached by hash) |
| `POST /scripts` | `{"code": "..."}` | `{"scriptId": "..."}`. Register once… |
| `POST /scripts/{id}/run` | `{"input": any}` | `Result`. …run many times with new input |
| `GET /stats` | | Cache size and abandoned-run counts (`tsbox.Stats`) |

```json
{"scriptId":"fa42…","result":"Tomato soup","logs":"…","hostCalls":1,"durationMs":1.4}
```

When a script fails (exception, timeout, permission denied, bad input), the response is **200** and the failure is in the `error` field. Status codes are used for transport problems:
- `400` invalid body
- `401` from `Authenticate`, or any status code its error provides via `StatusCode() int`
- `404` unknown or evicted script ID: register it again (the ID is a content hash, so you get the same one)
- `413` body too large
- `422` code that doesn't compile when registering

## Configuration

`tsbox.DefaultConfig()`:

| Field | Default | |
|---|---|---|
| `Engine` / `EnginePath` / `EngineSHA256` | from `TSBOX_ENGINE_PATH` / `TSBOX_ENGINE_SHA256`, else the official hash | See [Installing the engine](#installing-the-engine) |
| `Timeout` | 5s | Wall clock per run, including API calls. Scripts are stopped with an uncatchable interrupt, and the caller always gets an answer at the deadline. A handler that ignores its `ctx` can't be stopped (Go has no way to kill a goroutine), so its run is *abandoned*: see `MaxAbandoned`. Caller cancellation also stops the run |
| `MaxAbandoned` | = `MaxConcurrent` | How many runs may be stuck in handlers that didn't return by the deadline. Abandoned runs free their concurrency slot. At the limit, new runs fail fast with `sandbox overloaded: …` naming the stuck functions. `Stats()` reports the counts |
| `MemoryLimit` | 64 MiB | Hard cap on each sandbox's memory (minimum 16 MiB). The JS heap limit is set just below it, so scripts end with a clean, uncatchable "out of memory" error |
| `MaxStackSize` | 1 MiB | JS stack (at most 3 MiB). Deep recursion raises a catchable error |
| `Now` | real time | Clock seen by scripts. `tsbox.FixedClock(t)` makes `Date` deterministic |
| `MaxCodeBytes` / `MaxInputBytes` | 64 KiB | |
| `MaxOutputBytes` | 256 KiB | Separate caps for logs and for the result |
| `MaxHostCalls` | 100 | API calls per run |
| `MaxConcurrent` | 16 | Concurrent runs; extra runs wait |
| `PoolSize` | 8 | Sandboxes created ahead of time. Each is used once, then destroyed |
| `MaxCacheBytes` | 32 MiB | In-memory budget for transpiled scripts; least recently used evicted first |

Worst-case memory is about `MaxCacheBytes + (PoolSize + MaxConcurrent + MaxAbandoned) × MemoryLimit`, plus whatever stuck handlers hold. Nothing is written to disk.

## Security model

From the inside out:
1. **API:** a frozen `api` object holding only the caller's permitted functions. Calls cross the boundary as JSON (unknown fields rejected), and the host checks the permission again on every call.
2. **Engine:** QuickJS-ng built without its system library, so there are no `std`/`os` modules, no module loader, no timers, no files, no network and no environment. It has a heap limit, a stack limit, and an interrupt check that stops scripts cleanly on timeout.
3. **WebAssembly:** the guest can only touch its own memory, capped by the runtime. The engine may import only tsbox's own functions and WASI, and tsbox grants WASI nothing (checked when the engine loads).
4. **Lifecycle:** a never-used engine instance for every run, destroyed afterwards. Size, call and concurrency limits apply.

For hostile code at scale, also run the service in a separate process or container with seccomp or gVisor and no outbound network. That protects against bugs in the runtime itself.

### Known limitations
- Handlers must respect their `ctx`. One that doesn't can't be stopped. Its run times out on schedule but is counted as abandoned until the handler returns, and its side effects may still complete after the caller was told the run timed out.
- The timeout is wall-clock time, not a CPU budget.
- TypeScript isn't type-checked, and error line numbers refer to the transpiled code.

## Development

Tests are split by a build tag:

| Command | Runs |
|---|---|
| `make test-unit` (`go test ./...`) | Unit tests: pure Go logic (cache, roles, declaration generation, engine loading and verification, transpile). No engine needed. Takes seconds |
| `make test-e2e` | Builds the engine if needed, then runs the end-to-end tests (`-tags e2e`): TypeScript executed in the sandbox (containment, limits, roles, caching, concurrency), the HTTP handler, and the example service built and driven over real HTTP |
| `make engine` / `make engine-hash` | Build the engine from pinned sources, and print its hash |
| `make lint` | gofmt, `go mod tidy`, `go vet` and staticcheck (both tag sets), govulncheck |
| `make bench` | Benchmarks |

CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs on every push to `main` and every pull request:
- lint, including a check that no binary files are committed
- unit tests on Linux and macOS × Go 1.24 (minimum) and stable
- engine builds on Linux and macOS, with a reproducibility comparison and a check against the pinned hash
- then e2e tests on Linux × both Go versions against the built engine, plus a benchmark smoke run

### Releasing

1. Run `make engine-hash` on Linux (the canonical build host) and set `EngineSHA256` in [`engine.go`](engine.go) to the result. Bump `EngineVersion` if `engine/` changed.
2. Commit and tag (`git tag v0.2.0 && git push --tags`).
3. [`release.yml`](.github/workflows/release.yml) rebuilds the engine, refuses to publish if the hash doesn't match the pinned one, and attaches `tsbox-engine.wasm` and its `.sha256` to the GitHub release.
