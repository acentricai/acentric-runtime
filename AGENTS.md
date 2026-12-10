# AGENTS.md — Operating Rules for Humans & Coding Actors

This repository is engineered for **high-throughput, spec-driven, agent-authored PRs**.
Every rule below is enforced automatically by `./scripts/check` and `tools/ci`.

## Before You Write Code

1. **Read the relevant spec in `specs/` first.** Never invent behavior that contradicts a spec clause.
2. **Choose your PR Change Mode** before starting work (see [docs/pr-policy.md](docs/pr-policy.md)):
   - `refactor` — internal restructuring only. **Forbidden from touching `specs/` or `conformance/`.** Auto-merges on green CI.
   - `fix` — bug fix matching existing spec. **Must add/update a black-box test in `conformance/`** reproducing the bug. Must not alter `specs/`. Auto-merges on green CI.
   - `spec` — intentional behavior/API change. **Must update `specs/` first** (with stable `[AREA-NNN]` clause IDs), then `conformance/`, then `internal/`. Humans review only the generated **PR Spec Report** (never the Go diff).
   - `chore` — docs, CI, tooling, build config only. Auto-merges on green CI.
3. **Always declare `Mode: <mode>` in the PR description** and keep `What & Why` concise so humans understand the intent without opening code diffs.

## Architectural Laws (Enforced Statically by `tools/lint`)

- `internal/protocol`: leaf contract layer. Imports Go stdlib **only**.
- `internal/kit`: shared domain kernel (errors, `Sealer`, substrate interfaces, pure helpers). Imports pure stdlib (no `database/sql`, `net/http`, `os/exec`) + `internal/protocol` **only**.
- Independent vertical modules (`internal/auth`, `internal/agents`, `internal/providers`, `internal/machines`, `internal/executors`, `internal/mcp`, `internal/search`, `internal/ops`): each may import **only** `internal/protocol`, `internal/kit`, and itself — never sibling modules, `internal/engine`, `internal/store`, `internal/server`, or `internal/runtime`. Domain root packages (`auth`, `agents`, `providers`, `machines`, `executors`) also forbid `database/sql`, `net/http`, and `os/exec`.
- `internal/blob`, `internal/bus`: substrate adapters implementing `kit.BlobStore` and `kit.EventBus`. May import `internal/protocol`, `internal/kit`, and self **only**.
- `internal/engine`: central actor & durable turn harness. Imports pure stdlib (no `database/sql`, `net/http`, `os/exec`), `internal/protocol`, `internal/kit`, and module root contracts **only** — never concrete sub-adapters, `internal/store`, or `internal/server`.
- `internal/store`: SQL persistence implementing module root `Store` interfaces and `engine.Store`. Never imports `internal/server` or concrete provider/machine/executor sub-adapters.
- `internal/server`: HTTP/SSE/WS translation layer depending on narrow service interfaces. Never imports `internal/store` or concrete module sub-adapters.
- `internal/runtime`: unified composition root wiring concrete modules, adapters, engine, and server.
- `conformance/` (except `conformance/harness`): **strictly black-box**. May only import `internal/protocol`, `conformance/harness`, and stdlib.
- **No mock-heavy internal unit tests.** Verify behavior through black-box `conformance/` suites bound to spec clause IDs (`harness.Spec(t, "AREA-NNN")`) and lightweight in-memory per-module unit tests.
- **No `fmt.Print*`, `log.Print*`, or `os.Exit` in `internal/`.** Use `log/slog` and return errors.
- **Never handle raw secret strings loosely.** Wrap all sensitive values in `protocol.Secret`.

## Verification Gate (Mandatory Before Opening/Updating a PR)

Run the exact gate CI runs:

```bash
./scripts/check
```

To test PR scope enforcement locally against `main`:

```bash
go run ./tools/ci pr-gate --mode=<refactor|fix|spec|chore> --base=main
```
