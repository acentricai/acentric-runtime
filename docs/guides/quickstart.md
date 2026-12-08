# Quickstart

From nothing to an agent you can talk to, on your own computer. You need Docker, Node and `jq`,
and a key for a model provider (Anthropic is used here; OpenAI and Fireworks work the same
way).

## 1. Run a server

```sh
docker run -d --name acentric -p 4000:4000 -v acentric-data:/var/lib/acentric \
  -e ACENTRIC_SECRET_KEY=$(openssl rand -hex 32) \
  ghcr.io/acentricai/acentric-runtime:0.0.1
```

`ACENTRIC_SECRET_KEY` is what the server seals secrets and model keys with. This one is thrown
away with the shell, which is fine for a try. For a server whose data you keep, see
[Running a server](../self-hosting/running-a-server.md).

On its first start the server makes an API key that may do everything, and writes it to
`first-admin-key` in its data:

```sh
export KEY=$(docker exec acentric cat /var/lib/acentric/first-admin-key)
export URL=http://localhost:4000
```

Its log (`docker logs acentric`) also has a setup token, which makes you the owner, who signs
in with an email and a password: `POST /v1/setup` with `{ token, email, password }`. The key is
enough for what follows.

## 2. Write an agent

The SDK is `sdk/agent` in this repository, `@acentric/agent`. In a folder of your own:

```sh
git clone --depth 1 --branch v0.0.1 https://github.com/acentricai/acentric-runtime.git
mkdir my-agents && cd my-agents && npm init -y
npm install ../acentric-runtime/sdk/agent zod esbuild
```

`agents/hello.ts`:

```ts
import { Agent } from '@acentric/agent';
import { z } from 'zod';

export default new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: 'You are a friendly helper.',
  inputs: {
    message: {
      schema: z.object({ text: z.string() }),
      handler: ({ text }) => text,
    },
  },
});
```

An agent takes only the inputs it declares: this one takes a `message` with a `text`.

## 3. Deploy it

Bundle it into one ES module, and send it under a name:

```sh
npx esbuild agents/hello.ts --bundle --format=esm --platform=neutral --outfile=dist/hello.js
jq -n --rawfile code dist/hello.js '{agent: "hello", manifest: {protocol: 1}, code: $code}' |
  curl -sS "$URL/v1/deployments" -H "Authorization: Bearer $KEY" \
    -H 'content-type: application/json' -d @-
```

The server answers with the agent and its deployment, `"version": 1`.

## 4. Give it a model

```sh
curl -sS "$URL/v1/accounts" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"provider": "anthropic", "name": "main", "apiKey": "sk-ant-..."}'
```

The key is checked with Anthropic before it is kept, sealed. The first account of a provider is
its default.

## 5. Talk to it

```sh
curl -sS "$URL/v1/agents/hello/actors" -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{"name": "first", "model": {"provider": "anthropic", "id": "claude-opus-5-5", "reasoning": "medium"}}'
export ACTOR=act_...    # the actor's id, from the answer

curl -N "$URL/v1/actors/$ACTOR/events" -H "Authorization: Bearer $KEY" &
curl -sS "$URL/v1/actors/$ACTOR/inputs" -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' -d '{"type": "message", "payload": {"text": "Hello"}}'
```

An actor is one running conversation of the agent. Its events stream each message of the
conversation as it is stored, and its status (`working`, then `idle`) as it changes.
`GET /v1/actors/$ACTOR/messages` lists the conversation.

## Next

- Give the agent tools, inputs and configuration: [Writing an agent](writing-an-agent.md).
- Learn the words used everywhere else: [Concepts](../concepts.md).
- Every call: [the API reference](../reference/api.md).
