# tsbox

Run untrusted TypeScript inside your Go service, in a hardened per-request sandbox, against an API you define. It follows the idea behind Cloudflare's *Code Mode*: instead of exposing many tools, you give a caller (often an LLM) TypeScript declarations for your API and one endpoint that runs code. The code can call your API and nothing else.

- **Pure Go, no cgo.** QuickJS is compiled to WebAssembly and run with [wazero](https://wazero.io), and TypeScript is transpiled in-process by [esbuild](https://esbuild.github.io).
- **Capability-based.** The sandbox has no network, no filesystem, no environment variables and no Node APIs. It can only call the Go functions you register, and those keep any credentials to themselves.
- **Role-based access.** Each function requires a permission and roles grant permissions. Callers only see, and can only call, what their roles allow.
- **Fast.** Runs take about 1–2 ms, because single-use sandboxes are created ahead of time in a pool and transpiled scripts are cached by content hash.

## Install

```sh
go get github.com/bbaga/tsbox
```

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

Imports aren't allowed. Types are stripped but not checked.

## HTTP endpoints

Paths are relative to the mount prefix.

| Method & path | Body | Response |
|---|---|---|
| `GET /api.d.ts` | | TypeScript declarations for the caller's role. Give these to the LLM or client |
| `POST /execute` | `{"code": "...", "input": any}` | `Result`. One request, on demand (code is cached by hash) |
| `POST /scripts` | `{"code": "..."}` | `{"scriptId": "..."}`. Register once… |
| `POST /scripts/{id}/run` | `{"input": any}` | `Result`. …run many times with new input |
| `GET /stats` | | `{"cachedScripts", "cacheBytes"}` |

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
| `Timeout` | 5s | Wall clock per run, including host calls. Caller cancellation also stops the run |
| `MemoryLimit` | 64 MiB | Hard cap on the sandbox's WebAssembly memory |
| `MaxStackSize` | 1 MiB | QuickJS stack |
| `MaxCodeBytes` / `MaxInputBytes` | 64 KiB | |
| `MaxOutputBytes` | 256 KiB | Separate caps for logs and for the result |
| `MaxHostCalls` | 100 | API calls per run |
| `MaxConcurrent` | 16 | Concurrent runs; extra runs wait |
| `PoolSize` | 8 | Sandboxes created ahead of time. Each is used once, then destroyed |
| `MaxCacheBytes` | 32 MiB | In-memory budget for transpiled scripts; least recently used evicted first |

Worst-case memory is about `MaxCacheBytes + (PoolSize + MaxConcurrent) × MemoryLimit`. Nothing is written to disk.

## Security model

From the inside out:
1. **API:** a frozen `api` object holding only the caller's permitted functions. Calls cross the boundary as JSON (unknown fields rejected), and the host checks the permission again on every call.
2. **QuickJS:** stack cap, and output captured into bounded buffers.
3. **WebAssembly:** the guest can only touch its own memory, whose maximum size is patched into the module. No sockets, no environment variables, and the only filesystem is an empty, read-only directory.
4. **Lifecycle:** a never-used sandbox for every run, destroyed afterwards. Timeouts kill the WebAssembly instance immediately. Size, call and concurrency limits apply.

For hostile code at scale, also run the service in a separate process or container with seccomp or gVisor and no outbound network. That protects against bugs in the runtime itself.

### Known limitations
- `qjs.wasm` is vendored from `github.com/fastschema/qjs` v0.0.6. That build still includes QuickJS's `qjs:std`/`qjs:os` modules, which are harmless here (empty read-only directory, no exec or network, covered by tests). A custom build without them is recommended.
- Workarounds for upstream bugs: the QuickJS `MemoryLimit` option doesn't work, so the cap is enforced in WebAssembly, and `Value.JSONStringify` corrupts short strings, so results are serialized inside the sandbox.
- The timeout is wall-clock time, not CPU time. TypeScript isn't type-checked. Error line numbers refer to the transpiled code.

## Development

```sh
go test -race ./...
go test -run '^$' -bench . .
```
