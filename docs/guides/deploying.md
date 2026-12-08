# Deploying, and versions of an agent

## Deploy

An agent is bundled into one ES module ([Writing an agent](writing-an-agent.md#the-project)) and
sent to the engine under its name:

```sh
npx esbuild agents/support.ts --bundle --format=esm --platform=neutral --outfile=dist/support.js
jq -n --rawfile code dist/support.js '{agent: "support", manifest: {protocol: 1}, code: $code}' |
  curl -sS "$URL/v1/deployments" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' -d @-
```

The first deploy of a name makes the agent. A name is lowercase letters, digits, `-` and `_`.
The engine runs the bundle to read what the agent is (`new Agent` checks it), and refuses one
that is not an agent of the bundle protocol it runs (`manifest.protocol`, `1`).

- Code that differs from the agent's newest makes a new **deployment**, its next version: v1,
  v2, and so on. A deployment never changes. The answer is `201`, with `created: true`.
- Code that is the same as the newest makes nothing: `200`, with `created: false`.
- `unsetSecrets` lists the secrets the code reads that are not set yet.

`GET /v1/agents/{agent}/deployments` lists them, and `.../deployments/{deployment}/code` gives
one's code back.

## The active version, and following it

One deployment of each agent is **active**. A deploy makes its deployment the active one, unless
it is sent with `"activate": false`.

- A new actor is created on the active version, and **follows** it: when the active version
  changes, the actor moves to it at the start of its next turn. A turn under way finishes on the
  version it started on.
- An actor created with a `version` is **pinned** to it, and stays there until it is moved.

When an actor moves, its configuration is checked by the new version's schema, and its
instructions are made again by the new version's `instructions`. An actor whose configuration
does not fit the new schema stays on the version it has, and says why it is `behind`. Update its
configuration, or give the new schema a default, and it moves at its next turn. An input is
taken when the version the actor is on declares it.

## Rolling back

Make an earlier version the active one again:

```sh
curl -sS -X PATCH "$URL/v1/agents/support" -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' -d '{"activeVersion": 3}'
```

Every actor that follows the agent moves back to it at its next turn.

## Pinning an actor

```sh
POST  /v1/agents/{agent}/actors   { "version": 3, ... }      # created on v3, and pinned
PATCH /v1/actors/{actor}          { "version": 4 }           # moved to v4, and pinned
PATCH /v1/actors/{actor}          { "version": "active" }    # following the active one again
```

An actor is moved between turns only. To try a version on a few actors first, deploy it without
making it active, move those actors to it, and make it active when it is right.

## From CI

Give CI a key of its own, with `agents:deploy` and no more, scoped to the agent once it exists
([The owner and API keys](../self-hosting/owner-and-keys.md)), and have it bundle and send the
agent as above:

```yaml
- run: |
    npm ci
    npx esbuild agents/support.ts --bundle --format=esm --platform=neutral --outfile=dist/support.js
    jq -n --rawfile code dist/support.js '{agent: "support", manifest: {protocol: 1}, code: $code}' |
      curl -fsS https://engine.example.com/v1/deployments \
        -H "Authorization: Bearer $ENGINE_API_KEY" -H 'content-type: application/json' -d @-
  env:
    ENGINE_API_KEY: ${{ secrets.ENGINE_API_KEY }}
```

## When the server is upgraded

What was deployed keeps running: a new version that changes the bundle protocol says so in its
notes ([CHANGELOG.md](../../CHANGELOG.md)), and what to do. See
[versions](../self-hosting/versions.md).
