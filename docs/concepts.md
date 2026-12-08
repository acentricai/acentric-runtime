# Concepts

These are the words the rest of the docs use. Each one is a real thing in the engine, with its
own ID and its own place in the API.

## The engine

The **engine** is the server you run, `acentric-server`: one process, one database. It keeps
every agent and actor it has, calls the models, runs the tools, and picks up where it was after
a crash or a restart. It has one **owner**, and everything below lives inside it.

You reach it through its HTTP API, at `/v1/...` ([reference](reference/api.md)), with the
owner's session or an API key.

## Agents and deployments

An **agent** is code a developer writes with `@acentric/agent`: a module whose default export
is `new Agent({...})`, with its instructions, its tools and what it may be sent. It is
TypeScript in your own project, bundled into one ES module.

`POST /v1/deployments` sends that module to the engine under a name. Each deploy of code that
differs from the newest makes a **deployment**, a numbered version of the agent (v1, v2, ...)
that never changes after it is made.

One deployment of each agent is the **active** one. New actors start on it, and actors that
follow the agent move to it at the start of their next turn. Making an older deployment the
active one is how a deploy is rolled back. See [Deploying](guides/deploying.md).

## Actors

An **actor** is one running instance of an agent: one conversation, with its own state. A
support agent might have an actor for each customer; a code reviewer an actor for each
repository.

- An actor is made with `POST /v1/agents/{agent}/actors`. It is given a model (its provider,
  model and reasoning level), and optionally a name, your own **external ID** (so creating it
  again gives the same one back), model accounts by provider, a **configuration** the agent's
  schema checks, a machine, secrets of its own and MCP servers.
- It lives in the database. It has no process of its own while it waits, so an engine can hold
  far more actors than are working at any one time.
- It is `idle` between turns, `working` in one, or `archived`, when it takes nothing until it
  is unarchived.

## Inputs, turns and the mailbox

Something sent to an actor is an **input**, of a type its agent declares: each with a schema,
and a handler that turns it into what the model reads. An agent takes no input it does not
declare, `message` included: most declare a `message` of text.

Inputs go into the actor's **mailbox**. When there is something in it, the actor takes a
**turn**: the model is called, it calls tools, their results go back to it, and so on until it
answers without calling anything. Then the actor is idle again.

Every step of a turn is stored before it happens. If the engine stops in the middle of one, the
next engine on the same database carries on from the last step it stored. A tool call that was
cut off is run again only when its tool says it is safe to (`retrySafe`).

When a conversation grows too long for the model, the engine **compacts** it: the provider, or
the model, summarises the older part, and the actor goes on from there, its model's reasoning
kept where the provider allows.

## Tools, scripts and MCP servers

The model works through **tools**. Some are the engine's own, offered only when they make sense
for the actor:

| Tool            | Offered when                                                                          |
| --------------- | ------------------------------------------------------------------------------------- |
| `bash`          | The agent has `machine: true`. Runs a command on the actor's machine.                 |
| `code`          | The agent has no machine, and has tools in code mode or MCP servers. Runs a script.   |
| `schedule`      | Always. A note, a script or a command that wakes the actor later, once or on a cron.  |
| `stop`          | Always. Stops a task, or a subagent.                                                  |
| `spawn_agent`   | The agent has subagents.                                                              |
| `message_agent` | The agent has subagents, or the actor is one. Talks to the other.                     |
| `web_search`    | The agent has `webSearch: true`, its provider has no search of its own, and the server has a fallback search. |

The others are the agent's own, written with `tool()`. A tool can be offered to the model
directly, or put in **code mode**, where it becomes a function the model calls from a script
(`code`, or the `tools` command on a machine). Scripts let the model make many calls in one step
and return only what it needs. The tools of an actor's **MCP servers** are reached the same way.

Long work runs as a **task**. A command or script that outlasts its wait goes on in the
background, and its result reaches the actor as a notice in its mailbox when it ends.

## Machines and sandboxes

A **machine** is a computer that actors run commands on and read and write files of. It runs
`acentric-machine`, a small program in Go. It connects **out** to the engine, so a machine can
sit behind a firewall or on a laptop.

- **Your own machines** are added with `POST /v1/machines`, which gives a token to enrol the
  machine's program with.
- **Sandboxes** are machines the engine makes itself, at Boat. Each sleeps when it is idle and
  wakes for the next command.

An agent that says `machine: true` has actors that all work on one, each in its own working
directory. See [Machines](guides/machines.md).

## Subagents and schedules

An actor can **spawn** another actor, of an agent the developer listed as one of its
**subagents**, and talk to it by messages. The subagent reports back to the actor that spawned
it. See [Subagents](guides/subagents.md).

An actor can also **schedule** something for itself, which wakes it at a later time. See
[Schedules](guides/schedules.md).

## Model accounts

The engine calls a provider's models (Anthropic, OpenAI, Fireworks, and ChatGPT and Claude plans
where the server has them) with a **model account**: a key, or a signed-in plan, that the engine
keeps sealed. An agent declares which providers it may run on; each actor chooses its provider,
and has a provider-to-account map for itself and its subagents. See
[Model accounts](self-hosting/model-accounts.md).

## Secrets

An agent's code reads **secrets** by name, such as an API key for a service its tools call. They
are set on the agent (`PUT /v1/agents/{agent}/secrets/{name}`) or on one actor, sealed, and never
in the code. A deploy says which secrets the code reads that are not set yet.

## The owner and API keys

The **owner** signs in with an email and a password, and may do everything. **API keys** are for
programs, and each has a **scope** (the whole engine, one agent, or one actor) and the
permissions it holds there. See [The owner and API keys](self-hosting/owner-and-keys.md).
