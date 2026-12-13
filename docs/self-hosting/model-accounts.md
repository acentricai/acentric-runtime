# Model accounts

The server calls a provider's models with a **model account**: a provider's API key, or a plan
someone signed in to. It keeps each one sealed with `ACENTRIC_SECRET_KEY`, and never gives a key
back. No provider key is read from the environment.

## Providers

| Provider  | ID          | An account is                                                                     |
| --------- | ----------- | --------------------------------------------------------------------------------- |
| Anthropic | `anthropic` | An API key.                                                                       |
| OpenAI    | `openai`    | An API key.                                                                       |
| Fireworks | `fireworks` | An API key.                                                                       |
| ChatGPT   | `chatgpt`   | A ChatGPT plan, signed in. Off unless the server is started with `ACENTRIC_CHATGPT=on`. |
| Claude    | `claude`    | A Claude plan, signed in with Claude Code. Off unless `ACENTRIC_CLAUDE=on`.        |

`GET /v1/providers` lists the providers a server has, the models each is known to serve with
their prices, and the model each defaults to. ChatGPT and Claude plans are for a server on
SQLite, and are refused on Postgres.

## Adding one

```sh
curl -sS "$URL/v1/accounts" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"provider": "anthropic", "name": "main", "apiKey": "sk-ant-..."}'
```

The key is checked with the provider before it is kept: a key it refuses is
`422 provider_failed`. The first account of a provider is its default, and `"default": true`
makes another the default. `baseUrl` sends the calls to another endpoint, for a provider that
allows one. `GET /v1/accounts` lists them, never their keys. Adding and removing accounts is the
owner's, or a key's with `accounts:manage`.

**A plan** has no key: `POST /v1/sign-ins` (`{ provider, name }`) starts a sign-in, and answers
with a link to open (and for ChatGPT, where to paste the address it lands on; for Claude, the
code it shows); `POST /v1/sign-ins/{signIn}/complete` finishes it, and makes the account. The
server renews a plan's token itself. A sign-in started again for an account
(`POST /v1/sign-ins` with `{ account }`) signs it in again.

**ChatGPT** uses a stable, nonsecret UUID in `chatgpt-host-id` in the server data directory.
Preserve the file when restarting the same installation. A separate host needs its own ID.
To see the supported models listed for one signed-in account, call
`GET /v1/providers/chatgpt?account=acc_...` with account management permission.

**Claude**'s calls are made by the Claude Agent SDK, which the server installs from npm on the
first start that has it, and nothing of it otherwise. Each actor in a turn has a Claude Code
process of a few hundred megabytes, so size the machine for it: see
[settings](settings.md#claude) and [limits](limits.md).

## Which account an actor uses

An agent declares the providers it may run on. Each actor chooses its provider when it is
created, and has a map of accounts by provider (`accounts`, at most one each), falling back to
each provider's default. Subagents take their parent's map, so every level of a tree shares the
same accounts.

An actor's accounts can be changed at any time, between turns or in one, with
`PATCH /v1/actors/{actor}` and `{ "accounts": { "<provider>": "<account id>" | null } }`. Between
turns, an actor can also be moved to another provider its agent declares
(`{ "model": { "provider": ..., "id": ... } }`): what it said before is sent to the new provider
in its own form, without changing what is stored.

An account that an actor that is not archived uses cannot be removed.

## Usage

Every call of a model is recorded: what it used, what it cost and how long it took.

- `GET /v1/usage` adds it up by agent, actor, the root of a subagent tree, account, provider,
  model, day or hour (in a time zone you give), failure, kind or version, and each of those by
  another.
- `GET /v1/usage/calls` lists the calls.
- `GET /v1/actors/{actor}/usage` is one actor's.

How long the records are kept is in [data](data.md).
