---
title: 1. Set Up the Server
description: Start acentric-server, obtain your first admin API key, and verify your runtime is healthy.
---

# 1. Set Up the Server

Acentric runs as a single self-hosted server (`acentric-server`) with SQLite storage built in. The fastest way to start is with the official Docker image, which bundles `acentric-server`, `workerd` (the V8 isolate runtime for agent code), and the `acentric-machine` downloads.

## Prerequisites

- **Docker** (recommended for trying Acentric quickly), plus `curl` and `jq`
- **Node.js 20+** (needed in Step 3 to bundle your TypeScript agent)

---

## Start `acentric-server` with Docker

Run the container with a persistent volume for data and a 32-byte sealing key (`ACENTRIC_SECRET_KEY`):

```sh
export ACENTRIC_SECRET_KEY=$(openssl rand -hex 32)

docker run -d \
  --name acentric \
  -p 4000:4000 \
  -v acentric-data:/var/lib/acentric \
  -e ACENTRIC_SECRET_KEY="$ACENTRIC_SECRET_KEY" \
  ghcr.io/acentricai/acentric-runtime:latest
```

> **Save your `ACENTRIC_SECRET_KEY`**
>
> `ACENTRIC_SECRET_KEY` encrypts all model account credentials, agent secrets, MCP headers, and machine environment variables at rest. For a quick local test, an ephemeral key is fine. For any server whose data you plan to keep, store the key somewhere safe outside the server — without it, sealed secrets in your database or backups cannot be decrypted.

### Enabling subscription plans (optional)

API-key providers (`anthropic`, `openai`, `fireworks`) are enabled by default. If you plan to sign in with a **ChatGPT plan** or **Claude plan** in Step 2, add the corresponding flag(s) to your `docker run` command:

```sh
  -e ACENTRIC_CHATGPT=on \
  -e ACENTRIC_CLAUDE=on \
```

*(Subscription plan providers require the default SQLite backend.)*

### Running without Docker (optional)

If you prefer the standalone `acentric-server` binary instead of Docker, make sure `workerd` is installed (or point `ACENTRIC_WORKERD_BIN` to it) and start the server:

```sh
ACENTRIC_SECRET_KEY=$(openssl rand -hex 32) \
ACENTRIC_DATA=./data \
./acentric-server
```

By default, `acentric-server` listens on `127.0.0.1:4000` and stores its database and blobs in `./data` (`/var/lib/acentric` in Docker).

---

## Get your admin API key

On first start (when `ACENTRIC_ADMIN_KEY` is not set), the server generates a full-access admin API key and writes it to `<ACENTRIC_DATA>/first-admin-key`.

Export the server URL and key in your shell for the rest of this quickstart:

```sh
export URL=http://localhost:4000
export KEY=$(docker exec acentric cat /var/lib/acentric/first-admin-key)
```

*(If running the binary directly, read `./data/first-admin-key` instead. Once copied into your password manager or environment, remove the `first-admin-key` file.)*

---

## Verify the server is healthy

Check the health endpoint:

```sh
curl -sS "$URL/v1/health" | jq .
```

You should see:

```json
{
  "ok": true,
  "version": "...",
  "channel": "..."
}
```

And confirm your API key authenticates against `/v1/providers`:

```sh
curl -sS "$URL/v1/providers" -H "Authorization: Bearer $KEY" | jq '.items[].id'
```

You should see `"anthropic"`, `"openai"`, and `"fireworks"` (plus `"chatgpt"` and/or `"claude"` if you enabled them).

---

## Optional: create the owner account

Your admin API key is all you need for the rest of this quickstart. When you are ready to sign in with an email and password (or manage additional scoped API keys via browser sessions), grab the one-time `setup_token` printed in the startup logs and call `POST /v1/setup`:

```sh
docker logs acentric | grep setup_token
```

```sh
curl -sS "$URL/v1/setup" \
  -H 'content-type: application/json' \
  -d '{
    "token": "<setup_token>",
    "email": "you@example.com",
    "password": "choose-a-strong-password"
  }' | jq .
```

You can later create narrowly scoped API keys (limited to a single agent, a single actor, or specific permissions) using `POST /v1/keys`. See [Auth, Secrets & Security](../concepts/auth-and-security.md) for details.

---

## Next step

Your Acentric server is up and ready. Next, connect a model provider (and optionally a machine or sandbox):

→ [2. Add Providers & Machines](./providers-and-machines.md)
