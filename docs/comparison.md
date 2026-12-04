# tsbox compared with Cloudflare's Code Mode stack

tsbox implements the idea behind Cloudflare's [Code Mode](https://blog.cloudflare.com/code-mode/) (give a model one "run code" tool plus a typed API, instead of many tool calls) as an embeddable Go library. This page compares it with what Cloudflare has open-sourced and hosts, so you can choose. Statements about Cloudflare come from their public docs and blog posts linked below, as of December 2026.

## What Cloudflare provides

| Piece | Open source? | What it is |
|---|---|---|
| [`workerd`](https://github.com/cloudflare/workerd) | Yes (Apache-2.0) | The V8-isolate runtime behind Workers. Its README warns it is **"not a hardened sandbox"**, and that untrusted code should run inside a VM |
| Production hardening | No | Namespaces and seccomp around the runtime, grouping tenants by trust level, Spectre mitigations, V8 memory protection keys, patching V8 within hours ([security model](https://developers.cloudflare.com/workers/reference/security-model/)) |
| [Dynamic Worker Loader](https://blog.cloudflare.com/dynamic-workers) | No (hosted, open beta) | Creates a fresh isolate per snippet of code at runtime, with `env` bindings as capabilities and `globalOutbound` control |
| [`@cloudflare/codemode`](https://developers.cloudflare.com/agents/tools/codemode/how-it-works/) | Yes (MIT, beta) | TypeScript SDK: MCP/OpenAPI schemas → TypeScript API, the `codemode` tool, `search()`/`execute()`, approvals, replay, snippets. Its sandboxed executor (`DynamicWorkerExecutor`) uses the hosted loader |

So the open-source parts are the runtime and the agent SDK. **The hardened, per-request sandbox is a hosted service.**

## What tsbox provides

| | Cloudflare | tsbox |
|---|---|---|
| **Where code runs** | Cloudflare's platform, or your own `workerd` (C++/V8) beside your service | Inside your Go process. `go get` plus one ~1 MB engine file |
| **Isolation you get out of the box** | Hosted: strong. Self-hosted `workerd`: you must add a VM or similar | A WebAssembly sandbox with nothing granted, and system features compiled out of the engine |
| **Service language** | JavaScript/TypeScript Workers | Go: your handlers, types and authentication |
| **API definition** | MCP/OpenAPI schemas → TypeScript | Go functions and structs → TypeScript, generated from the types |
| **Access control** | Approval hooks per call | Built-in roles and permissions. Each caller sees and receives only permitted functions, and every call is checked again |
| **Network from scripts** | `fetch` allowed, interceptable through `globalOutbound` | None. All I/O goes through pre-registered functions |
| **Data across the boundary** | Live RPC objects (Cap'n Web) | JSON only, strictly decoded |
| **Limits** | Platform CPU and subrequest limits | Uncatchable timeout and out-of-memory, stack, calls per run, input/output/log sizes, concurrency |
| **Engine** | V8 with JIT: fastest, large attack surface | QuickJS-ng interpreter, no JIT: small, slower at heavy computation |
| **Supply chain** | Trust V8 and the platform | Engine built from pinned, hash-verified sources. The binary is verified at start-up and no binaries are in the Go module |
| **HTTP endpoints** | Build them yourself in a Worker | A mountable handler with on-demand and register-then-run modes |
| **Cost** | Workers pricing (Dynamic Workers: $0.002 per unique Worker per day after beta, plus CPU) | Your own CPU |
| **Latency** | Isolate start-up "a few milliseconds" | About 1 ms per HTTP round trip (p50), measured locally |

## Where Cloudflare is ahead

- **Performance for heavy computation.** V8 compiles JavaScript to machine code, while QuickJS interprets it. For short glue code that waits on API calls (the Code Mode use case) the difference is negligible. For heavy number-crunching it isn't.
- **Hardening at internet scale.** Cloudflare runs untrusted code from millions of tenants with a dedicated security team. With tsbox, the WebAssembly sandbox is the main boundary. For hostile code, also run your service in a container or VM with seccomp or gVisor (see [design.md](design.md#threat-model)).
- **A fuller platform.** `fetch`, npm bundling, Web APIs, Durable Object storage. tsbox intentionally offers none of these.
- **Agent tooling.** Approvals that pause a run, durable replay and rollback, saved snippets, and `search()` over very large APIs.

## When to choose which

**tsbox** fits when:
- Your service is written in Go, and scripts (often written by an LLM) should call **your** API.
- You want role-based access built in, and code running inside your own process without a separate platform.
- No outbound network from scripts is a requirement, not a limitation.

**Cloudflare** fits when:
- You're already on Workers.
- Scripts need `fetch` or npm packages.
- Code must run at the edge, or you want their agent tooling (approvals, replay, `search()`) today.

## Possible tsbox additions inspired by Code Mode

These fit tsbox's model and aren't built yet:
- **Approval hooks** for risky functions, for example a flag in `Spec` that asks the service to confirm a call before the handler runs.
- **`search()` over the API** for very large registries, so the model doesn't need the full `api.d.ts` in context.
