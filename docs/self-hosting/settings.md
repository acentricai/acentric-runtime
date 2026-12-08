# Settings

A server reads its settings from its environment, and says what is wrong with them before it
starts anything (`The server was not started: <what>`, exit status `2`). An empty value is the
same as none. `cmd/acentric-server/settings.go` has them at its top, as the server reads them.

## Where it listens, and what it keeps

| Setting               | Without it                    | What it is                                                                        |
| --------------------- | ----------------------------- | --------------------------------------------------------------------------------- |
| `ACENTRIC_HOST`       | `127.0.0.1` (`0.0.0.0` in the image) | The address it listens on.                                                 |
| `ACENTRIC_PORT`       | `4000`                        | Its port. `0` takes any free one.                                                 |
| `ACENTRIC_PUBLIC_URL` | Where each request came to    | Where people and machines reach it, a plain `http(s)` address: the install script has it. |
| `ACENTRIC_DATA`       | `./data` (`/var/lib/acentric` in the image) | The folder of its database, and the images and files of conversations. |
| `ACENTRIC_DOWNLOADS`  | None (the image sets it)      | The folder of the machine programs it hands out, `<os>/<arch>/acentric-machine`.  |
| `ACENTRIC_WORKERD_BIN`| `workerd` on `PATH`           | The workerd agents' code runs in. The server does not start without one.          |

## Keys

| Setting                    | What it is                                                                                  |
| -------------------------- | ------------------------------------------------------------------------------------------- |
| `ACENTRIC_SECRET_KEY`      | The key secrets are sealed with: 32 bytes, as 64 hex characters or base64. Without it, the server keeps no secret. |
| `ACENTRIC_SECRET_KEYS_OLD` | Keys secrets were sealed with before, separated by commas.                                  |
| `ACENTRIC_ADMIN_KEY`       | An API key that may do everything, of 24 characters or more. Without it, a server with no key yet makes one, in `<ACENTRIC_DATA>/first-admin-key`. |

Each is given in a file in place of the environment, by its path in `<name>_FILE`: see
[Secrets](secrets.md).

## The database

| Setting                    | Without it  | What it is                                                                         |
| -------------------------- | ----------- | ---------------------------------------------------------------------------------- |
| `ACENTRIC_STORAGE_BACKEND` | `sqlite`    | `sqlite`, or `postgres` (taken to be so when `ACENTRIC_DATABASE_URL` is a Postgres URL). |
| `ACENTRIC_DATABASE_URL`    | None        | The Postgres database, `postgres://...`.                                           |
| `ACENTRIC_DATABASE_WAIT`   | `30s`       | How long a server waits for another to let go of the database, before it is refused. |

## Backups

| Setting                 | Without it                | What it is                                                                  |
| ----------------------- | ------------------------- | --------------------------------------------------------------------------- |
| `ACENTRIC_BACKUP_DIR`   | `<ACENTRIC_DATA>/backups` | The folder its own backups go in. Another disk's survives losing the data's. |
| `ACENTRIC_BACKUP_EVERY` | `24h`                     | How often it backs itself up (`30m`, `6h`, `7d`…), and before an upgrade. `off` for neither. |
| `ACENTRIC_BACKUP_KEEP`  | `3`                       | How many of each kind it keeps, 1 to 1000.                                  |
| `ACENTRIC_BACKUP_URL`   | None                      | A bucket each is copied to, `s3://bucket/folder`, reached with AWS's own credentials (`AWS_*`). |

See [Backups](backups.md). Set through the API, they take the place of these.

## Turns and agents' code

| Setting                        | Without it | What it is                                                                     |
| ------------------------------ | ---------- | ------------------------------------------------------------------------------ |
| `ACENTRIC_MAX_TURNS`           | `1000`     | How many actors are in a turn at once, 1 to 10000. The rest wait, in order.    |
| `ACENTRIC_CODE_PROCESSES`      | `2`        | How many workerd processes agents' code runs in, 1 to 64.                      |
| `ACENTRIC_AGENT_NETWORK`       | `public`   | What agents' code and actors' MCP servers may reach: `public` addresses, or `any`. |
| `ACENTRIC_AGENT_NETWORK_ALLOW` | None       | With `public`: private addresses and ranges they may reach as well, separated by commas. |
| `ACENTRIC_SEARCH_PROVIDER`, `ACENTRIC_SEARCH_API_KEY` | None | The fallback web search (`exa`, `tavily` or `brave`), for agents with `webSearch` on a provider without a search of its own. `PUT /v1/settings/search` sets it in their place. |

## Plans

| Setting                    | Without it | What it is                                                                   |
| -------------------------- | ---------- | ---------------------------------------------------------------------------- |
| `ACENTRIC_CHATGPT`         | `off`      | `on` for a server with ChatGPT plans. SQLite only.                           |
| `ACENTRIC_CLAUDE`          | `off`      | `on` for a server with Claude plans. SQLite only.                            |

### Claude

With `ACENTRIC_CLAUDE=on`:

| Setting                    | Without it                                   | What it is                                                          |
| -------------------------- | -------------------------------------------- | ------------------------------------------------------------------- |
| `ACENTRIC_CLAUDE_IDLE`     | `2m`                                         | How long an actor's Claude Code is kept with nothing to do, 10s to a day. |
| `ACENTRIC_CLAUDE_SESSIONS` | One per 600 MB of the machine's memory, 2 at least | How many are kept at once.                                    |
| `ACENTRIC_CLAUDE_SDK`      | The version the server is built for          | The Claude Agent SDK's version to install.                          |

## What it says

| Setting                 | Without it | What it is                                                                     |
| ----------------------- | ---------- | ------------------------------------------------------------------------------ |
| `ACENTRIC_LOG_FORMAT`   | `text`     | `text`, or `json`: one object to a line.                                       |
| `ACENTRIC_LOG_LEVEL`    | `info`     | The least it writes: `debug`, `info`, `warn` or `error`.                       |
| `ACENTRIC_METRICS_PORT` | None       | A port of its own, on `ACENTRIC_HOST`, where Prometheus' `/metrics` is answered. `ACENTRIC_METRICS_ADDR` gives the whole address instead. |

## Retention

| Setting                    | Without it | What it is                                                   |
| -------------------------- | ---------- | ------------------------------------------------------------ |
| `ACENTRIC_RETAIN_ARCHIVED` | For ever   | How long an archived actor is kept, such as `30d`.           |
| `ACENTRIC_RETAIN_AUDIT`    | For ever   | How long the audit log is kept.                              |
| `ACENTRIC_RETAIN_USAGE`    | For ever   | How long the record of each model call is kept.              |

See [Data](data.md).

## Updates

| Setting                 | Without it | What it is                                                                         |
| ----------------------- | ---------- | ---------------------------------------------------------------------------------- |
| `ACENTRIC_UPDATE_CHECK` | `on`       | `off` for a server that does not ask GitHub's releases for a newer version.        |
| `ACENTRIC_UPDATER_DIR`  | None       | The folder the server shares with an updater beside it, as Compose's recipe has.   |

## For tests

`ACENTRIC_ANTHROPIC_API_URL` and `ACENTRIC_BOAT_API_URL` send calls to Anthropic's and Boat's API
elsewhere, as the recipes' tests do.

## Flags

`acentric-server serve` takes flags too, which come before the environment's settings: such as
`--addr`, `--data-dir`, `--public-url`, `--metrics-addr`, `--storage-backend`, `--database-url`,
`--database-wait`, `--workerd-bin`, `--max-turns`, `--code-processes`, `--enable-chatgpt` and
`--enable-claude`. `acentric-server serve --help` lists them.
