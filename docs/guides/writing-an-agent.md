# Writing an agent

An agent is a TypeScript module whose default export is an `Agent`. Everything about how it
behaves is in that one object: what the model is told, which tools it has, what it can be sent,
and what each actor of it is created with.

```ts
import { Agent, tool } from '@acentric/agent';
import { z } from 'zod';

export default new Agent({
  providers: [{ id: 'anthropic' }, { id: 'openai' }],
  configuration: z.object({ shop: z.string() }),
  instructions: ({ configuration }) => `You answer customers of ${configuration.shop}.`,
  inputs: {
    message: { schema: z.object({ text: z.string() }), handler: ({ text }) => text },
  },
  tools: {
    lookup_order: tool({
      description: 'Finds an order by its ID.',
      schema: z.object({ id: z.string() }),
      execute: ({ id }) => `Order ${id} was shipped on Monday.`,
    }),
  },
});
```

## The project

`@acentric/agent` is `sdk/agent` in this repository: one module and its types, with no
dependencies. Install it from a checkout of the version your server runs
(`npm install <checkout>/sdk/agent`), or copy its `index.js` and `index.d.ts` into your project.

An agent is bundled into one ES module, which runs in an isolate of `workerd`, not in Node: the
SDK and every package it imports go in the bundle.

```sh
npx esbuild agents/support.ts --bundle --format=esm --platform=neutral --outfile=dist/support.js
```

It can use what every JavaScript runtime has, such as `fetch`, and any package that does not
need Node. `npx tsc --noEmit` checks the types. [Deploying](deploying.md) sends the bundle.

## What an agent is made of

| Option          | What it is                                                                                                 |
| --------------- | ---------------------------------------------------------------------------------------------------------- |
| `providers`     | The providers it may run on, each `{ id }` (`anthropic`, `openai`, `fireworks`, `chatgpt`, `claude`), with when to compact per model. |
| `instructions`  | What the model is told: text, or a function of what the actor was created with.                            |
| `configuration` | The schema of what each actor is created with.                                                             |
| `inputs`        | What it can be sent, each with a schema and a handler. It takes nothing else, not even `message`.          |
| `tools`         | Its own tools, by name. See [Tools and MCP](tools-and-mcp.md).                                             |
| `machine`       | `true` when every actor works on a machine. See [Machines](machines.md).                                   |
| `mcp`           | `true` when its actors may be given MCP servers. See [Tools and MCP](tools-and-mcp.md).                    |
| `subagents`     | Other agents its actors may spawn. See [Subagents](subagents.md).                                          |
| `webSearch`     | `true` for web search: the provider's own, or the server's fallback search for a provider without one.     |
| `secrets`       | The names of the secrets its code reads. It reads no other, and a deploy says which are not set.           |

Only `providers` and `instructions` are required. `new Agent` checks the rest as it is made,
and throws `InvalidAgent` for what is wrong: a tool whose schema is not an object, one
without a description, a name of the
engine's own (`bash`, `code`, `stop`, `spawn_agent`, `message_agent`, `schedule`, `web_search`
for tools; `notice` and `agent` for inputs), a secret's name that is not a name.

## Instructions

Text is the same for every actor. A function makes them for each actor, from its agent, its
name, its model, its configuration and its machine:

```ts
instructions: ({ configuration, machine }) =>
  `You review changes to ${configuration.repo}, checked out at ${machine.cwd}.`,
```

The function runs when the actor is created, and again when its name, model or configuration is
changed, or it moves to another version of the agent. Keep it pure and synchronous: no time, no
randomness, nothing from outside. It is given no secrets.

The engine puts its own instructions before yours: how its tools, tasks and notices work. Yours
are about the job.

## Configuration

`configuration` is a schema of any library that implements
[Standard Schema](https://standardschema.dev), such as Zod, Valibot or ArkType. What an actor is
created with is checked against it, and what it returns, a JSON object, is given to the
instructions function and to every tool:

```ts
configuration: z.object({
  shop: z.string(),
  tone: z.enum(['formal', 'friendly']).default('friendly'),
}),
```

```sh
curl -sS "$URL/v1/agents/support/actors" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"name": "acme", "model": {"provider": "anthropic", "id": "claude-opus-5-5", "reasoning": "medium"},
       "configuration": {"shop": "Acme"}}'
```

A configuration the schema refuses is answered `400 invalid_configuration`, with what was wrong.
Without `configuration`, an actor takes none.

## Inputs

An agent takes the inputs it declares, each with a schema and a handler that turns it into what
the model reads:

```ts
inputs: {
  message: {
    schema: z.object({ text: z.string() }),
    handler: ({ text }) => text,
  },
  ticket: {
    schema: z.object({ from: z.string(), subject: z.string(), body: z.string() }),
    handler: (ticket) => `A ticket from ${ticket.from}: ${ticket.subject}\n\n${ticket.body}`,
  },
},
```

```sh
curl -sS "$URL/v1/actors/$ACTOR/inputs" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"type": "ticket", "payload": {"from": "sam@example.com", "subject": "Late order", "body": "Where is it?"}}'
```

A type the actor's version does not declare is answered `400 unknown_input`. This is how another
system feeds an agent: send structured data, and let the agent decide how the model sees it. A
handler may return text or parts (images, files, recordings). The model reads it as
`<input type="ticket" at="...">...</input>`.

### Send a recording

For an actor using `openai` and `gpt-6.3-astra`, return an audio part from an input handler
or a tool. For example, add this input to the agent's `inputs` object and pass the MP3
bytes as plain base64 in `payload.data`.

```ts
voicemail: {
  schema: z.object({ data: z.string() }),
  handler: ({ data }) => [
    { type: 'text', text: 'What did the caller request?' },
    { type: 'audio', filename: 'message.mp3',
      source: { type: 'base64', mediaType: 'audio/mpeg', data } },
  ],
},
```

WAV, MP3, M4A, WebM and Ogg use `audio/wav`, `audio/mpeg`, `audio/mp4`, `audio/webm`
and `audio/ogg` respectively. For raw PCM, use `mediaType: 'audio/pcm'` and set
`sampleRate` in the source to the rate in Hz (8,000 to 48,000). Samples must be mono
signed 16-bit little-endian. To reuse an actor's own recording, use a source like
`{ type: 'blob', digest, size, mediaType: 'audio/mpeg' }`. URLs and provider file IDs
are unsupported.

Keep each recording within 20 minutes and 50 MiB including the data URL prefix and
base64 encoding. The [OpenAI audio limit](https://developers.openai.com/api/docs/guides/audio-understanding)
is 64 MiB after decoding across the whole request, including earlier recordings and tool
results. If you hit this limit, start a new actor with fewer or shorter clips.
Switching to a model without audio support, including Astra on the ChatGPT plan,
replaces each clip with a text placeholder for that model. The stored clip stays available.

### Review a video

Use `openai` with `gpt-6.3-astra` and an API key. An input handler or tool can return
the result of this helper. Pass plain MP4 bytes encoded as base64.

```ts
import type { ContentPart } from '@acentric/agent';

function reviewDemo(data: string): ContentPart[] {
  return [
    { type: 'text', text: 'When does the checkout button first become clickable?' },
    { type: 'video', filename: 'checkout.mp4',
      source: { type: 'base64', mediaType: 'video/mp4', data } },
  ];
}
```

For WebM, use `video/webm`. To reuse a video already linked to this actor, supply
`{ type: 'blob', digest, size, mediaType: 'video/mp4' }` as the source. Keep the
base64 payload within 50 MiB and the entire actor input within 51 MiB. Video URLs,
local paths and OpenAI file IDs are unsupported.

Acentric keeps the original as an actor blob. Astra receives a reference and can request
metadata or intervals with the native [video tool](https://developers.openai.com/api/docs/guides/tools-video-understanding).
The server decodes the requested frames and audio locally. **Those samples are sent to
OpenAI** and can be replayed on later turns. Use a new actor when you want a separate
conversation. Switching to a model without video support, including the ChatGPT plan,
leaves a text placeholder in that model's view.

## Secrets

Code reads secrets from its context, never from the code itself:

```ts
secrets: ['SHOP_API_KEY'],
tools: {
  lookup_order: tool({
    description: 'Finds an order by its ID.',
    schema: z.object({ id: z.string() }),
    execute: async ({ id }, context) => {
      const key = await context.secrets.get('SHOP_API_KEY');
      // ...
    },
  }),
},
```

```sh
curl -sS -X PUT "$URL/v1/agents/support/secrets/SHOP_API_KEY" -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' -d '{"value": "..."}'
```

An actor's own value (`PUT /v1/actors/{actor}/secrets/{name}`) comes before the agent's. A
deploy's answer lists in `unsetSecrets` the names that are not set yet. `get` rejects with
`SecretNotSet` for one that is not, so code can fall back, and refuses a name not in `secrets`.

## The context

Every tool's `execute` and every input's `handler` is given a context:

| Field           | What it is                                                                 |
| --------------- | -------------------------------------------------------------------------- |
| `agent`         | `{ id, name }`.                                                            |
| `actor`         | `{ id, name, externalId }`, each name `null` when it has none.             |
| `model`         | `{ provider, id, reasoning }`, what the actor runs on.                     |
| `configuration` | The actor's configuration, as the schema returned it.                      |
| `machine`       | Its machine, with `cwd`, `read`, `readText` and `write`; or `null`.        |
| `secrets`       | `get(name)`.                                                               |
| `signal`        | An `AbortSignal`, aborted when the call is cancelled, as when a turn is interrupted. |

## Providers, models and reasoning

The provider, model and reasoning level are chosen when each actor is created (`model`:
`{ provider, id, reasoning }`), among the providers the agent declares. Reasoning is `low`,
`medium`, `high`, `xhigh` or `max`, and each provider maps it to what its models take.
`GET /v1/providers` lists each provider's models and its default.

Model accounts are passed per provider (`accounts`: `{ "<provider>": "<account id>" }`), or left
to each provider's default. See [Model accounts](../self-hosting/model-accounts.md).

When to compact is the engine's, per model; a provider entry can say otherwise for a model:

```ts
providers: [{ id: 'anthropic', compaction: { 'claude-opus-5-5': { thresholdTokens: 150_000 } } }],
```

## Next

- [Tools and MCP](tools-and-mcp.md)
- [Machines](machines.md)
- [Subagents](subagents.md)
- [Schedules](schedules.md)
- [Deploying](deploying.md)
