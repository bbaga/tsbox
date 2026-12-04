# Script reference

What a tsbox script can and can't do: for people writing scripts, and for prompting an LLM that writes them. For the service side see [onboarding.md](onboarding.md).

## Shape of a script

A script is the **body of an async function**. Use `await` anywhere and `return` the result:

```ts
const order = await api.getOrder({ id: input.orderId });
if (order.status !== "open") {
  return { ok: false, reason: `order is ${order.status}` };
}
return { ok: true, total: order.lines.reduce((sum, l) => sum + l.price * l.qty, 0) };
```

- **TypeScript or plain JavaScript.** Types are stripped before running and not checked, so a type error only shows up if it causes a runtime error.
- **The result must be JSON-serializable:** objects, arrays, strings, numbers, booleans, `null`. Returning nothing (or `undefined`) gives `null`. Functions, `BigInt`, symbols and cyclic objects fail.
- **No `import` or `export`.** Static imports are a compile error and dynamic `import()` always rejects. Everything a script can use is already in scope.

## What's in scope

| Global | What it is |
|---|---|
| `api` | The functions **you** may call, frozen. Each takes one JSON argument and returns a promise. The exact set depends on your role. Get it from `GET /api.d.ts` |
| `input` | The request's `input` JSON, deeply frozen. `null` if none was sent |
| `console.log` / `info` / `warn` / `error` / `debug` | Lines are returned in the response's `logs` (size-capped). Objects are printed as JSON |
| Standard JavaScript (ES2023) | `Object`, `Array`, `Map`, `Set`, `JSON`, `Math`, `Date`, `Promise`, `RegExp`, typed arrays, string and number methods, `atob`/`btoa`, `queueMicrotask`, `performance.now()`, `eval`, and so on. There is no `Intl` |

**Not available:** `fetch` or any network access, files, environment variables, `process`, `require`, timers (`setTimeout`/`setInterval`), workers, Node or browser APIs. All interaction with the outside world goes through `api`.

The service can freeze the clock (`Date`) for deterministic runs. `Math.random()` then also repeats the same sequence each run, and `performance.now()` still measures elapsed time inside the run. `Math.random` is never suitable for secrets.

## Calling the API

Every `api` function takes **one object** and returns a **promise**:

```ts
const recipe = await api.getRecipe({ id: "r1" });
```

- **Arguments are checked.** An unknown field or a wrong type rejects the promise, for example `invalid input for getRecipe: json: unknown field "ids"`.
- **Errors raised by the service reject the promise** with an `Error` you can catch:
  ```ts
  try {
    await api.getRecipe({ id: "nope" });
  } catch (e) {
    console.log("lookup failed:", String(e)); // Error: recipe "nope" not found
  }
  ```
- **Functions outside your role don't exist.** `api.deleteRecipe` is `undefined` for a viewer, so calling it throws `TypeError: not a function`. Use `typeof api.x === "function"` to check.
- **Calls run one at a time on the service,** but `Promise.all` still keeps your code simple:
  ```ts
  const prices = await Promise.all(names.map((name) => api.getIngredientPrice({ name })));
  ```
- **There's a call budget per run** (100 by default). Prefer list or batch functions over calling a single-item function in a loop.

## Limits

| Limit | Default | What happens |
|---|---|---|
| Wall-clock time (including API calls) | 5 s | The run stops with `execution timed out`. It **can't be caught**: `try/catch` and promise chains don't prevent it. If an API call is still running at the deadline, the run ends anyway, but that call may still complete on the service |
| Memory | 64 MiB | `out of memory`. It **can't be caught** either. Release large data you no longer need |
| Call stack | 1 MiB | `RangeError: Maximum call stack size exceeded` (catchable) |
| API calls | 100 per run | Further calls reject with `host call limit (100) exceeded` |
| Code / input size | 64 KiB each | Rejected before running |
| Result / logs size | 256 KiB each | The result is rejected. Logs are truncated with `[output truncated]` |

The service may configure different values.

## Every run starts fresh

Each run gets a brand-new engine instance. Nothing persists between runs: no global variables, no caches, no changes to built-ins. Pass state in through `input`, or keep it in the service through `api` functions.

## Errors you may see

The response's `error` field contains one of these:

| Error | Meaning |
|---|---|
| `compile error: line L:C: …` | TypeScript/JavaScript syntax error. Line numbers match your script |
| `Error: … ` with a stack trace | Your script threw, or an `api` call failed and you didn't catch it. Stack line numbers refer to the transpiled script and include a few internal frames |
| `TypeError: not a function` | You called an `api` function that doesn't exist for your role, or misspelled it |
| `invalid input for X: …` | Wrong or unknown argument fields for `api.X` |
| `execution timed out` | Took longer than the time limit. If it adds `(handler X did not return in time; it may still complete)`, the service's `api.X` was still running, and its effect may still happen. Check before retrying a write |
| `sandbox overloaded: …` | The service is refusing new runs because too many earlier ones are stuck in a slow `api` function. Retry later |
| `out of memory` | Used more than the memory limit |
| `host call limit (N) exceeded` | Too many `api` calls in one run |
| `result is not JSON-serializable` | The returned value can't be converted to JSON |
| `TypeError: BigInt are forbidden in JSON.stringify` | The result contains a `BigInt`. Convert it with `String(x)` or `Number(x)` |
| `input is not valid JSON` / `input exceeds …` / `code exceeds …` | The request itself was rejected before running |

## Tips for LLM-written scripts

Include something like this in the tool description, along with `api.d.ts`:

> Write the body of an async TypeScript function. Call only functions on `api` as declared below; each takes one object and returns a promise. Read request data from `input`. Return a small JSON-serializable result with only what's needed to answer. No imports, network, timers or files. Prefer `Promise.all` for independent calls and list functions over loops of single calls. If a call fails, catch it and return a useful message.

Pass the whole response (`result`, `error`, `logs`) back to the model as the tool result, so it can read errors and retry.
