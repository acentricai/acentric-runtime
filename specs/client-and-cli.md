# Client SDK (`@acentric/client`) & CLI (`acentric`)

Defines the zero-dependency Web-standard TypeScript client SDK (`@acentric/client`) and the standalone Go `acentric` CLI binary, both thin consumers of the `/v1` HTTP/SSE contract.

## 1. `@acentric/client` TypeScript SDK

- `[CLI-001]` Core client & errors: `createClient({ baseUrl, token?, fetch? })` sends `Authorization: Bearer <token>`, covers all `/v1` resource namespaces (`providers`, `accounts`, `signIns`, `sandboxProviders`, `sandboxAccounts`, `sandboxes`, `machines`, `agents`, `actors`, `usage`, `stats`, `keys`, `settings`, `backups`, `audit`, `updates`), exposes a low-level `call(routeId, input?)` escape hatch, and rejects every non-2xx response with `ApiError` (`code`, `status`, `message`, `details`).
- `[CLI-002]` Typed agent handle: `acentric.agent<typeof myAgent>(name)` returns a compile-time typed handle (`createActor`, `send`, `listActors`, `get`, `activate`, `delete`, `deployments`, `secrets`) derived from `@acentric/agent` types via `import type` with zero runtime coupling to the agent implementation.
- `[CLI-003]` SSE event stream & binary transfers: `acentric.actors.events(actorId, { after?, signal? })` yields `ActorEvent` (`message` | `status`) items from `GET /v1/actors/{actor}/events`, ignores SSE keepalive comments (`: ...`), resumes from `after`, and terminates cleanly without throwing when `AbortSignal` aborts. `actors.blob()` and `machines.files.read()`/`write()` handle raw `Uint8Array` payloads cleanly.

## 2. `acentric` Go CLI

- `[CLI-004]` Auth & global flags: `acentric login --url <url> --token <key>` persists credentials locally (`0600`) and `acentric whoami` prints the active principal (`GET /v1/me`). Global flags `--server`, `--token`, `--config`, `--json`, and env overrides (`ACENTRIC_SERVER`, `ACENTRIC_TOKEN`) apply across all commands and exit non-zero with structured errors on API failures.
- `[CLI-005]` Project scaffolding & deployment: `acentric init [dir]` creates `acentric.json`, `package.json`, `tsconfig.json`, and a starter agent file; `acentric add <name>` adds a new agent file and updates `acentric.json`; `acentric deploy [agent...] [--dry-run] [--no-activate]` bundles agent files (rejecting Node built-in imports), uploads via `POST /v1/deployments`, and reports deployed versions and `unsetSecrets`.
- `[CLI-006]` Providers, accounts, machines & sandboxes: CLI supports `providers list`, `accounts list|add|default|remove`, `machines add|list|get|exec|read|write|upgrade|remove`, and `sandboxes providers|accounts|templates|create|start|stop` with both human-readable and `--json` output.
- `[CLI-007]` Agents, actors & live SSE follow: CLI supports `agents list|get|activate|delete|secrets`, `actors create|list|get|update|send [--follow]|follow [--after]|messages|tasks|store|secrets|mcps|env|interrupt|abort|retry|compact|archive|unarchive|delete`, streaming whole-message SSE events cleanly on `follow` / `send --follow`.
- `[CLI-008]` Usage, stats, keys & ops: CLI supports `usage`, `stats`, `keys list|create|revoke`, `settings search get|set|delete`, `backups list|create|settings`, `audit list`, and `updates status|apply|cancel`.
