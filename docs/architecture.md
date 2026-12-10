# Architecture

## Core Design Goals

1. **Independent, testable vertical modules + a clean central engine.** Each domain capability (`auth`, `agents`, `providers`, `machines`, `executors`, `mcp`, `search`, `ops`) lives in its own self-contained package under `internal/` and can be built, evolved, and unit-tested independently using only `internal/protocol`, `internal/kit`, and Go stdlib.
2. **Fast static verification over brittle mocks.** Architectural boundaries are enforced by `tools/lint` at AST level in <1s; behavior is verified through black-box `conformance/` suites against the real HTTP/SSE/WS server plus lightweight in-memory per-module tests.
3. **Single-binary simplicity, multi-node ready.** Default deployment is one `acentric-server` binary + SQLite + local disk blobs. Scaling seams (`Store`, `kit.BlobStore`, `kit.EventBus`, `engine.MachineRunner`) stay behind narrow interfaces so Postgres, S3/R2, and Redis/`LISTEN-NOTIFY` drop in without changing module or engine logic.
4. **Two JS sandboxes, behind interfaces in `internal/executors`.** Deployed TypeScript agent bundles (`@acentric/agent`) run in `workerd` (`executors.Executor`, `internal/executors/workerd`). `code` mode scripts (`machine: false` actors) run in QuickJS on the engine (`executors.CodeRunner`, `internal/executors/quickjs`): one VM per script with no files, network or imports, deterministic so a script is replayed from its call journal after a restart.

## Enforced Package Dependency DAG

```text
cmd/{acentric-server,acentric-machine}          (CLI flags, OS signals, process entrypoints)
        │
        ▼
internal/runtime                                (composition root: wires modules, engine, server, recovery, loops)
        │
        ├──▶ internal/server                    (HTTP/SSE/WS translation — narrow interfaces ONLY)
        ├──▶ internal/store/{sqlstore,sqlite,postgres}  (SQL persistence implementing module Store interfaces)
        ├──▶ internal/backups                   (SQLite snapshot archive, S3 bucket sync, upgrade backups)
        ├──▶ internal/{blob,bus}                (substrate adapters implementing kit.BlobStore / kit.EventBus)
        ├──▶ internal/engine                    (central actor & durable turn harness — module root contracts ONLY)
        └──▶ internal/{auth,agents,providers,machines,executors,mcp,search,ops}
                      │                         (8 independent vertical modules — zero cross-module imports)
                      ▼
                internal/kit                    (shared domain kernel: errors, Sealer, substrate ports, helpers)
                      │
                      ▼
                internal/protocol               (wire types, error codes, Secret — stdlib ONLY)
```

### Static Rules Enforced by `tools/lint`

- **`internal/protocol`**: leaf contract layer. Go stdlib **only** (no third-party imports, no internal imports).
- **`internal/kit`**: shared kernel. Imports `internal/protocol` + pure Go stdlib only (no `database/sql`, `net/http`, `os/exec`).
- **Independent vertical modules** (`auth`, `agents`, `providers`, `machines`, `executors`, `mcp`, `search`, `ops`): each module (root and subpackages) may import **only** `internal/protocol`, `internal/kit`, and itself — never sibling modules, `internal/engine`, `internal/store`, `internal/blob`, `internal/bus`, `internal/server`, or `internal/runtime`. Domain roots (`auth`, `agents`, `providers`, `machines`, `executors`) also forbid `database/sql`, `net/http`, and `os/exec`; I/O lives in adapter subpackages (`providers/anthropic`, `machines/daemon`, `executors/workerd`, etc.).
- **Substrate adapters** (`internal/blob`, `internal/bus`): import `internal/protocol`, `internal/kit`, and self only.
- **`internal/engine`**: central orchestration engine. Imports pure Go stdlib (no `database/sql`, `net/http`, `os/exec`), `internal/protocol`, `internal/kit`, and **root contract packages** of vertical modules only — never concrete sub-adapters, `internal/store`, or `internal/server`.
- **`internal/store`**: implements module root `Store` interfaces and `engine.Store`. Never imports concrete provider/machine/executor sub-adapters or `internal/server`.
- **`internal/server`**: HTTP/SSE/WS translation layer consuming narrow service interfaces in `server.Deps`. Never imports `internal/store` or concrete module sub-adapters.
- **`internal/runtime`**: the sole internal composition root wiring concrete modules, adapters, engine, and server.
- **`conformance/`** (outside `conformance/harness`): strictly black-box — may import **only** `internal/protocol`, `conformance/harness`, and Go stdlib.
