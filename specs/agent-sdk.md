# Agent Authoring SDK (`@acentric/agent`)

Defines the zero-dependency TypeScript authoring SDK (`sdk/agent`) that developers use to author agents (`export default new Agent({ ... })`) deployed as Web-standard ES modules into `workerd` isolates.

## Structural Validation & Description

- `[SDK-001]` `new Agent(options)` attaches a `BundleEntry` under `Symbol.for("acentric.bundle")` with `protocol == 1`. `describe()` validates structural rules and throws `InvalidAgent` on violations: empty or duplicate `providers`, missing `instructions`, invalid secret names (`^[A-Za-z_][A-Za-z0-9_]{0,127}$`), invalid or reserved tool names (`bash`, `code`, `stop`, `spawn_agent`, `message_agent`, `schedule`, `web_search`), non-object tool schemas, invalid or reserved input names (`notice`, `agent`), missing tool/subagent descriptions, and a subagent with no `create`, which gives the child its model.
- `[SDK-002]` `describe()` returns an explicit `AgentDefinition` with `providers` (including per-model `compaction`), boolean capability flags (`machine`, `webSearch`, `mcp`), `instructions` (`{ kind: "static", text }` or `{ kind: "dynamic" }`), `configuration`, `secrets`, `tools` (including `retrySafe`, `codemode`, and JSON `schema`), `inputs`, and `subagents` (defaulting `agent` to the map key alias).

## Operation Execution

- `[SDK-003]` `configuration.validate`: when no `configuration` schema is declared, accepts only `null` and returns `{ ok: true, value: null }`; when declared, validates `value` (or `{}` when `null` is passed) via Standard Schema, enforces that output is a JSON-safe plain object (`JsonObject`, rejecting `Date`/`Map`/`Set`/non-objects), and returns `{ ok: true, value }` or `{ ok: false, kind: "invalid", issues }`.
- `[SDK-004]` `instructions.make`: runs the agent's synchronous `instructions(ctx)` with `InstructionsContext` (containing `agent`, `actor`, `model`, `configuration`, and metadata-only `machine`, with no `secrets`, `signal`, or machine file methods), returning `{ ok: true, value: string }` and failing as `{ ok: false, kind: "error" }` if the function returns a Promise or non-string.
- `[SDK-005]` `tool.execute`, `input.handle`, and `subagent.create`: validate inputs via Standard Schema (`kind: "invalid"` on failure), supply runtime `Context` (with `ctx.secrets.get`, `ctx.machine` file I/O when `machine: true`, and `ctx.signal`), enforce the closed declared `secrets` list at runtime (rejecting undeclared secret names and throwing `SecretNotSet` when unset), and validate returned `Content` / `SpawnedActor` (a `SpawnedActor` with no `model.provider` and `model.id` is an error).
- `[SDK-006]` Helper `tool(definition)` and type extractors (`ConfigurationOf<A>`, `InputsOf<A>`, `CreateActorOf<A>`) preserve strict TypeScript inference with zero runtime coupling to external schema libraries (Standard Schema v1 compatible).
