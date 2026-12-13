# Changelog

What changed in each version, for the people who run a server. What a version promises is in
[versions.md](docs/self-hosting/versions.md).

## 0.0.1

The first release of this engine, a new implementation in Go: the server, `acentric-server`,
and the machine program, `acentric-machine`, are each one static program. It does not open the
data of the earlier engine (0.31 and before), and has no upgrade from it: a server of it starts
on new data.

- **The server** keeps its agents, actors and what they did in SQLite (or Postgres), runs
  agents' code in workerd, and the `code` tool's scripts in QuickJS on the engine. It has one
  owner, who signs in with an email and a password, and API keys of three scopes (the engine,
  an agent, an actor) with the permissions each holds there.
- **Model providers:** Anthropic, OpenAI and Fireworks by API key; ChatGPT and Claude plans by
  sign-in, each turned on by its setting (`ACENTRIC_CHATGPT=on`, `ACENTRIC_CLAUDE=on`).
  OpenAI and ChatGPT use `gpt-6.3-astra` for Astra. Update any configuration that still names
  `gpt-6.2-astra`. The server rejects the old ID.
- **Persistent reasoning** is opt-in on OpenAI's `gpt-6.3-astra` with an API key. Set
  `model.reasoningMode` to `"persistent"` and omit `model.reasoning`. The 24-hour window
  includes tool time and survives restarts. After expiry, send a new input.
- **OpenAI replay fixes** keep each model's encrypted reasoning separate while preserving
  messages and tool results. A new task after manual compaction of a completed persistent
  turn gets a fresh deadline. An API key spend limit stops retries immediately.
- **Audio input** is available on OpenAI's `gpt-6.3-astra` with an API key. Input handlers
  and tools can return recordings. The ChatGPT provider and other models receive a text
  placeholder for each recording. Actor input requests now accept up to 51 MiB of JSON.
- **Video input** on OpenAI's `gpt-6.3-astra` reads MP4 and WebM clips stored with the
  actor. The server sends requested frames, audio and metadata to OpenAI. The container
  includes FFmpeg. Binary deployments need `ffmpeg` and `ffprobe` on the server for this feature.
- **Machines** run the Go machine program, which connects out to the server. Sandboxes are made
  at Boat.
- **Backups:** every day and before a new version changes the database, into their folder and
  copied to a bucket; `acentric-server backup`, `check-backup` and `restore`.
- **Deploy recipes** for Docker Compose, systemd, Kubernetes and Terraform on AWS, each tested
  in CI.
- **Not in this version:** the dashboard, and the `acentric` command. Everything is done with
  the HTTP API ([reference](docs/reference/api.md)).
