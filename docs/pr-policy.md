# PR Policy — A PR as a Unit of Change

When any human or Slack coding actor can open a PR in minutes, code volume stops being the bottleneck — **clarity of intent and resistance to silent regressions** become paramount.

Every PR must declare exactly one **Change Mode** in its description (`Mode: <mode>`), enforced automatically by `tools/ci pr-gate`:

## Change Modes

| Mode | Allowed Scope | Enforcement | Human Review Focus |
| --- | --- | --- | --- |
| `refactor` | `internal/`, `cmd/`, `sdk/` | **Must NOT touch `specs/` or `conformance/`.** Prevents agents from weakening specs or tests to get green CI. | Minimal — green static laws + unchanged conformance prove behavior preservation. |
| `fix` | `internal/`, `cmd/`, `sdk/`, `conformance/` | **Must NOT touch `specs/`.** If runtime code changes, **must** add/update a black-box test in `conformance/` reproducing the bug. | Confirm the new conformance case accurately reflects the existing spec. |
| `spec` | `specs/`, `conformance/`, `internal/`, `cmd/`, `sdk/`, `docs/` | **Must modify `specs/`** (adding or revising `[AREA-NNN]` clauses) and prove new clauses in `conformance/`. | **Primary human review focus:** read the `specs/` diff and `conformance/` cases first. |
| `chore` | `.github/`, `docs/`, `tools/`, `scripts/`, `AGENTS.md`, `README.md`, `go.mod` | Cannot modify runtime code, `specs/`, or `conformance/`. | Quick sanity check on tooling/config. |

## Why This Works

- **No silent contract drift**: An agent fixing a bug or cleaning up code cannot quietly alter a spec or weaken a test.
- **High-leverage review**: Reviewers focus on *what* changed (`specs/` + `conformance/`), while Go's compiler, `tools/lint`, and the black-box conformance suite guard the *how*.
