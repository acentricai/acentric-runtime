# CI/CD

## Runner-agnostic core

All verification, integration and release logic lives in `tools/ci` (plain Go, no CI plugins).
The workflows in `.github/workflows/` are thin wrappers that run:

- `go run ./tools/ci pr-gate` on every pull request;
- `go run ./tools/ci integrate` in the merge queue (`merge_group`) and on `main`;
- `go run ./tools/ci release` for nightly and prod releases.

Moving to self-hosted runners changes only `runs-on:`.

## Verification tiers

1. **Inner loop (local, seconds):** `./scripts/check` runs `gofmt`, `go build`, `go vet`,
   `tools/lint` (the package DAG, AST hygiene and spec traceability) and `go test -race ./...`.
2. **PR gate (`pr.yml`):** enforces the PR's declared change mode (`refactor` / `fix` / `spec` /
   `chore`, [pr-policy.md](pr-policy.md)) against the base branch's diff, runs `check`, and keeps
   a **PR Spec & Impact Report** comment up to date: the spec clauses changed, their conformance
   coverage and the architecture's blast radius. Beside it, the `image` job builds the server's
   image for `linux/amd64` and runs `scripts/image-smoke.sh` on it: the image starts, and an agent
   deployed to it runs in its `workerd`.
3. **Integration (`merge-queue.yml`, merge queue and `main`):** `check`, the `-tags=e2e` boundary
   tests (`workerd` and `acentric-machine`), and a cross-compile for `linux/amd64`, `linux/arm64`
   and `darwin/arm64`. The `postgres` job runs the conformance suite on Postgres
   (`ACENTRIC_TEST_STORE=postgres`), and the `image` job checks the image as on a PR.
4. **Recipes (`recipes.yml`):** on a PR that changes `deploy/`, the `Dockerfile`,
   `scripts/upgrade-test.sh` or the workflow, and on every push to `main`. Each recipe is brought
   up as people would and checked by its `test.sh`: Compose, Kubernetes on kind, and systemd. The
   Terraform recipe is checked with `terraform fmt`, `init -lockfile=readonly` and `validate`. On
   `main`, `scripts/upgrade-test.sh` runs the last release's image on data it filled, then this
   commit's on it, then the old one again from the backup taken before the upgrade.

## Releases

| Channel       | Trigger                                              | What is published                                                                                   |
| ------------- | ---------------------------------------------------- | --------------------------------------------------------------------------------------------------- |
| **`nightly`** | Daily at 02:00 UTC, and `workflow_dispatch`          | `acentric-server_<os>_<arch>`, `acentric-machine_<os>_<arch>` and `SHA256SUMS.txt` on the rolling `nightly` pre-release; the image `ghcr.io/acentricai/acentric-runtime:nightly-<date>-<sha>` and `:nightly` |
| **`prod`**    | A tag `vX.Y.Z`                                       | A GitHub release of the same files; the image `ghcr.io/acentricai/acentric-runtime:X.Y.Z` and `:latest` |

A release's version is its tag without the `v`: `v0.0.1` is `0.0.1`, as the server, its image,
its backups and its files name it. Each release first runs `integrate`, and the image is built and
checked with `scripts/image-smoke.sh` before anything is published. The image is built for
`linux/amd64` and `linux/arm64`; the programs for `linux/amd64`, `linux/arm64` and
`darwin/arm64`.

To release: add the version's notes to [CHANGELOG.md](../CHANGELOG.md), merge, then tag `main`
and push the tag:

```sh
git tag v0.0.1 && git push origin v0.0.1
```

The two channels are the `prod` and `nightly` channels a server reads its updates from
(`[SRV-021]`).
