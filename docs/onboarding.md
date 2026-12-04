# Onboarding: integrating tsbox into a service

This guide takes a Go service from zero to running sandboxed TypeScript against its own API, with per-role access. Expect 30–60 minutes for a first integration. For background see [design.md](design.md). For access control in depth see [permissions.md](permissions.md).

**Contents**
1. [What you get](#1-what-you-get)
2. [Install](#2-install)
3. [Define the API types](#3-define-the-api-types)
4. [Register functions](#4-register-functions)
5. [Define roles](#5-define-roles)
6. [Create the sandbox](#6-create-the-sandbox)
7. [Authenticate and mount the endpoints](#7-authenticate-and-mount-the-endpoints)
8. [Call it](#8-call-it)
9. [Connect an LLM](#9-connect-an-llm)
10. [Using it without HTTP](#10-using-it-without-http)
11. [Observability](#11-observability)
12. [Tuning](#12-tuning)
13. [Testing your integration](#13-testing-your-integration)
14. [Production checklist](#14-production-checklist)
15. [Troubleshooting](#15-troubleshooting)

---

## 1. What you get

Once integrated, your service exposes endpoints (under a path prefix you choose) that accept TypeScript like this:

```ts
const recipe = await api.getRecipe({ id: input.id });
return { name: recipe.name, servings: recipe.servings };
```

The script runs in an isolated sandbox. `api` contains **only** the Go functions you registered *and* the caller's roles permit. The response comes back in about 1 ms.

## 2. Install

Requires Go 1.24 or later. No cgo, no system libraries.

```sh
go get github.com/bbaga/tsbox
```

Then install the engine file next to your service. It's a separate, hash-verified download (or a `make engine` build). Follow the README's [Installing the engine](../README.md#installing-the-engine).

You need two packages:

```go
import (
	"github.com/bbaga/tsbox"         // sandbox, registry, roles
	"github.com/bbaga/tsbox/httpapi" // optional: ready-made HTTP endpoints
)
```

## 3. Define the API types

Function inputs and outputs are ordinary Go structs. tsbox turns them into TypeScript interfaces, which become the API documentation a script author (or an LLM) sees:

```go
type Recipe struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Servings    int          `json:"servings"`
	Ingredients []Ingredient `json:"ingredients"`
}

type Ingredient struct {
	Name     string  `json:"name"`
	Quantity float64 `json:"quantity"`
	Unit     string  `json:"unit" doc:"g, ml or pcs"` // doc tag → JSDoc comment
}

type SearchInput struct {
	Query string `json:"query" doc:"Case-insensitive substring of the name"`
	Limit int    `json:"limit,omitempty"` // omitempty/omitzero → optional field (limit?: number)
}
```

How Go types map to TypeScript:

| Go | TypeScript |
|---|---|
| `string`, `bool`, numeric types | `string`, `boolean`, `number` |
| `[]T`, `[N]T` | `T[]` |
| `map[string]T` | `Record<string, T>` |
| `*T` | `T \| null` |
| `time.Time` | `string /* RFC 3339 */` |
| `[]byte` | `string /* base64 */` |
| named struct | `interface Name { … }` (emitted once, recursion-safe) |
| `any` / interfaces | `unknown` |
| `json:"-"`, unexported fields | omitted |

**Tip:** use purpose-built types for the sandbox API rather than your database models. Whatever is in the output type is visible to scripts, so leave out internal fields.

## 4. Register functions

Each function has a name (the `api.<name>` the script calls), a doc string, the **permission it requires**, and a typed handler:

```go
reg := tsbox.NewRegistry()

tsbox.Register(reg, tsbox.Spec{
	Name:     "getRecipe",
	Doc:      "Get a recipe by id.",
	Requires: "recipes:read",
}, func(ctx context.Context, in struct {
	ID string `json:"id"`
}) (Recipe, error) {
	return store.GetRecipe(ctx, in.ID)
})

tsbox.Register(reg, tsbox.Spec{Name: "searchRecipes", Doc: "Find recipes by name.", Requires: "recipes:read"},
	func(ctx context.Context, in SearchInput) ([]Recipe, error) {
		return store.Search(ctx, in.Query, min(max(in.Limit, 1), 50))
	})
```

Handler rules:
- **Respect `ctx`.** It carries the run's deadline and is cancelled when the run ends. Pass it to every database and HTTP call (`pool.Query(ctx, …)`, `http.NewRequestWithContext(ctx, …)`), and give dependencies that don't take a context their own timeouts (`http.Client{Timeout: …}`, Postgres `statement_timeout`). Go can't stop a handler that ignores `ctx`. If it's still running at the deadline, the caller gets `execution timed out` anyway, and the run is counted as **abandoned** until the handler returns (see `MaxAbandoned` under [Tuning](#12-tuning)).
- **A timeout doesn't undo side effects.** A handler that was still writing at the deadline may finish its write after the caller was told the run timed out. Make write handlers **idempotent** (for example with a client-supplied request ID), so a retried script doesn't apply the change twice.
- **Who is calling:** `p, _ := tsbox.PrincipalFrom(ctx)` gives the caller's ID and roles. `ctx` also carries everything from the context you passed to `Execute`/`Run`, which over HTTP is the request's context. So the user your auth middleware stored, including their tenant, is available too. See [per-record checks](permissions.md#per-record-checks-tenants-ownership-and-other-user-data) for a complete example.
- **Input is already validated as JSON:** unknown fields and wrong types are rejected before your handler runs. Business rules (ranges, ownership) are still your job.
- **Returned errors are shown to the script** as rejected promises. Return messages that are safe to show, and don't wrap internal errors that contain secrets or SQL.
- **Keep credentials in the handler.** If a handler calls a third-party API, it holds the key itself. The script only sees the result.
- `Register` **panics** on an invalid name (must be a JavaScript identifier), a duplicate name, or a missing `Requires`. These are programming errors caught at start-up.

## 5. Define roles

A policy maps role names to the permissions they grant:

```go
policy := tsbox.Policy{
	"viewer": {"recipes:read"},                                  // read-only
	"editor": {"recipes:read", "recipes:update", "prices:read"}, // partial writes
	"admin":  {"*"},                                             // everything
}
```

`recipes:*` grants every `recipes:` permission. Roles combine, so a principal with `viewer` and `billing` gets both sets. See [permissions.md](permissions.md) for patterns.

## 6. Create the sandbox

Create **one** sandbox per process at start-up, and close it on shutdown:

```go
cfg := tsbox.DefaultConfig()
cfg.EnginePath = "/opt/tsbox/engine.wasm" // or leave empty and set TSBOX_ENGINE_PATH

sb, err := tsbox.New(reg, policy, cfg)
if err != nil {
	log.Fatal(err) // e.g. engine missing or hash mismatch, or a policy typo
}
defer sb.Close()
```

`tsbox.New`:
- validates the policy against the registry
- loads, verifies and compiles the engine (about 100–300 ms, once)
- starts the background pool of pre-created runtimes

The sandbox is safe for concurrent use.

## 7. Authenticate and mount the endpoints

`httpapi` needs an `Authenticate` function that maps a request to a `tsbox.Principal` (an ID plus role names). Reuse whatever authentication your service already has:

```go
h, err := httpapi.New(sb, httpapi.Options{
	Authenticate: func(r *http.Request) (tsbox.Principal, error) {
		user, ok := auth.UserFromContext(r.Context()) // set by your existing middleware
		if !ok {
			return tsbox.Principal{}, errors.New("unauthenticated") // → 401
		}
		return tsbox.Principal{ID: user.ID, Roles: user.Roles}, nil
	},
})
if err != nil {
	log.Fatal(err)
}
```

- An error returned from `Authenticate` produces **401**. If the error has a `StatusCode() int` method, that status is used instead (for example 403 for a suspended account).
- **Never take roles from the request body or a client-supplied header** unless your gateway has already verified them.

Mount the endpoints at any prefix:

```go
// net/http ServeMux (Go 1.22+ patterns)
mux := http.NewServeMux()
h.Mount(mux, "/v1/code")

// chi
r.Mount("/v1/code", http.StripPrefix("/v1/code", h))

// gin
router.Any("/v1/code/*path", gin.WrapH(http.StripPrefix("/v1/code", h)))

// echo
e.Any("/v1/code/*", echo.WrapHandler(http.StripPrefix("/v1/code", h)))
```

Any middleware you wrap `h` in (logging, tracing, rate limiting) applies as usual.

Routes created under the prefix:

| Route | Purpose |
|---|---|
| `GET /api.d.ts` | TypeScript declarations for the **caller's** role |
| `POST /execute` | Run code once: `{"code": "...", "input": <any JSON>}` |
| `POST /scripts` | Register code: `{"code": "..."}` → `{"scriptId": "..."}` |
| `POST /scripts/{id}/run` | Run registered code: `{"input": <any JSON>}` |
| `GET /stats` | Cache size and abandoned-run counts |

`httpapi.Options{DisableScripts: true}` exposes only `/execute` and `/api.d.ts`.

## 8. Call it

### One request (code and input together)
```sh
curl -s https://svc.example.com/v1/code/execute \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"code":"const r = await api.getRecipe({ id: input.id }); return r.name;","input":{"id":"r1"}}'
```
```json
{"scriptId":"fa42b7c8…","result":"Tomato soup","hostCalls":1,"durationMs":1.4}
```

The code is cached by its hash, so sending the same code with different input repeatedly costs almost nothing extra.

### Register once, run many times
Useful when the code is large or fixed:
```sh
curl -s …/v1/code/scripts -d '{"code":"return await api.getRecipe({ id: input.id })"}'
# {"scriptId":"9022944e…"}
curl -s …/v1/code/scripts/9022944e…/run -d '{"input":{"id":"r2"}}'
```

A **404** from `/run` means the script was evicted from the cache or the service restarted. Register it again. The ID is a hash of the code, so you get the same ID back.

### Response format
```json
{
  "scriptId":   "content hash of the code",
  "result":     <JSON returned by the script; absent on failure>,
  "logs":       "console.log output (capped)",
  "error":      "set when the script failed",
  "hostCalls":  1,
  "durationMs": 1.4
}
```

**When a script fails, the status is still 200** and the failure is in `error`. Examples: an exception, a timeout, calling a function the role doesn't permit, a handler error, or a result that isn't JSON. Status codes are only used for request problems:

| Status | Meaning |
|---|---|
| 400 | Body isn't valid JSON, has unknown fields, or is missing `code` |
| 401 / 403 | Rejected by `Authenticate` |
| 404 | Unknown or evicted script ID |
| 413 | Body larger than `MaxBodyBytes` (default 256 KiB) |
| 422 | Code doesn't compile (on `POST /scripts`) |

### Writing scripts
The [script reference](scripting.md) has the full details (globals, limits, every error message, LLM prompt tips). In short:
- The body of the script is an async function: use `await` freely and `return` the result.
- Globals: `api` (your functions), `input` (the request's JSON, read-only, `null` if none), `console.log`/`info`/`warn`/`error`, and the standard JavaScript built-ins.
- **Not available:** `import` (static or dynamic), `require`, `fetch`, `process`, timers, and any network, file or environment access. All I/O goes through `api`. Need a database? Pre-register one Go function per operation. Scripts never send SQL (see [permissions.md](permissions.md#databases-and-other-network-services)).
- The result must be JSON-serializable. `undefined` becomes `null`.

## 9. Connect an LLM

This is the Code Mode pattern: give the model **one tool** whose description is the caller's `api.d.ts`.

```go
decls := sb.Declarations(principal) // only what this user may call

tool := map[string]any{
	"name": "execute_typescript",
	"description": "Run TypeScript against the API below. The code is the body of an async " +
		"function: use await, and return a JSON-serializable result. Only `api`, `input` " +
		"and standard JavaScript built-ins are available.\n\n" + decls,
	"input_schema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"code":  map[string]any{"type": "string", "description": "TypeScript function body"},
			"input": map[string]any{"description": "Optional JSON made available as `input`"},
		},
		"required": []string{"code"},
	},
}
```

When the model calls the tool, run `sb.Execute(ctx, principal, code, input)` and send the `Result` back as the tool result, **including `error` and `logs`**, so the model can see what went wrong and fix its code.

Tips:
- Build the tool description **per user**: a viewer's model shouldn't even know write functions exist.
- Use specific `doc` strings for functions and fields. The model relies on them.
- Add the short script rules from the [script reference](scripting.md#tips-for-llm-written-scripts) to the tool description.
- If the declarations get very large, consider splitting the API into several sandboxes or adding a search function. Cloudflare's `search()`/`execute()` pattern is described in [design.md](design.md).

## 10. Using it without HTTP

You can call the Go API directly, for example from your own handlers, a queue consumer, or an agent loop:

```go
res := sb.Execute(ctx, principal, code, json.RawMessage(`{"id":"r1"}`)) // one shot

id, err := sb.Prepare(code)                                           // register…
res = sb.Run(ctx, principal, id, json.RawMessage(`{"id":"r2"}`))     // …run with new input
if errors.Is(res.Err(), tsbox.ErrUnknownScript) { /* evicted: Prepare again */ }

decls := sb.Declarations(principal)
entries, bytes := sb.CacheStats()
```

## 11. Observability

`httpapi.Options.OnResult` runs after every execution, which is the place for audit logs and metrics:

```go
OnResult: func(r *http.Request, p tsbox.Principal, res tsbox.Result) {
	slog.Info("tsbox run", "user", p.ID, "script", res.ScriptID,
		"ms", res.DurationMs, "calls", res.HostCalls, "ok", res.Error == "")
	runDuration.Observe(res.DurationMs / 1000)
},
```

Export `sb.Stats()` periodically, or scrape `GET /stats`. `abandonedRuns` above zero means a handler ignored its context and is still running after its run timed out. `abandonedByFunction` names it.

For destructive operations, also log inside the handler using `tsbox.PrincipalFrom(ctx)`. That gives an audit trail even when the call happens deep inside a script.

## 12. Tuning

Start from `tsbox.DefaultConfig()` and adjust:

| Field | Default | When to change |
|---|---|---|
| `Timeout` | 5s | Lower it for interactive use. Raise it if handlers are slow (it includes their time) |
| `MaxAbandoned` | = `MaxConcurrent` | Runs that may be stuck in handlers ignoring `ctx` before new runs fail fast with `sandbox overloaded`. Rarely needs changing: fix the handler instead |
| `MemoryLimit` | 64 MiB | Raise it if scripts handle large datasets |
| `MaxConcurrent` | 16 | Roughly the CPU cores you're willing to spend. Extra runs wait |
| `PoolSize` | 8 | Raise it for spiky traffic. Each idle instance holds about 4–5 MB |
| `MaxCacheBytes` | 32 MiB | Raise it if `/stats` shows constant eviction of scripts you reuse |
| `MaxHostCalls` | 100 | Limits how many API calls one script can make |
| `MaxCodeBytes`, `MaxInputBytes`, `MaxOutputBytes` | 64 / 64 / 256 KiB | Size caps |
| `MaxStackSize` | 1 MiB | Raise it (up to 3 MiB) only for deeply recursive scripts |
| `Now` | real time | Set `tsbox.FixedClock(t)` for deterministic `Date` (and `Math.random`), for example in tests or replays |
| `Engine` / `EnginePath` / `EngineSHA256` | `$TSBOX_ENGINE_PATH` / `$TSBOX_ENGINE_SHA256` / the official hash | Where the engine comes from and which hash to trust (see the README's [Installing the engine](../README.md#installing-the-engine)) |

Worst-case memory ≈ `MaxCacheBytes + (PoolSize + MaxConcurrent + MaxAbandoned) × MemoryLimit`, plus whatever stuck handlers hold.

## 13. Testing your integration

Test handlers as plain Go functions. Test the integration through the sandbox:

```go
func TestViewerCannotDelete(t *testing.T) {
	sb, _ := tsbox.New(buildRegistry(fakeStore()), policy, tsbox.DefaultConfig())
	defer sb.Close()

	viewer := tsbox.Principal{ID: "v", Roles: []string{"viewer"}}
	res := sb.Execute(context.Background(), viewer, `return await api.deleteRecipe({ id: "r1" })`, nil)
	if res.Error == "" {
		t.Fatal("viewer could delete")
	}
	if strings.Contains(sb.Declarations(viewer), "deleteRecipe") {
		t.Fatal("viewer can see deleteRecipe")
	}
}
```

A table test over every role × function pair is a cheap way to pin your access model down. See [permissions.md](permissions.md#testing-permissions).

## 14. Production checklist

- [ ] `Authenticate` derives roles from verified identity, never from client-supplied data.
- [ ] Every function has the narrowest sensible `Requires`. `Policy.Validate` passes (`tsbox.New` checks it).
- [ ] Handlers check ownership or tenant scope using the user from `ctx` (your middleware's value, or a lookup by `PrincipalFrom(ctx).ID`), fail closed when it's missing, and validate business rules.
- [ ] Handler errors contain no secrets or internals.
- [ ] Output types expose only fields scripts should see.
- [ ] `OnResult` logs or meters executions. Destructive handlers write audit logs.
- [ ] Every handler passes `ctx` to its I/O, and dependencies without context support have their own timeouts.
- [ ] Write handlers are idempotent: a timed-out run's write may still complete.
- [ ] `sb.Stats()` (or `GET /stats`) is exported to your metrics, with an alert on `abandonedRuns > 0`.
- [ ] Rate limiting per user sits in front of the endpoints.
- [ ] For untrusted, internet-facing use, the service runs in its own container or VM with seccomp or gVisor and restricted outbound network (see [design.md](design.md#threat-model)).
- [ ] The engine file comes from the release matching your tsbox version (or your own build, with `EngineSHA256` set).
- [ ] `sb.Close()` is called on shutdown.

## 15. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `TypeError: not a function` when calling `api.x` | `x` doesn't exist **for this caller**: either it isn't registered or the caller's roles don't grant its permission. Check `GET /api.d.ts` as that user |
| `invalid input for x: json: unknown field "…"` | The script passed a field your input struct doesn't have. Check the declarations |
| `execution timed out` | The script or its handlers exceeded `Timeout`. Check handler latency |
| `execution timed out (handler X did not return in time; it may still complete)` | Handler `X` ignored `ctx` and was still running at the deadline. Pass `ctx` to its I/O and add timeouts to its dependencies |
| `sandbox overloaded: N handler calls haven't returned … (X: N)` | `MaxAbandoned` runs are stuck in handler `X`. New runs are refused until it returns. Fix that handler (see the rows above), and check `Stats().AbandonedByFunction` |
| `InternalError: out of memory` | The script exceeded `MemoryLimit`. It can't be caught by the script |
| `host call limit (100) exceeded` | The script calls the API in a large loop. Add a batch function, or raise `MaxHostCalls` |
| `compile error: line …` | TypeScript syntax error. Line numbers match the script. (Runtime stack traces refer to the transpiled script) |
| `result is not JSON-serializable` / `BigInt are forbidden in JSON.stringify` | The script returned a function, a `BigInt` or a cyclic object |
| 404 on `/scripts/{id}/run` | Evicted or the service restarted. Register the script again (same ID) |
| `tsbox.New`: `role "x" grants "y", which no function requires` | A typo in the policy, or the function isn't registered yet |
| `tsbox.New`: `no engine configured` / `has sha256 …, want …` | See the README's [engine troubleshooting](../README.md#troubleshooting) |
| Panic at start-up in `Register` | Invalid or duplicate function name, or missing `Requires` |
