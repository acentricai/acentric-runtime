# Acentric Runtime Specifications

`specs/` is the **single source of truth** for Acentric's external contracts, runtime guarantees, and operational behavior.

## Clause IDs & Traceability

Every testable requirement carries a stable, unique clause ID at the start of a heading or bullet:

```markdown
- `[PROTO-001]` `GET /v1/health` returns `200 OK` with `{ "ok": true, "version", "channel" }`.
```

Rules enforced by `tools/lint`:
- Clause IDs follow `[AREA-NNN]` (2–8 uppercase letters + 3 digits) and must be globally unique across `specs/`.
- Conformance tests in `conformance/` bind to clauses with `harness.Spec(t, "PROTO-001")`.
- Unknown or removed clause IDs in `conformance/` fail CI immediately.
- `Mode: refactor` PRs cannot edit `specs/` or `conformance/`.

## Migration Order

Specs are migrated one vertical slice at a time from design drafts into structured, verified clauses here:

| Spec | Prefix | Scope | Status |
| --- | --- | --- | --- |
| [protocol.md](./protocol.md) | `PROTO` | Wire envelope, errors, health, secret redaction invariant | Active |
| [server.md](./server.md) | `SRV` | Single-owner auth, 3-scope API keys, secret sealing, search, usage, stats, audit, backups, updates | Active |
| [providers.md](./providers.md) | `PROV` | Model providers, accounts, unified sign-ins, runtime contract | Active |
| [agent-sdk.md](./agent-sdk.md) | `SDK` | `@acentric/agent` TypeScript authoring SDK | Active |
| [bundle-protocol.md](./bundle-protocol.md) | `BUND` | Engine ↔ `workerd` isolate contract | Active |
| [actors.md](./actors.md) | `ACT` | Agents, deployments, actors, sealed sub-resources, inputs, SSE | Active |
| [harness.md](./harness.md) | `HAR` | Turn loop, crash recovery, `code` / `bash` compute modes, `schedule`, subagents, compaction | Active |
| [machines.md](./machines.md) | `MACH` | Machines, Go daemon (`show`, `$ACTOR_DIR`, `tools` CLI), sandboxes, templates | Active |
| [client-and-cli.md](./client-and-cli.md) | `CLI` | `@acentric/client` TypeScript SDK and `acentric` Go CLI | Active |
