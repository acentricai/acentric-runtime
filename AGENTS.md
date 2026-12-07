# AGENTS.md — Operating Rules for Humans & Coding Actors

This repository is engineered for **high-throughput, spec-driven, agent-authored PRs**.
Every rule below is enforced automatically by `./scripts/check` and `tools/ci`.

## Before You Write Code

1. **Read the relevant spec in `specs/` first.** Never invent behavior that contradicts a spec clause.
2. **Choose your PR Change Mode** before starting work (see [docs/pr-policy.md](docs/pr-policy.md)):
   - `refactor` — internal restructuring only. **Forbidden from touching `specs/` or `conformance/`.**
   - `fix` — bug fix matching existing spec. **Must add/update a black-box test in `conformance/`** reproducing the bug. Must not alter `specs/`.
   - `spec` — intentional behavior/API change. **Must update `specs/` first** (with stable `[AREA-NNN]` clause IDs), then `conformance/`, then `internal/`.
   - `chore` — docs, CI, tooling, build config only.
3. **Always declare `Mode: <mode>` in the PR description.**

## Architectural Laws (Enforced Statically by `tools/lint`)

- `internal/protocol`: leaf contract layer. Imports Go stdlib **only**.
- `internal/core`: domain engine & harness. Imports stdlib (no `database/sql`, `net/http`, `os/exec`) + `internal/protocol` **only**. Depend on interfaces, never concrete storage/providers/transports.
- `internal/store`, `internal/blob`, `internal/bus`, `internal/provider`, `internal/machine`, `internal/executor`: concrete adapters. May import `internal/protocol` and `internal/core`, never `internal/server` or sibling adapters.
- `internal/server`: HTTP/SSE/WS translation layer. May import `internal/protocol` and `internal/core`, never concrete storage adapters directly.
- `conformance/` (except `conformance/harness`): **strictly black-box**. May only import `internal/protocol`, `conformance/harness`, and stdlib.
- **No mock-heavy internal unit tests.** Verify behavior through black-box `conformance/` suites bound to spec clause IDs (`harness.Spec(t, "AREA-NNN")`) and targeted fault-injection/invariant tests.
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
