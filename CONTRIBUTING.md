# Contributing

## Setting up

You need Go, at the version `go.mod` names. Some tests need more, and say so or skip without it:

- **workerd**, which agents' code runs in: on `PATH`, or named by `ACENTRIC_WORKERD_BIN`, at the
  version the image has (`WORKERD_VERSION` in the `Dockerfile`, from npm's
  `@cloudflare/workerd-<system>`; `scripts/install-workerd.sh <dir>` installs it on Linux, as CI
  does). Without it, the tests that run agents' code use a stand-in; `ACENTRIC_REQUIRE_WORKERD=1`,
  which CI sets, makes them fail instead.
- **Postgres** (`initdb` and `postgres` on `PATH`, or a database at `ACENTRIC_TEST_POSTGRES_URL`),
  for the suite on Postgres: `ACENTRIC_TEST_STORE=postgres go test ./conformance/...`.
- **Docker**, for the image and the deploy recipes' tests; **kind** and `kubectl` for the
  Kubernetes recipe's.

## The commands

| Command                                               | What it does                                                                                  |
| ----------------------------------------------------- | --------------------------------------------------------------------------------------------- |
| `./scripts/check`                                     | `gofmt`, `go build`, `go vet`, `tools/lint`, and `go test -race ./...`: what a pull request runs. |
| `go run ./tools/lint`                                 | The package boundaries, the code's hygiene, and that every spec clause has a conformance test. |
| `go run ./tools/ci pr-gate --mode=<mode> --base=main` | The pull request's mode, checked against what it changes (see [PR policy](docs/pr-policy.md)). |
| `go run ./tools/ci integrate`                         | What main runs: the check, and a build for every system a release is made for.               |
| `scripts/image-smoke.sh <image>`                      | Runs an image of the server: it starts, and an agent deployed to it runs in its workerd.      |
| `deploy/<recipe>/test.sh`                             | Brings a deploy recipe up as people would, and checks it (each says what it needs).           |
| `scripts/upgrade-test.sh`                             | From the last release's image to this commit's, and back.                                     |

Run `./scripts/check` before you open a pull request.

## How the repository is laid out

- `cmd/acentric-server` and `cmd/acentric-machine`: the two programs, which wire the parts
  together.
- `internal/`: the engine. `protocol` is the wire's types, `core` the engine itself behind
  interfaces, and the rest are what those interfaces are made with (stores, providers, the
  machines' hub and daemon, workerd and QuickJS, the HTTP server). Which may import which is in
  [AGENTS.md](AGENTS.md) and [architecture](docs/architecture.md), and `tools/lint` checks it.
- `specs/`: what the engine does, clause by clause. `conformance/`: a black-box test for each
  clause, through the API.
- `sdk/agent`: `@acentric/agent`, which agents are written with.
- `deploy/`: the recipes for running the server. `docs/`: the documentation.

## Tests

A behaviour is tested from outside, in `conformance/`, against a real server, and bound to its
clause with `harness.Spec(t, "AREA-NNN")`. A test there imports only `internal/protocol`,
`conformance/harness` and the standard library. A change of behaviour changes its clause in
`specs/` first.

## Pull requests

Each pull request says its mode in its description (`Mode: spec`, `fix`, `refactor` or `chore`),
and CI checks that it changes only what that mode may: see [PR policy](docs/pr-policy.md). A
change that people who run a server should know of goes in [CHANGELOG.md](CHANGELOG.md), under
the version it will be released in.

## Style

- `gofmt`. Errors are returned, not printed: `internal/` uses `log/slog`, and has no
  `fmt.Print*`, `log.Print*` or `os.Exit`.
- A secret is a `protocol.Secret`, which never shows its value but by `.Expose()`.
- Messages people read say what happened and what to do, in plain words.
