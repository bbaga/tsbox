# tsbox documentation

| Document | For | Covers |
|---|---|---|
| [Onboarding](onboarding.md) | Service teams | Integrating tsbox step by step: install the engine, register functions, define roles, mount endpoints, connect an LLM, tune, test, production checklist, troubleshooting |
| [Permissions](permissions.md) | Service teams, security reviewers | Roles and permissions, granting whole groups or single functions, per-record and field-level control, databases through pre-registered functions, testing your access model |
| [Script reference](scripting.md) | Script authors, LLM prompts | What a script can use, calling the API, limits, every error message, prompt tips |
| [Design and tool choices](design.md) | Everyone curious, reviewers | Why code instead of tool calls, why TypeScript, WebAssembly, wazero, QuickJS-ng and esbuild, alternatives, threat model, performance |
| [The engine](engine.md) | Maintainers, auditors | The engine's host interface, run lifecycle, building, reproducibility, hash pinning, upgrades, releases, custom builds |
| [Comparison with Cloudflare](comparison.md) | Decision makers | tsbox and Cloudflare's Code Mode stack side by side, and when to choose which |

Start with the [README](../README.md) for installation and a quick start.
