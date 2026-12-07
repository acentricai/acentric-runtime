# CI/CD Design

## Runner-Agnostic Core

All verification, integration, and release logic lives inside `tools/ci` (pure Go, zero external CI plugins).
GitHub Actions workflows in `.github/workflows/` are intentionally thin (~25 lines) wrappers that invoke:

- `go run ./tools/ci pr-gate` — on every pull request
- `go run ./tools/ci integrate` — in the Merge Queue (`merge_group`)
- `go run ./tools/ci release` — for Nightly and Prod release artifacts

**Migrating to self-hosted warm runners later** requires changing only `runs-on:` in `.github/workflows/*.yml` (or invoking `go run ./tools/ci ...` directly from a self-hosted webhook/Acentric actor) — zero pipeline rewrites.

## Three Verification Tiers

1. **Inner loop (local / coding actor machine, ~2–5s):**
   `./scripts/check` — `gofmt`, `go build`, `go vet`, `tools/lint` (DAG + AST hygiene + spec traceability), and `go test -race ./...`.
2. **PR Gate & Automated Report (`pr.yml`, ~10–20s):**
   Enforces the PR's declared Change Mode (`refactor` / `fix` / `spec` / `chore`) against the base branch diff, runs `check`, and posts/updates a sticky **PR Spec & Impact Report** comment (exact spec clause diff, conformance coverage, and architecture blast radius) so humans never need to read raw code diffs. Non-spec PRs (`refactor`, `fix`, `chore`) are auto-merge eligible as soon as CI is green. Beside it, the `image` job builds the server's image for `linux/amd64` and runs `scripts/image-smoke.sh` on it: the image starts, and an agent deployed to it is run in its `workerd`.
3. **Continuous Integration / Merge Queue (`merge-queue.yml`):**
   Triggered on GitHub Merge Queue (`merge_group`) batches against latest `main`. Runs `check` + `-tags=e2e` real boundary tests (`workerd` + `acentric-machine`) + cross-compilation for `linux/amd64`, `linux/arm64`, and `darwin/arm64`. The `image` job checks the image as on a PR.

## Continuous Deployment: Nightly vs Prod

| Channel | Trigger | Artifacts | Target |
| --- | --- | --- | --- |
| **`nightly`** | Scheduled daily (02:00 UTC) + manual `workflow_dispatch` | Static binaries (`acentric-server`, `acentric-machine`, `acentric`) + `SHA256SUMS.txt` published to rolling `nightly` GitHub pre-release; image `ghcr.io/acentricai/acentric-runtime:nightly` and `:<version>` | Staging / dogfood instance (runs Slack coding actors) |
| **`prod`** | Version tag push (`vX.Y.Z`) | Immutable GitHub Release with static binaries + `SHA256SUMS.txt`; image `ghcr.io/acentricai/acentric-runtime:<version>`, `:<version without v>` and `:latest` (each image is checked with `scripts/image-smoke.sh` before the release is published) | Production servers & self-updating `acentric-machine` daemons |

Both channels map directly to the `stable` / `nightly` self-update channels in `specs/server.md`.
