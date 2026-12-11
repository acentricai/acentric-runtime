---
title: 2. Add Providers & Machines
description: Connect a model account (API key or ChatGPT/Claude plan) and optionally attach a machine or cloud sandbox.
---

# 2. Add Providers & Machines

Before an actor can run a turn, your server needs at least one **model account**. If your agents will also run shell commands or edit files (`machine: true`), you can attach a **machine** or **cloud sandbox** here too — or skip machines for now and add them later.

---

## Part 1: Connect a model account

Acentric keeps all provider credentials inside the server, sealed with `ACENTRIC_SECRET_KEY`. You never pass provider API keys into agent source code.

### Option A: Add an API key (Anthropic, OpenAI, or Fireworks)

Add an account with `POST /v1/accounts`. The server validates the key live against the provider before storing it — an invalid key is rejected with `422 provider_failed`.

**Anthropic:**

```sh
curl -sS "$URL/v1/accounts" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "provider": "anthropic",
    "name": "anthropic-main",
    "apiKey": "sk-ant-..."
  }' | jq .
```

**OpenAI:**

```sh
curl -sS "$URL/v1/accounts" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "provider": "openai",
    "name": "openai-main",
    "apiKey": "sk-proj-..."
  }' | jq .
```

**Fireworks:**

```sh
curl -sS "$URL/v1/accounts" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "provider": "fireworks",
    "name": "fireworks-main",
    "apiKey": "fw_..."
  }' | jq .
```

The first account added for a provider automatically becomes that provider's **default** account. You can add multiple accounts per provider and switch the default at any time with `"default": true`.

---

### Option B: Sign in with a ChatGPT or Claude plan

If you started `acentric-server` with `ACENTRIC_CHATGPT=on` or `ACENTRIC_CLAUDE=on`, you can connect a subscription plan through the two-step sign-in flow instead of an API key.

**1. Start a sign-in** (replace `"chatgpt"` with `"claude"` for a Claude plan):

```sh
curl -sS "$URL/v1/sign-ins" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "provider": "chatgpt",
    "name": "my-chatgpt-plan"
  }' | jq .
```

The response contains a sign-in ID (`sin_...`), a `flow`, and a `url` to open in your browser.

**2. Open `url` in your browser and sign in.**

**3. Complete the sign-in** by posting back what the provider gave you:

- For **ChatGPT** (`flow: "callback_url"`), pass the full redirect URL your browser landed on:

```sh
curl -sS "$URL/v1/sign-ins/sin_.../complete" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{"url": "http://localhost:1455/auth/callback?code=...&state=..."}' | jq .
```

- For **Claude** (`flow: "code"`), pass the authorization code shown after login:

```sh
curl -sS "$URL/v1/sign-ins/sin_.../complete" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{"code": "<code-from-browser>"}' | jq .
```

Acentric stores the resulting plan account sealed at rest and renews tokens automatically.

---

### Check available models

Inspect the exact model IDs your enabled providers support:

```sh
curl -sS "$URL/v1/providers" \
  -H "Authorization: Bearer $KEY" | jq '.items[] | {id, defaultModel, models: [.models[].id]}'
```

---

## Part 2: Connect a machine or sandbox (optional)

> **Skip this section if your first agent doesn't need a shell or filesystem.**
>
> The agent we build in Step 3 runs without a machine so you can test the core loop immediately. Come back here whenever you want to build an agent with `machine: true`.

A **machine** lets an actor run shell commands (`bash`), inspect images (`show`), and read/write files in a real environment. You can attach your own computer or let Acentric provision cloud sandboxes automatically.

### Option A: Connect your own machine (macOS or Linux)

Machines connect **outbound** to Acentric over WebSocket using `acentric-machine`, so they work behind NAT and firewalls with no open inbound ports.

**1. Register the machine on the server** (here `"agents": "*"` allows any agent to use it; you can also restrict it to specific agent names like `["coder"]`):

```sh
curl -sS "$URL/v1/machines" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "name": "dev-laptop",
    "agents": "*"
  }' | jq .
```

Copy `machine.id` (`mch_...`) and the one-time enrolment `token` from the response.

**2. Install, enrol, and connect on that machine:**

```sh
curl -fsSL "$URL/install.sh" | sh -s -- --id mch_... --token <token>
```

This downloads `acentric-machine` directly from your server into `~/.acentric-machine` (no root required), enrols it with an Ed25519 keypair, and registers it as a background user service (`launchd` on macOS, `systemd --user` on Linux).

*(If you installed `acentric-machine` manually, run `acentric-machine enrol --server "$URL" --id mch_... --token <token>` followed by `acentric-machine connect`.)*

**3. Confirm it is online:**

```sh
curl -sS "$URL/v1/machines" -H "Authorization: Bearer $KEY" | jq '.items[] | {id, name, online}'
```

---

### Option B: Connect a cloud sandbox provider (Boat)

If you want ephemeral cloud machines that sleep automatically when idle and wake on the next command, connect a [Boat](https://boat.dev) account. *(Sandboxes require `ACENTRIC_PUBLIC_URL` to be reachable from the internet so the sandbox's daemon can connect back to your server.)*

**1. Add your Boat account:**

```sh
curl -sS "$URL/v1/sandbox-accounts" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "provider": "boat",
    "name": "boat-main",
    "apiKey": "boat_..."
  }' | jq .
```

Adding a Boat account automatically kicks off building its `base` template (Boat's base image with `acentric-machine` preinstalled). Check its status with:

```sh
curl -sS "$URL/v1/sandbox-accounts/boat-main/templates" \
  -H "Authorization: Bearer $KEY" | jq '.items[] | {name, status}'
```

**2. Once `base` is `ready`, create a sandbox:**

```sh
curl -sS "$URL/v1/sandboxes" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "account": "boat-main",
    "name": "sandbox-1",
    "size": "small",
    "agents": "*"
  }' | jq .
```

Once created, a sandbox works identically to any other machine — you reference it by its ID (`mch_...`) or name (`sandbox-1`) when creating actors.

---

## Next step

With a model account connected, let's write and deploy your first TypeScript agent:

→ [3. Build & Deploy an Agent](./build-an-agent.md)
