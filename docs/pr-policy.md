# PR Policy — Zero-Code-Review, Spec-First PRs

When any human or coding actor can open a PR in minutes, **humans should not read Go code diffs**.
Verification is delegated to static architectural laws (`tools/lint`), black-box conformance suites (`conformance/`), and an automated **PR Spec & Impact Report** posted on every PR.

Every PR must declare exactly one **Change Mode** in its description (`Mode: <mode>`), enforced automatically by `tools/ci pr-gate`:

## Change Modes & Merge Policy

| Mode | Allowed Scope | Enforcement | Human Involvement |
| --- | --- | --- | --- |
| `refactor` | `internal/`, `cmd/`, `sdk/` | **Must NOT touch `specs/` or `conformance/`.** Prevents weakening contracts during refactors. | **None — auto-merge on green CI.** |
| `fix` | `internal/`, `cmd/`, `sdk/`, `conformance/` | **Must NOT touch `specs/`.** Runtime changes **must** add/update a black-box conformance test proving the fix. | **None — auto-merge on green CI.** |
| `chore` | `.github/`, `docs/`, `tools/`, `scripts/`, `AGENTS.md`, `README.md`, `CONTRIBUTING.md`, `CHANGELOG.md`, `SECURITY.md`, `LICENSE`, `go.mod` | Cannot modify runtime code, `specs/`, or `conformance/`. | **None — auto-merge on green CI.** |
| `spec` | `specs/`, `conformance/`, `internal/`, `cmd/`, `sdk/`, `docs/` | **Must modify `specs/`** (with `[AREA-NNN]` clauses) and prove new clauses in `conformance/`. | **Read only the PR Spec Report** (never the code diff) to confirm the *what* & *why*, then merge on green CI. |

## Automated PR Spec & Impact Report

On every PR push, `pr-gate` generates and updates a sticky comment showing:
- **Gate status & duration** (`gofmt`, `build`, `vet`, `acentric-lint`, `test -race`)
- **Review policy** (auto-merge eligible vs spec sign-off)
- **Exact Spec Clauses Added / Modified / Removed** (full human-readable clause text diffed against `main`)
- **Conformance coverage** (`X/Y` clauses covered + updated conformance files)
- **Architecture blast radius** (count of touched files per layer)
