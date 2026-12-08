# acentric-runtime

Self-hosted runtime for **actors** — durable AI agents that live beyond chat.

## Stack

- **Go (`cmd/`, `internal/`)**: Single-codebase static binaries for `acentric-server` (the engine and its `/v1` API) and `acentric-machine` (the daemon of a machine).
- **`workerd`**: Sandboxed V8 isolate execution for deployed TypeScript agent bundles.
- **QuickJS** (`modernc.org/quickjs`, pure Go): the deterministic, replayable sandbox `code` mode scripts run in on the engine (`machine: false` actors).
- **TypeScript (`sdk/agent`)**: the `@acentric/agent` SDK agents are written with.

## Quick Commands

```bash
# Run full local gate (gofmt, build, vet, architectural/spec lint, race conformance tests)
./scripts/check

# Run merge-queue integration gate (includes e2e boundary tests + cross-compile)
go run ./tools/ci integrate

# Build nightly release binaries into dist/
go run ./tools/ci release --channel=nightly --version=nightly-$(git rev-parse --short HEAD)
```

## Running it

[docs/guides/quickstart.md](docs/guides/quickstart.md) runs a server, deploys an agent and talks
to it. The recipes in [deploy/](deploy/README.md) run a server for real: Docker Compose,
Kubernetes, systemd, and Terraform on AWS. All of the docs are in [docs/](docs/README.md).

## Key Docs

- [AGENTS.md](AGENTS.md) — Rules for coding actors and contributors
- [CONTRIBUTING.md](CONTRIBUTING.md) — Setting up, testing, and opening a PR
- [docs/reference/api.md](docs/reference/api.md) — How the `/v1` API is called
- [specs/README.md](specs/README.md) — Specifications & clause ID index
- [docs/architecture.md](docs/architecture.md) — Package DAG, scaling seams, runtime choices
- [docs/pr-policy.md](docs/pr-policy.md) — PR as a Unit of Change (`refactor` / `fix` / `spec` / `chore`)
- [docs/ci-cd.md](docs/ci-cd.md) — Runner-agnostic CI, Merge Queue, Nightly vs Prod CD

## License

Apache-2.0: see [LICENSE](LICENSE). To report a vulnerability, see [SECURITY.md](SECURITY.md).
