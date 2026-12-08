# The owner and API keys

Two kinds of caller reach the server. The **owner** signs in with an email and a password, and
may do everything. **API keys** are for programs and CI, and have a scope and permissions.

## The owner

A server has one owner. While it has none, it writes a setup token to its log, a new one each
time it starts without one:

```sh
curl -sS "$URL/v1/setup" -H 'content-type: application/json' \
  -d '{"token": "setup_...", "email": "you@example.com", "password": "at least 8 characters"}'
```

That makes the owner, and answers with a session, as a cookie (`acentric_session`). Once there
is an owner, `/v1/setup` is refused.

- `POST /v1/sign-in` (`{ email, password }`) signs in, and `POST /v1/sign-out` out. Failed
  sign-ins are slowed down.
- `POST /v1/me/password` (`{ currentPassword, newPassword }`) changes the password, and signs out
  every other session.
- `GET /v1/sessions` lists the owner's sessions, and `DELETE /v1/sessions/{session}` ends one.

## API keys

On its first start with no key, the server makes one that may do everything, and writes it to
`first-admin-key` in its data (not to its log). Copy it, and remove the file. To choose it
yourself, set `ACENTRIC_ADMIN_KEY`, of 24 characters or more. Other keys are made with
`POST /v1/keys`, by the owner or a key that may make keys. A key's token (`ac_...`) is answered
once, when it is made, and only its hash is kept.

```sh
curl -sS "$URL/v1/keys" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"name": "ci", "scope": {"kind": "agent", "agent": "agt_..."}, "permissions": ["agents:deploy"]}'
```

A key has a **scope**, which is what it reaches, and **permissions**, which are what it may do
there. Without `permissions`, it has every one its scope may hold.

| Scope    | Reaches                                   | May hold                                                                                         |
| -------- | ----------------------------------------- | ------------------------------------------------------------------------------------------------ |
| `engine` | Everything.                               | `agents:read`, `agents:deploy`, `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `machines:manage`, `machines:run`, `accounts:manage`, `usage:read`, `keys:manage`, `audit:read`, `ops:manage`. |
| `agent`  | One agent and its actors.                 | `agents:read`, `agents:deploy`, `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `usage:read`. |
| `actor`  | One actor, and its subagents.             | `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `usage:read`.      |

`ops:manage` is for backups, updates, search settings and the server's stats. Give each program
the narrowest key that works: CI an `agent` key with `agents:deploy`, a chat front end an `actor`
key per conversation. A key can expire (`expiresAt`, in milliseconds since 1970), and
`DELETE /v1/keys/{key}` revokes one at once.

A key is sent as `Authorization: Bearer <key>`. `GET /v1/me` says who is calling: the owner, or
a key with its scope and permissions.

## The audit log

What the owner and keys change is recorded: deploys, secrets, accounts, keys, machines, backups,
updates and the rest, with who did it and never a secret's value. `GET /v1/audit-events` lists
it, newest first. It is added to and never changed. How long it is kept is in [data](data.md).
