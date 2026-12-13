# The API

Everything the server does is asked of it over HTTP, at `/v1`, in JSON. This page says how it is
called; [specs/](../../specs/) says what each route takes and answers, clause by clause. There is
no OpenAPI document.

## Calling it

A request carries an API key, `Authorization: Bearer ac_...`, or the owner's session cookie
(`acentric_session`, from `POST /v1/sign-in`). A key has a scope (the whole server, one agent, or
one actor) and what it may do in it; one that may not is answered `403 forbidden`
([Owner and keys](../self-hosting/owner-and-keys.md)).

```sh
curl -sS "$URL/v1/agents" -H "Authorization: Bearer $KEY"
```

Send JSON with `content-type: application/json`. The body limit is 51 MiB for
`POST /v1/actors/{actor}/inputs` and 25 MiB for other JSON requests. Times are
milliseconds since 1970 (`createdAt`), and lengths of time are given in milliseconds too
(`everyMs`) unless a field says otherwise.

## IDs

Each thing has an ID that says what it is:

| Prefix | What             | Prefix | What                  |
| ------ | ---------------- | ------ | --------------------- |
| `agt_` | an agent         | `mch_` | a machine             |
| `dep_` | a deployment     | `sba_` | a sandbox account     |
| `act_` | an actor         | `tpl_` | a sandbox's template  |
| `inp_` | an actor's input | `key_` | an API key            |
| `cmp_` | a compaction     | `ses_` | a session             |
| `acc_` | a model account  | `sin_` | a sign-in to a plan   |
| `aud_` | an audit event   | `usg_` | a model call's usage  |

Where a route takes an agent, it takes its ID or its name (`/v1/agents/hello`).

## Lists

What lists things answers `{ "items": [...], "nextCursor": "..." }`. Ask for the next page with
`?cursor=<nextCursor>`, until `nextCursor` is `null`. `?limit=` is how many to a page, 50 without
it.

## Errors

A request that fails is answered with a status and:

```json
{ "error": { "code": "not_found", "message": "actor not found", "details": {}, "requestId": "..." } }
```

`code` is the one to act on, and does not change between versions as `message` may:

| Status | Codes                                                                                       |
| ------ | ------------------------------------------------------------------------------------------- |
| `400`  | `invalid_request`, `invalid_agent`, `invalid_configuration`, `invalid_input`, `unknown_input`, `unsupported_protocol`, `unsupported_feature` |
| `401`  | `unauthorized`                                                                              |
| `403`  | `forbidden`, `machine_refused`                                                              |
| `404`  | `not_found`                                                                                 |
| `409`  | `conflict`, `name_taken`, `actor_busy`, `actor_archived`, `machine_offline` |
| `413`  | `too_large`                                                                                 |
| `429`  | `rate_limited`, with `Retry-After` in seconds                                               |
| `422`  | `provider_failed`                                                                           |
| `502`  | `sandbox_provider_failed`                                                                   |
| `503`  | `unavailable`                                                                               |
| `500`  | `internal_error`                                                                            |

Each answer has `X-Request-Id`, the `requestId` of a failure's body, which the server's log has
too.

## Talking to an actor

An actor takes the inputs its agent declares, by their name:

```sh
curl -sS "$URL/v1/actors/$ACTOR/inputs" -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{"type": "message", "payload": {"text": "Hello"}, "externalId": "chat-123-msg-1"}'
```

It is answered at once with the input, `"status": "accepted"`, and the actor takes it in its next
turn. An input sent again with the same `externalId` is not taken twice: it is answered
`"duplicate"`. A type the agent does not declare is `400 unknown_input`, and a payload its schema
refuses `400 invalid_input`.

What the actor says is in its conversation, `GET /v1/actors/{actor}/messages`, each entry with
its `seq`, in order (`?after=<seq>`, `?before=<seq>`, `?order=desc`).

### Its events

`GET /v1/actors/{actor}/events` is a stream of server-sent events, of the conversation as it is
written and of the actor's status:

```text
id: 12
event: message
data: {"type":"message","entry":{"seq":12,"role":"assistant","data":{...},"createdAt":...}}

event: status
data: {"type":"status","status":"idle","lastTurn":{"end":"ok","at":...}}
```

- `message` is an entry of the conversation, whole, once it is kept; its `id` is its `seq`.
- `status` is the actor's: `idle`, `working` or `archived`, with how its last turn ended (`ok`,
  `failed`, `interrupted` or `refused`) and how many inputs wait.

A stream started again with `Last-Event-ID` (as browsers do), or `?after=<seq>`, begins after that
entry, so nothing is missed or seen twice.

```sh
curl -sSN "$URL/v1/actors/$ACTOR/events?after=0" -H "Authorization: Bearer $KEY"
```

`POST /v1/actors/{actor}/interrupt` stops the turn it is in, and keeps the inputs that wait and
the tasks that run. `POST .../abort` stops the turn, its tasks and its subagents, and the inputs
that wait are not taken. A turn that failed is run again with `POST .../retry`.

## Routes

| Of what                  | Routes                                                                                     |
| ------------------------ | ------------------------------------------------------------------------------------------ |
| The owner                | `POST /v1/setup`, `/v1/sign-in`, `/v1/sign-out`; `GET /v1/me`, `POST /v1/me/password`; `/v1/sessions` |
| Keys                     | `/v1/keys`                                                                                 |
| Models                   | `/v1/providers`; `/v1/accounts`; `/v1/sign-ins` (to a ChatGPT or Claude plan)              |
| Agents                   | `POST /v1/deployments`; `/v1/agents`, `/v1/agents/{agent}/deployments`, `.../secrets`, `POST .../actors` |
| Actors                   | `/v1/actors`; `/v1/actors/{actor}/inputs`, `messages`, `events`, `tasks`, `mcps`, `env`, `secrets`, `store`, `subagents`, `usage`, `compactions`, `blobs/{digest}`; `POST .../compact`, `interrupt`, `abort`, `retry`, `archive`, `unarchive` |
| Machines                 | `/v1/machines`; `/v1/machines/{machine}/commands`, `files`; `POST .../token`, `enrol`, `start`, `stop`, `upgrade`; `POST /v1/machines/upgrade`; `GET .../connect` (the daemon's) |
| Sandboxes                | `/v1/sandbox-providers`; `/v1/sandbox-accounts`, `.../templates`, `.../sandboxes`; `POST /v1/sandboxes` |
| The server               | `/v1/settings/search`; `/v1/backups`, `/v1/backups/settings`; `/v1/updates`, `/v1/updates/request`; `/v1/usage`, `/v1/usage/calls`; `/v1/stats`; `/v1/audit-events` |
| Without a key            | `GET /health`, `/health/live`, `/v1/health`; `GET /install.sh`; `GET /downloads/machine/{os}/{arch}/acentric-machine` (and `.sha256`) |
