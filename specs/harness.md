# Harness & Actor Turn Engine

Defines the durable actor turn loop, crash recovery, lifecycle controls (`interrupt`, `abort`, `retry`, `compact`), minimal conditional scaffold, built-in tools (`code`, `schedule`, `stop`, `spawn_agent`, `message_agent`, fallback `web_search`), MCP integration, compaction overlays, and cross-provider history projection.
*(Machine-enabled `bash` mode and `tools` CLI are added in Milestone 6 alongside `specs/machines.md`.)*

## 1. Turn Loop, Auto-Upgrade, Tools & Crash Recovery

- `[HAR-001]` Sending a non-quiet external input wakes an `idle` actor automatically. Before draining the mailbox, an unpinned actor attempts to upgrade to its agent's newer `activeDeployment` (re-validating stored `configuration` and re-evaluating dynamic `instructions`; on validation failure it stays on its current deployment and records `behind: { deployment, reason }`). Inputs arrive wrapped in `<input type="..." at="...">...</input>`, drive the Model → Tools → Model loop until no tool calls remain, and return the actor to `idle` with `lastTurn.end == "ok"`.
- `[HAR-002]` Tool execution: direct agent tools execute via `core.Executor.Call` (`tool.execute`) with `actor ?? agent` secret resolution; `spawn_agent` runs first (`first: true`) so a parallel `message_agent` in the same model answer can target the newly created child; tool results are appended in call order together with any new mailbox inputs that arrived mid-step.
- `[HAR-003]` Retries & `POST /v1/actors/{actor}/retry`: retryable provider failures (`rate_limit`, `overloaded`, `network`) retry with backoff; exhausted or non-retryable failures end the turn with `lastTurn.end == "failed"` and return the actor to `idle`. `POST /v1/actors/{actor}/retry` re-runs a failed turn (`409 conflict` if `lastTurn.end != "failed"`, `409 actor_busy` if working, `409 actor_archived` if archived).
- `[HAR-004]` Crash & restart recovery: every owed tool call is persisted in storage *before* execution and cleared once its `tool_result` is appended. On restart recovery, unfinished `retrySafe: true` tool calls are re-executed automatically, while unfinished `retrySafe: false` tool calls are never re-run and receive an explicit cut-off error `tool_result` before resuming the turn.
- `[HAR-005]` Lifecycle `interrupt` & `abort`: `POST /v1/actors/{actor}/interrupt` cancels the active turn cleanly (`lastTurn.end == "interrupted"`) while preserving pending mailbox and running tasks; `POST /v1/actors/{actor}/abort` stops the active turn, stops all running tasks and direct subagents, and marks waiting mailbox inputs `quiet`, returning `{ actor, interrupted, tasks, agents }`.

## 2. Scaffold & Subagents

- `[HAR-006]` Minimal conditional & cache-stable scaffold: prepended before the agent's own `instructions`. Includes Base actor framing and `<notice>` rules, and conditionally includes only sections matching the actor's capabilities (Tasks, `code` mode, `bash` mode, Subagents, Spawned role). Never embeds timestamps, live task lists, or mutable MCP server lists.
- `[HAR-007]` Subagent tree (`spawn_agent` & `message_agent`): `spawn_agent` invokes `subagent.create`, inherits parent `accounts` (and optionally `inheritMcps` without exposing sealed headers to isolate JS), and creates an idle child actor. `message_agent` sends `<message from="parent">` to a named child (waking it) and child `message_agent(to: "parent")` delivers `<notice from="<childName>">` to the parent (waking it). Sibling-to-sibling messaging is rejected.

## 3. `code` Mode, `schedule`, MCP & Fallback `web_search`

- `[HAR-008]` `code` mode (`machine: false`): offered iff `agent.machine == false` and (agent has any `codemode: true` tool or `agent.mcp == true`) with a static tool description from turn 1. Executes isolated JS via `core.CodeRunner` with `tools.*`, `listServers()`, `searchTools()`, `describeTool()`, `resultOf()`, `logsOf()`, and durable per-actor `store` (`get`/`set`/`delete`/`list`, 10 MiB cap), recorded as task `s1`, `s2`, ….
- `[HAR-009]` `schedule` & `stop`: creates task `t1`, `t2`, … supporting `note` or `code` action and `in` (seconds), `at` (ISO-8601), or 5-field `cron` (`expression`, `tz`, `maxRuns`) triggers. Tasks are inspectable via `GET /v1/actors/{actor}/tasks` and `GET /v1/actors/{actor}/tasks/{task}`, and cancellable via `stop({ id })` or `POST /v1/actors/{actor}/tasks/{task}/stop`.
- `[HAR-010]` Scheduled `code` wake/quiet/error contract: returning `null`, `undefined`, or `false` stays quiet (no LLM turn); returning any truthy value wakes the actor with `<notice>`; one-shot errors wake immediately while recurring `cron` tolerates up to 3 consecutive errors before stopping and waking with error; reaching `maxRuns` quietly wakes once with a completion notice.
- `[HAR-011]` Live MCP integration: attached actor MCP servers are discovered and invoked on the engine side using sealed static headers (`tools.mcp__<server>__<tool>`). Adding, updating, or removing an actor MCP appends a `quiet` `<notice>` that never wakes an idle actor.
- `[HAR-012]` Fallback `web_search`: when `agent.webSearch == true` and the actor's provider has `capabilities.webSearch == false`, the harness offers built-in `web_search` backed by the server's configured fallback search provider (`/v1/settings/search`).

## 4. Compaction & Cross-Provider Projection

- `[HAR-013]` Non-destructive compaction: `POST /v1/actors/{actor}/compact` (between turns only; `409 actor_busy` while working) summarizes history into an overlay persisted in `GET /v1/actors/{actor}/compactions` (`atSeq`, `kind`, `replacement`, `keepFromSeq`) without deleting raw messages, projects `[...replacement, ...entries >= keepFromSeq]` to future model calls, and appends a post-compaction `<notice>` summarizing live tasks, subagents, attached MCPs, and `store` keys.
- `[HAR-014]` Cross-provider projection: switching an actor's provider between turns projects prior foreign assistant messages via `source.Read()` → `target.Encode()` (stripping foreign reasoning while preserving text and tool calls) before calling the new provider.

## 5. Machine-Enabled Actors (`machine: true`, `bash`-only)

- `[HAR-015]` `machine: true` actors are offered `bash` (`{ command, cwd?, wait?, timeout? }`) and **never** `code` or engine `store` KV. Commands run on the actor's machine with sealed `machine.env`, persistent `$ACTOR_DIR`, `show` image capture (persisted as actor-linked blobs), and `tools` CLI (when codemode tools or `mcp: true`), recorded as task `b1`, `b2`, ….
- `[HAR-016]` Scheduled `bash` checks (`schedule({ bash, in | at | cron })`): exit `0` with empty stdout stays quiet (no LLM wake); exit `0` with non-empty stdout wakes the actor with `<notice>`; non-zero exit wakes immediately for one-shot and tolerates up to 3 consecutive failures on `cron` before stopping and waking with error.
- `[HAR-017]` `tools` CLI invocations inside `bash` (`tools servers`, `tools search`, `tools describe`, `tools call`) execute agent tools (in `workerd` with `actor ?? agent` secrets) and attached HTTP MCP tools (with sealed headers) on the engine over the multiplexed daemon WebSocket without exposing secrets to bash env.
