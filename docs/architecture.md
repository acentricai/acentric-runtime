# Architecture

## Core Design Goals

1. **Fast static verification over brittle mocks.** Architectural boundaries are enforced by `tools/lint` at AST level in <1s; behavior is verified through black-box `conformance/` suites against the real HTTP/SSE server and in-memory storage.
2. **Single-binary simplicity, multi-node ready.** Default deployment is one `acentric-server` binary + SQLite + local disk blobs. Scaling seams (`Store`, `BlobStore`, `EventBus`, `ActorLease`, `Machines`) stay behind interfaces in `internal/core` so Postgres, S3/R2, and Redis/`LISTEN-NOTIFY` drop in without changing engine logic.
3. **One JS isolate engine (`workerd`).** Both deployed TypeScript agent bundles (`@acentric/agent`) and `code` mode scripts (`machine: false` actors, with outbound network disabled) execute inside `workerd`, behind interfaces in `internal/core`.

## Enforced Package Dependency DAG

```text
cmd/{acentric-server,acentric-machine,acentric}   (wiring & CLI entrypoints)
        │
        ├──▶ internal/server                      (HTTP/SSE/WS <-> core)
        ├──▶ internal/{store,blob,bus,provider,machine,executor}  (concrete adapters)
        │            │
        ▼            ▼
        internal/core                             (domain engine & harness — interfaces ONLY)
              │
              ▼
        internal/protocol                         (wire types, error codes, Secret — stdlib ONLY)
```

`conformance/` tests (outside `conformance/harness`) may import **only** `internal/protocol`, `conformance/harness`, and stdlib. This guarantees tests never couple to internal implementations.
