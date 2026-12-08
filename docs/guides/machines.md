# Machines

A machine is a computer an actor works on: it runs commands there with `bash`, and its tools read
and write files there. It is how an agent gets a real environment: a checkout of a repository, a
build toolchain, a browser, a database.

A machine runs `acentric-machine`, one small program in Go. It connects **out** to the engine and
keeps the connection, so a machine needs no open port and can be anywhere: a server in your
network, a laptop, or a sandbox the engine made. It runs on Linux (`amd64`, `arm64`) and macOS
(`arm64`).

## An agent that works on a machine

```ts
export default new Agent({
  providers: [{ id: 'openai' }],
  machine: true,
  configuration: z.object({ repo: z.string() }),
  instructions: ({ configuration, machine }) =>
    `You work on ${configuration.repo}, checked out at ${machine.cwd}.`,
  inputs: { message: { schema: z.object({ text: z.string() }), handler: ({ text }) => text } },
});
```

With `machine: true`, every actor is created with a machine and a working directory there, and
its model has the `bash` tool (and never `code`). Without it, no actor has one.

The model is told where it works. A command that outlasts its wait goes on in the background, and
its result reaches the actor when it ends. Commands run in a session of their own, so a command
goes on when the program, or its connection, stops, and the engine hears how it ended once it is
back. Each actor has a folder of its own, `$ACTOR_DIR`, kept apart from its working directory. A
command can show the model images with `show <file>`, and call the agent's tools in code mode and
the actor's MCP servers with `tools`: both are on the command's `PATH`.

The agent's own code reaches the machine through the context:

```ts
execute: async (_args, context) => context.machine.readText('TODO.md'),
```

`read`, `readText` and `write` take paths from the actor's working directory, absolute paths, or
paths from `~`.

## Creating an actor on a machine

```sh
curl -sS "$URL/v1/agents/coder/actors" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"name": "web", "model": {"provider": "openai", "id": "gpt-6.2-sol", "reasoning": "medium"},
       "configuration": {"repo": "acme/web"},
       "machine": {"id": "build-box", "cwd": "~/work/web", "env": {"GITHUB_TOKEN": "..."}}}'
```

- `machine.id` is the machine's ID or its name.
- `cwd` is the actor's working directory there.
- `env` sets variables every command of the actor runs with. The engine keeps their values
  sealed, and shows only their names; `PUT /v1/actors/{actor}/env/{name}` changes one.

Many actors can share one machine, each in its own directory.

## Your own machine

```sh
curl -sS "$URL/v1/machines" -H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"name": "build-box", "agents": ["coder"]}'
```

The answer has the machine and a token, which enrols it once. On that computer:

```sh
curl -fsSL https://engine.example.com/install.sh | sh -s -- --id <machine id> --token <token>
```

It installs the program from your engine into `~/.acentric-machine`, needing no root, enrols the
machine, and connects it as a service of the user's: a launchd agent on macOS, a systemd user
service on Linux, which starts again at login. `acentric-machine disconnect` stops it; `install.sh`
run again updates the program to the engine's. By hand, the same is
`acentric-machine enrol --server <url> --id <id> --token <token>`, then `acentric-machine connect`.

A machine is for the agents it is made for (`agents`: a list of agents by ID or name, or `"*"` for
every agent, the ones deployed later too), and only their actors can work on it. A machine made
without it is for none. `PATCH /v1/machines/{machine}` changes it.

`GET /v1/machines` lists them, whether each is online, and its program's version.
`POST /v1/machines/upgrade` has each that is online take the engine's build of the program.

## Running a command on it yourself

```sh
curl -sS "$URL/v1/machines/build-box/commands" -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' -d '{"command": "uname -a", "wait": 10}'
```

It is a command of no actor's, kept as any is: `GET /v1/machines/{machine}/commands/{command}`
reads how it went. `GET` and `PUT /v1/machines/{machine}/files?path=...` read and write a file.

## Sandboxes

A sandbox is a machine the engine makes itself, at Boat, for when you would rather not keep
computers. It is a machine like any other once it is made: actors are created on it by its ID or
name. It sleeps when it has been idle for its idle time, keeping its disk, and wakes for the next
command. The server's operator sets them up: see [Sandboxes](../self-hosting/sandboxes.md).

## A subagent's machine

A subagent of an agent with `machine: true` works on the machine of the actor that spawns it, in
the same directory and with its variables, unless its `create` says otherwise. See
[Subagents](subagents.md).
