# Security policy

tsbox exists to run untrusted code safely, so we treat sandbox escapes and access-control bypasses as the most serious class of bug.

## Reporting a vulnerability

**Please don't open a public issue.** Use GitHub's private reporting instead: go to the repository's **Security** tab and choose **Report a vulnerability**.

Please include:
- the tsbox version (or commit) and the engine's SHA-256
- a minimal script, configuration and registry that reproduce the problem
- what the script could do that it shouldn't

You'll get an acknowledgement as soon as possible. Fixes for confirmed issues are released with an advisory.

## In scope

- **Sandbox escapes:** a script reading or writing host memory, files, environment or network, or calling functions other than the permitted `api`.
- **Access-control bypasses:** calling a function the principal's roles don't grant, or seeing it in the declarations.
- **Limit bypasses:** exceeding the memory cap, escaping the timeout, or surviving across runs (state leaking between executions or principals).
- **Tampering:** a script changing the sandbox's own setup (`api`, `input`, `console`, internal bridges) in a way that affects the host or other runs.
- **Engine verification bypasses:** tsbox loading an engine whose hash doesn't match.

## Out of scope

- Bugs in a service's own registered handlers (see [docs/permissions.md](docs/permissions.md) for how to write them safely).
- CPU use within the configured timeout, and slowness a script inflicts on itself.
- Issues that need the attacker to control the service's configuration or the engine file it trusts.

## Supported versions

Only the latest release receives security fixes before v1.0.0.

## Hardening recommendations

tsbox's main boundary is WebAssembly isolation. For hostile, internet-facing workloads, also follow the deployment advice in [docs/design.md](docs/design.md#threat-model): a separate container or VM, seccomp or gVisor, restricted outbound network, and per-user rate limits.
