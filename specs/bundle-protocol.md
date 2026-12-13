# Bundle Protocol & `workerd` Isolate Execution

Defines the Protocol v1 contract between the Go runtime (`core.Executor` / `internal/executor/workerd`) and deployed Web-standard ES module agent bundles (`@acentric/agent`).

## Protocol Contract & Defense in Depth

- `[BUND-001]` Bundle Protocol v1 uses `Symbol.for("acentric.bundle")`, `protocol == 1`, exactly five tagged operations (`configuration.validate`, `instructions.make`, `tool.execute`, `input.handle`, `subagent.create`), grouped `BundleContext` (never carrying `machine.env`), and structured `CallOutcome` (`ok` / `invalid` / `error`).
- `[BUND-002]` Engine-side `core.GuardedHost` enforces closed secret declarations and machine bounds as defense in depth: any `host.secret(name)` call for a name outside the deployment's declared `definition.secrets` is rejected by the engine even if requested by a tampered bundle, and any `host.file(...)` call when `context.machine == null` is rejected.

## `workerd` Isolate Execution & Cancellation

- `[BUND-003]` `internal/executor/workerd` supervises a `workerd` process on loopback (`--experimental --control-fd=3`) with embedded `host.js`/`shim.js`, per-process random WebSocket auth token, `no_nodejs_compat`, 256 KiB message chunking with a 51 MiB reassembled result limit for inline media and JSON framing, streamed transfer for large inputs and audio or video results that can exceed the isolate RPC limit, and deployment-hash code caching (`needCode` transparent retry).
- `[BUND-004]` Real `AbortSignal` cancellation: cancelling the Go `context.Context` of an in-flight `Executor.Call` sends `{ t: "cancel", id }` over the WebSocket, resolving `CallHost.cancelled()` inside `workerd` so `ctx.signal` aborts immediately (aborting active `fetch()` / async work) and rejecting in-flight `secret`/`file` RPCs with `AbortError`.
- `[BUND-005]` Chunked machine file I/O (`host.file`, up to 8 MiB `BUNDLE_FILE_PART` per chunk) proxies `ctx.machine.read`, `ctx.machine.readText`, and `ctx.machine.write` across the `workerd` boundary cleanly without exposing host filesystem access to the isolate.
- `[BUND-006]` Health & resilience: the `workerd` supervisor supports `ping`/`pong` health checks and cleanly recovers by spawning a fresh `workerd` process if the isolate process dies unexpectedly.
