# Machine program

What runs on a machine: `acentric-machine`, one program in Go, for `darwin` and `linux` on
`amd64` and `arm64`. It connects out to its engine, runs what the engine asks, and gives a
machine's commands `show` and `tools`. The same program is in every sandbox.

## Its folder and identity

### It keeps everything in one folder

`~/.acentric-machine`, or `ACENTRIC_MACHINE_DIR`, or `--state-dir`. In it are its key
(`identity.json`, an Ed25519 key made the first time), a lock (`daemon.lock`, held with `flock`
while it runs, so that one program runs on a folder), its commands (`tasks/`), its log on macOS
(`machine.log`), and `bin/`, with `show` and `tools`.

### It enrols once, with a token

From `enrol --server --id --token`, from `ACENTRIC_PROVISION`, or from a provision file
(`~/.acentric-provision.json`, `{ serverUrl, machineId, token }`, removed once it has enrolled).
It sends its public key with the token ([API](api.md#post-v1machinesmachineenrol)), and from then
on proves it is the machine with its key.

### Its command line

| Command | What it does |
| --- | --- |
| `enrol --server --id --token` | Enrols, once |
| `provision <file>` | Enrols from a provision file, and removes it |
| `connect` | At a terminal, or with `--background`: connects it as a service ([below](#it-runs-as-a-service-of-its-users)). Run by no one at a terminal, or with `--foreground`: is the program itself, enrolling first when it has not |
| (none) | Is the program itself, as `connect --foreground` |
| `disconnect` | Removes the service, keeping the enrolment |
| `print-environment` | Prints its environment as one JSON object |
| `version`, `--version` | Prints its version |

An unknown command exits `2`.

## The connection

### It connects out, and proves it is the machine

To `GET /v1/machines/{machine}/connect` on its engine, as a WebSocket. The engine sends a nonce
(`challenge`), and the program answers with the nonce signed by its key and what it is (`auth`,
with `os`, `arch`, `home`, `hostname`, `version`). The engine sends `ready` once the machine is
online, and nothing before it: a command asked for as soon as the engine has the connection is
run, never `409 machine_offline`.

A connection that ends is made again, after 200 ms, doubling to 5 s.

### Both ends give up on a quiet connection

The program pings every 15 s, and the engine answers each ping. Either end drops a connection it
has heard nothing on for 45 s, without waiting on the other to answer a close.

### What is said on it

Each message is one JSON object, its kind in `t`.

| From | `t` | What it is |
| --- | --- | --- |
| engine | `challenge`, `ready` | The handshake |
| program | `auth` | The nonce signed, and what it is |
| program | `hello` | After `ready`: the commands it runs (`running`, each with its log) and those whose ending the engine has not acknowledged (`ended`) |
| engine | `exec` | Run a command, for an actor or for the machine's own (actor `_machine`), with its `cwd`, `env`, `timeoutMs` |
| program | `exec_started` | It runs, with its `log` |
| program | `ended` | How it ended: `exited` (with `exit`), `stopped` (with `by`), or `lost` |
| engine | `ack` | An ending is stored |
| engine | `stop_cmd` | Stop a command |
| engine | `file_read`, `file_write` | A part of a file, up to 8 MiB, in base64 |
| program | `file_read_result`, `file_write_result` | With the file's size, or an `error` |
| program | `tool_proxy` | A `tools` command of an actor's, for the engine to answer |
| engine | `tool_proxy_result` | Its answer |
| engine | `upgrade` | Become the server's version ([below](#an-upgrade)) |
| program | `upgrade_result` | Whether it was replaced, and the version |
| either | `ping`, `pong`, `error` | |

## Commands

### Commands run on their own

A command does not run under the program, or depend on its connection. Each is started detached,
in a session of its own, under a small `sh` wrapper, in `tasks/<actor>/<task>/` in its folder (a
machine's own commands are of actor `_machine`), which holds `meta.json`, `pid`, `output.log` (all
its output, stdout and stderr, written as it is made), `status` (its exit status, written when it
ends), and what `show` gave. A program that stops, a connection that drops, and an engine that
restarts lose no command ([Engine](engine.md#commands-outlive-the-machine-program-its-connection-and-the-engine)).

### The program looks at each command every 100 ms

- a `status` is an ending;
- a process group that is gone with none, or one started before the machine last booted, is
  `lost`;
- one past its timeout, or whose output passes 256 MiB, is stopped (`by: timeout` or `output`);
- a stop sends `SIGTERM` to its group, and `SIGKILL` 5 s later.

Endings are kept until the engine acknowledges them, and sent again on each connection, after
`hello`, until it does. The folders of acknowledged ones are removed after 7 days.

### Each command runs in its user's environment

When it starts, the program runs its user's login shell once (`<shell> -ilc`, as the system's
list of users has it, else `SHELL`, else `/bin/bash`; a `bash` also reads `~/.bashrc`), which runs
`acentric-machine print-environment` between two marks, and keeps the variables it prints, but
`_`, `SHLVL`, `PWD` and `OLDPWD`. What the shell's files print is not kept. A shell that fails,
prints nothing, or takes over 10 s leaves the program's own environment. `ACENTRIC_MACHINE_SHELL`
names the shell in place of the user's, and `none` keeps the program's own.

Each command runs with `bash -c` in that environment, with the actor's `env` over it, then
`PAGER=cat`, `GIT_PAGER=cat`, `GIT_EDITOR=true`, `GIT_TERMINAL_PROMPT=0`, `HOME` (the user's),
`PATH` with its `bin/` first, `ACENTRIC_IPC_SOCKET`, `ACENTRIC_CMD_TOKEN`, and `ACTOR_DIR` for an
actor's: a folder of the actor's own, kept between its commands, outside its `cwd`.

### `show` gives the model images

`show <file>...` (`acentric-machine` under that name, in `bin/`) checks each is a PNG, JPEG, GIF
or WebP of at most 5 MiB, five at most, and tells the program over its socket
(`ACENTRIC_IPC_SOCKET`, with the command's `ACENTRIC_CMD_TOKEN`). They come back with the
command's ending.

### `tools` calls the agent's tools through the engine

`tools servers`, `tools search <q>`, `tools describe <name>`, and `tools call <name> '<json>'
[--out <path>]` go over the socket to the program, over the connection to the engine, which runs
them ([harness.md](../harness.md), `HAR-017`). The actor's secrets and an MCP server's headers stay
in the engine: they are never in a command's environment.

## The service, upgrades and install

### It runs as a service of its user's

`connect`, at a terminal or with `--background`, needs the machine enrolled, and keeps the
program running as a service of its user's that starts again at login and whenever it stops. Both
run `<program> connect --foreground --state-dir <folder>`. `ACENTRIC_MACHINE_SERVICE` names the
service in place of `dev.acentric.machine`.

- **macOS:** the launchd agent `~/Library/LaunchAgents/dev.acentric.machine.plist` (`RunAtLoad`,
  `KeepAlive`, `ThrottleInterval` 10), with `launchctl bootout` then `launchctl bootstrap
  gui/<uid>`. It logs to `machine.log` in its folder.
- **Linux,** where `systemctl --user show-environment` answers:
  `~/.config/systemd/user/dev.acentric.machine.service` (`Restart=always`, `RestartSec=5`,
  `WantedBy=default.target`), with `systemctl --user daemon-reload`, `enable` and `restart`, and
  `loginctl enable-linger $USER`, saying how to keep it running while logged out when that fails.
  It logs to the journal.
- **Neither:** it runs where `connect` was typed.

`disconnect` stops the service and removes its file, keeping the enrolment.

### An upgrade

On `upgrade { version, url, sha256 }`, the program fetches the engine's program for its system
(`url`, against the engine it enrolled with; at most 256 MiB), checks its SHA-256 and, when it is
not its own, writes it beside its own, runs it once with `--version`, and renames it into place.
It answers `upgrade_result { updated, version }`, closes its connection, and becomes the new
program as the same process (`exec`, with the same arguments), its commands still running. The
engine waits up to 60 s for a connection made since it asked, and reports the version that
connection says.

### It trusts what its system trusts, and `SSL_CERT_FILE`

It reaches its engine over HTTPS, checked against the authorities its system trusts and, with
`SSL_CERT_FILE` naming a file of PEM certificates, those as well, on every system, macOS
included: for an organisation's own authority, or one installed nowhere. A certificate of an
authority it trusts by neither is refused, and it says so.

### The install script

`GET /install.sh` ([API](api.md#get-installsh)) is a POSIX `sh` script with the engine's address
in it. It downloads the engine's program for the system into `bin/` in the folder, checks it
runs, and links it into the first of `~/.local/bin`, `~/bin` and `/usr/local/bin` that is on
`PATH` and writable, or else adds the folder to `PATH` in the shell's file. With `--id` and
`--token` it enrols the machine and connects it (`--no-service`: enrols only). `--uninstall`
disconnects it and removes the program and its links, keeping the enrolment. Run again, it
updates the program.
