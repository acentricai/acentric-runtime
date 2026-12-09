# Sandboxes

A sandbox is a machine the server makes itself, where a person would otherwise add one of their
own. Once it is made it is like any other machine: its program connects to the server, actors
are created on it, and commands go to it. What a machine is for an agent is in
[Machines](../guides/machines.md).

## Boat

The server makes sandboxes at [Boat](https://boat.dev). It needs no setting of its own:
`GET /v1/sandbox-providers` lists it, with the sizes it has. A sandbox is made in `default`
unless it asks for another by its name.

| Size      | CPUs | Memory |
| --------- | ---- | ------ |
| `small`   | 2    | 4 GB   |
| `default` | 4    | 8 GB   |
| `large`   | 8    | 16 GB  |
| `xlarge`  | 16   | 32 GB  |

## An account, then a sandbox

The owner, or a key with `machines:manage`, adds an account at Boat with its API key. The key is
checked with Boat and kept sealed.

```sh
curl -sS "$URL/v1/sandbox-accounts" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"provider": "boat", "name": "main", "apiKey": "..."}'
curl -sS "$URL/v1/sandboxes" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"account": "sba_...", "size": "small", "agents": ["coder"]}'
```

A sandbox is for the agents it is made for, as a machine is. It is named `sandbox-<8 hex>`
without `name`, and the call waits for its program to connect (`wait`, 60 seconds without it).

- **The base template.** When an account is added, the server builds its base template, `base`:
  Boat's own image with the machine program in it, which takes a few minutes. A sandbox made
  without a template is made from it; while it is being built, making one is refused
  (`409 conflict`), and one that failed or was deleted is built again first.
- **Idle time.** A sandbox sleeps when nothing has run on it for its idle time (an hour without
  `idleTimeoutSeconds`, from a minute to 30 days), and its disk is kept. The next command starts
  it again and waits for its program. `POST /v1/machines/{machine}/stop` and `start` do it by
  hand.
- **Templates of your own.** An account can have templates: a shell script, run in a builder
  sandbox, whose result is saved as a snapshot
  (`POST /v1/sandbox-accounts/{account}/templates`). A sandbox made with `template` starts from
  it, with your tools already installed. `.../templates/{template}/rebuild` builds one again, with
  the server's own machine program, which is how sandboxes take a new version of it. Templates
  need a server that hands out the machine program (`ACENTRIC_DOWNLOADS`, which the image sets).

An account with sandboxes or templates of its own is not removed until they are.
