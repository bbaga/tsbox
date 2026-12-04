# Permissions: controlling what scripts can do

This document explains how to decide, per caller, which parts of your API sandboxed code can use: whole groups of functions, single functions, and individual records or fields. For integration basics see [onboarding.md](onboarding.md).

## The model in one picture

```
 Principal ──has──▶ Roles ──grant──▶ Permissions ◀──requires── Functions
 (who calls)        "editor"        "recipes:read"              api.getRecipe
                                    "recipes:update"            api.updateServings
```

- **A function** declares the one permission it requires: `Spec{Name: "getRecipe", Requires: "recipes:read"}`.
- **A policy** maps each role to the permissions it grants: `Policy{"editor": {"recipes:read", "recipes:update"}}`.
- **A principal** is the caller (an ID plus role names). It comes from your authentication, per request.
- **A script running as that principal can use a function only if one of the principal's roles grants the function's permission.**

## What a script can reach at all

There's no module system to allow or deny. A script's whole world is:

| Available | Notes |
|---|---|
| `api.<fn>` | **Only** the registered functions the caller is permitted. Everything else is absent |
| `input` | The request's JSON, deeply frozen |
| `console.log` | Captured into the response's `logs` (capped) |
| JavaScript built-ins | `Math`, `JSON`, `Array`, `Date`, `Promise`, `Map`, `atob`/`btoa`, `performance.now()`, `eval` and so on. Pure computation inside the sandbox (full list in the [script reference](scripting.md#whats-in-scope)) |

`import`/`export` statements are rejected at compile time, and dynamic `import()` always fails because the engine has no module loader. There are no timers, and no `require`, `fetch`, `process`, network, filesystem or environment access: the engine is built without QuickJS's system library, so that code isn't in the binary at all (see [design.md](design.md#the-engine-engine)).

So "allowing a module" in tsbox means **granting the permissions for a group of functions**, and "allowing a function" means granting that function's permission.

## Naming permissions

Permissions are free-form strings, but the `resource:action` convention gives you wildcards and readable policies:

```
recipes:read      recipes:create    recipes:update    recipes:delete
prices:read
billing:read      billing:refund
```

- **One resource ≈ one "module"** of related functions. `recipes:*` grants the whole module.
- **Actions should follow risk,** not HTTP verbs. Keep `delete`, `refund`, `export` and similar as their own actions so they can be granted separately.
- **Several functions can share a permission.** `getRecipe` and `searchRecipes` can both require `recipes:read`.

## Granting access

```go
policy := tsbox.Policy{
	// Read-only: can look things up, nothing else.
	"viewer": {"recipes:read"},

	// Partial writes: can adjust existing recipes and read prices, but not create or delete.
	"editor": {"recipes:read", "recipes:update", "prices:read"},

	// A whole module: every recipes:* function, but nothing from billing.
	"recipe-admin": {"recipes:*"},

	// Everything, including functions added later.
	"admin": {"*"},
}
```

Rules:
- **Grants combine.** A principal with roles `viewer` and `billing-reader` gets the union of both.
- **Unknown roles grant nothing.** A principal with no matching role has an empty `api` object.
- **Deny by default.** There are no deny rules. If no role grants a permission, the function doesn't exist for that caller.
- **Typos fail at start-up.** `tsbox.New` runs `Policy.Validate` and rejects grants that match no registered function (for example `recipe:read` instead of `recipes:read`). Wildcards count as valid when the resource exists.

| Grant | Matches |
|---|---|
| `recipes:read` | exactly `recipes:read` |
| `recipes:*` | `recipes:read`, `recipes:update`, `recipes:delete`, … |
| `*` | everything |

## Where it is enforced

Permissions are checked in four places, so a script can't get around them:

1. **Declarations.** `GET /api.d.ts` (or `sb.Declarations(p)`) lists only the caller's functions. An LLM working for a viewer never learns that `deleteRecipe` exists.
2. **The sandbox.** The frozen `api` object only contains permitted functions. Calling anything else fails with `TypeError: not a function`.
3. **The host bridge.** Every call is checked again in Go against the principal's permissions before your handler runs. Tampering with `api` inside the sandbox doesn't help.
4. **Your handler.** `tsbox.PrincipalFrom(ctx)` gives you the caller for per-record decisions (below).

Permissions are evaluated **per run**. A cached script (the same code hash) can be run by users with different roles, and each run gets that user's `api`.

## Finer-grained control

Function-level permissions answer "may this caller use `updateServings` at all?". The patterns below cover "on which records, with which arguments, and seeing which fields?".

### Split functions by capability

Don't register one powerful function and then try to restrict how it's called. Register narrow functions with their own permissions:

```go
// Instead of one updateRecipe(anyField) requiring recipes:update:
tsbox.Register(reg, tsbox.Spec{Name: "updateServings", Requires: "recipes:update"}, …)    // low risk
tsbox.Register(reg, tsbox.Spec{Name: "renameRecipe", Requires: "recipes:update"}, …)
tsbox.Register(reg, tsbox.Spec{Name: "publishRecipe", Requires: "recipes:publish"}, …)    // separate grant
```

### Per-record checks: tenants, ownership and other user data

Permissions decide **which functions** a caller can use. Whether a caller may see **a particular record** (their own tenant's orders, their own documents) is up to your handlers.

**tsbox only knows a caller's ID and roles** (`tsbox.Principal{ID, Roles}`). It has no idea what a tenant, organization or account is. That information lives in your service, and handlers get it from the **context**:

- A handler's `ctx` is derived from the context passed to `Execute`/`Run`. Over HTTP, that's the request's context (`r.Context()`).
- So anything your own authentication middleware stored in the request context, such as the logged-in user with their tenant, is available inside every handler that a script calls.
- tsbox adds the principal on top (`tsbox.PrincipalFrom(ctx)`) and a deadline, and keeps everything else.

A complete example. Everything except the `tsbox.*` calls is **your service's own code**:

```go
// --- Your auth package: the user as your service knows it ---
type User struct {
	ID       string
	TenantID string   // which customer organization the user belongs to
	Roles    []string // e.g. "viewer", "support"
}

type userKey struct{}

func withUser(ctx context.Context, u User) context.Context { return context.WithValue(ctx, userKey{}, u) }

func userFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey{}).(User)
	return u, ok
}

// Your existing middleware: verifies the token and stores the user in the request context.
func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, err := users.FromToken(r.Context(), r.Header.Get("Authorization"))
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(withUser(r.Context(), u)))
	})
}

// --- Wiring tsbox to it ---
h, _ := httpapi.New(sb, httpapi.Options{
	// Map your user to what tsbox needs: an ID and roles.
	Authenticate: func(r *http.Request) (tsbox.Principal, error) {
		u, ok := userFrom(r.Context())
		if !ok {
			return tsbox.Principal{}, errors.New("unauthenticated")
		}
		return tsbox.Principal{ID: u.ID, Roles: u.Roles}, nil
	},
})
mux := http.NewServeMux()
h.Mount(mux, "/v1/code")
http.ListenAndServe(":8080", authMiddleware(mux)) // middleware runs before tsbox

// --- A handler scoped to the caller's tenant ---
func getOrder(ctx context.Context, in struct {
	ID string `json:"id"`
}) (Order, error) {
	u, ok := userFrom(ctx) // the same user your middleware stored
	if !ok {
		return Order{}, errors.New("no user in context")
	}
	order, err := db.GetOrder(ctx, in.ID)
	if err != nil {
		return Order{}, errors.New("order not found")
	}
	if order.TenantID != u.TenantID && !slices.Contains(u.Roles, "support") {
		return Order{}, errors.New("order not found") // don't reveal that it exists
	}
	return order, nil
}

tsbox.Register(reg, tsbox.Spec{Name: "getOrder", Requires: "orders:read", Doc: "Get an order by id."}, getOrder)
```

Notes:
- **List and search functions** should apply the scope **in the query** (`WHERE tenant_id = $1`) rather than filtering afterwards (see [databases](#databases-and-other-network-services)).
- **Calling tsbox without HTTP** (`sb.Execute` from a queue consumer or an agent loop): put the user into the context you pass, `sb.Execute(withUser(ctx, u), principal, code, input)`.
- **If you only have the user ID** (no middleware value), look the tenant up from the principal instead: `p, _ := tsbox.PrincipalFrom(ctx)` and `tenant, err := users.TenantOf(ctx, p.ID)`. Cache it, because a script may call many functions in one run.
- **Fail closed:** if the user or tenant is missing from the context, return an error rather than unscoped data.

### Per-argument limits

Inputs arrive as strictly decoded JSON (unknown fields and wrong types are rejected), but business rules are up to you:

```go
func(ctx context.Context, in SearchInput) ([]Recipe, error) {
	limit := min(max(in.Limit, 1), 50)                 // cap result size
	if len(in.Query) > 200 { return nil, errors.New("query too long") }
	…
}
```

### Field-level visibility

Scripts see exactly the fields of a function's output type, and the declarations show those fields. To hide fields from some roles, register **separate functions with separate output types**:

```go
type RecipePublic struct { ID, Name string; Servings int }
type RecipeInternal struct { RecipePublic; CostPrice float64; SupplierID string }

tsbox.Register(reg, tsbox.Spec{Name: "getRecipe", Requires: "recipes:read"}, …)          // returns RecipePublic
tsbox.Register(reg, tsbox.Spec{Name: "getRecipeCosts", Requires: "recipes:costs"}, …)    // returns RecipeInternal
```

### Credentials and third-party APIs

Never pass secrets into the sandbox. The handler holds the credential and the script only gets the result:

```go
tsbox.Register(reg, tsbox.Spec{Name: "getIngredientPrice", Requires: "prices:read"},
	func(ctx context.Context, in struct{ Name string `json:"name"` }) (Price, error) {
		return pricingClient.Get(ctx, in.Name) // pricingClient carries the API key
	})
```

The permission gates who can trigger the external call. The handler decides exactly what is sent.

### Databases and other network services

Scripts can't open connections. The engine has no sockets, by design. To let scripts use Postgres or another service, **pre-register one Go function per operation**. Each runs fixed, parameterized code with its own permission, and the service keeps the connection pool and credentials:

```go
tsbox.Register(reg, tsbox.Spec{Name: "listOrders", Requires: "orders:read", Doc: "Orders of a customer, newest first."},
	func(ctx context.Context, in struct {
		CustomerID string `json:"customerId"`
		Limit      int    `json:"limit,omitempty"`
	}) ([]Order, error) {
		p, _ := tsbox.PrincipalFrom(ctx)
		rows, err := pool.Query(ctx,
			`SELECT id, total, created_at FROM orders
			 WHERE tenant_id = $1 AND customer_id = $2
			 ORDER BY created_at DESC LIMIT $3`,
			u.TenantID, in.CustomerID, min(max(in.Limit, 1), 100))
		if err != nil {
			return nil, errors.New("could not load orders") // don't leak SQL errors
		}
		return pgx.CollectRows(rows, pgx.RowToStructByName[Order])
	})
```

The script can only choose **which** registered operation to call and with **which typed arguments**. It never sends SQL. That keeps the guarantees of the rest of this document:
- every database operation is visible in `api.d.ts`
- each is gated by a permission
- each is scoped to the caller (tenant, ownership) in Go
- each can be audited

**Don't register a function that accepts SQL, query fragments, table or column names, or anything else that lets the script compose its own query.** That would turn a narrow API back into arbitrary database access. If scripts need flexibility, add typed parameters (filters, sort keys from an allowed list, limits) to a specific function instead.

### High-risk operations

- Give them a **separate permission** that only a few roles have (`billing:refund`, not `billing:*` for everyone).
- **Make them idempotent.** If a run times out while the handler is still working, the caller sees `execution timed out`, but the operation may still complete. A retry must not apply it twice. Use a request ID, or check-then-write in one transaction.
- **Write audit logs** inside the handler using `PrincipalFrom(ctx)`. They record every call, even from deep inside a script.
- **Require extra confirmation** where it matters. For example, make the function take a `confirmationToken` that your UI gets from the user, and check it in the handler.
- **Limit blast radius:** `Config.MaxHostCalls` caps calls per run (default 100), and per-user rate limits in front of the endpoints cap runs.

### Who may register scripts

`POST /scripts` only caches code. It grants nothing, and permissions are applied when the script runs. If you still want to restrict it, mount with `httpapi.Options{DisableScripts: true}` (leaving only `/execute`) or put role-checking middleware in front of that route.

## Mapping identity to principals

`Authenticate` (HTTP) or your own code (Go API) builds the principal. Derive roles from **verified** identity:

```go
Authenticate: func(r *http.Request) (tsbox.Principal, error) {
	claims, err := verifyJWT(r.Header.Get("Authorization"))
	if err != nil {
		return tsbox.Principal{}, err // 401
	}
	return tsbox.Principal{ID: claims.Subject, Roles: claims.Roles}, nil
},
```

- If your middleware already stores a verified user in the request context, map that user instead, as in [per-record checks](#per-record-checks-tenants-ownership-and-other-user-data).
- **Never accept roles from the request body** or unverified headers.
- **Keep role names stable** and map your identity provider's groups to them in one place.
- **A suspended user** should get an error with `StatusCode() int` returning 403, or a principal with no roles.

## What you can't restrict (and why it's fine)

- **JavaScript built-ins** (`Math`, `JSON`, `Array`, `Date`, `eval` and so on) are always available. They only compute inside the sandbox's own memory and can't reach anything outside it. `eval` can only produce more of the same sandboxed code.
- **CPU within the timeout.** A script can spin until `Timeout`. Use `MaxConcurrent` and rate limiting to bound total cost.
- **Elapsed time** is measurable with `performance.now()`.

For deterministic scripts, set `Config.Now = tsbox.FixedClock(t)`. `Date` is then frozen, and `Math.random()` repeats the same sequence on every run.

Removing individual built-ins (for example `eval`) would need a custom engine build that creates the context with `JS_NewContextRaw` and only the intrinsics you want (see [engine.md](engine.md#custom-builds)).

## Testing permissions

Pin the access model down with a table test over role × function:

```go
func TestAccessMatrix(t *testing.T) {
	sb, _ := tsbox.New(buildRegistry(fakeStore()), policy, tsbox.DefaultConfig())
	defer sb.Close()

	cases := []struct {
		role, fn string
		allowed  bool
	}{
		{"viewer", "getRecipe", true},
		{"viewer", "updateServings", false},
		{"viewer", "deleteRecipe", false},
		{"editor", "updateServings", true},
		{"editor", "createRecipe", false},
		{"admin", "deleteRecipe", true},
	}
	for _, c := range cases {
		p := tsbox.Principal{ID: "t", Roles: []string{c.role}}
		decls := sb.Declarations(p)
		visible := strings.Contains(decls, "  "+c.fn+"(")
		res := sb.Execute(context.Background(), p, `return typeof api.`+c.fn, nil)
		callable := string(res.Result) == `"function"`
		if visible != c.allowed || callable != c.allowed {
			t.Errorf("%s/%s: visible=%v callable=%v, want %v", c.role, c.fn, visible, callable, c.allowed)
		}
	}
}
```

Test per-record rules by calling your handlers directly, with a context built the same way your middleware does. Add `tsbox.WithPrincipal` if the handler also reads the principal:

```go
func TestGetOrderIsTenantScoped(t *testing.T) {
	ctx := withUser(context.Background(), User{ID: "u1", TenantID: "acme", Roles: []string{"viewer"}})
	ctx = tsbox.WithPrincipal(ctx, tsbox.Principal{ID: "u1", Roles: []string{"viewer"}})

	// "o-globex-1" belongs to another tenant in the test database.
	if _, err := getOrder(ctx, struct{ ID string `json:"id"` }{ID: "o-globex-1"}); err == nil {
		t.Fatal("cross-tenant read allowed")
	}
}
```

## Reference

| API | Purpose |
|---|---|
| `tsbox.Spec{Name, Doc, Requires}` | Declare a function and the permission it requires |
| `tsbox.Register(reg, spec, handler)` | Add it to the registry |
| `tsbox.Policy{role: []Permission}` | Role → permissions. Supports `resource:*` and `*` |
| `Policy.Validate(reg)` | Catch grants that match nothing (run by `tsbox.New`) |
| `Policy.Resolve(principal)` | The principal's effective `PermissionSet` |
| `PermissionSet.Has(permission)` | Wildcard-aware check |
| `tsbox.Principal{ID, Roles}` | The caller |
| `tsbox.PrincipalFrom(ctx)` | The caller, inside a handler |
| `tsbox.WithPrincipal(ctx, p)` | Attach a principal to a context (for testing handlers) |
| `sb.Declarations(principal)` | The caller's TypeScript API |
