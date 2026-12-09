# API

The routes of machines, their commands and files, sandbox providers, accounts, templates and
sandboxes, and what the machine program is fetched and connects with. Each says who may call it,
what it takes, what it answers, how it fails, and what it must do.

A machine, account or template is named in a path by its ID or its name, and a command by its ID. Who may is the owner,
or an `engine` key with the permission named: `machines:manage` to keep machines and sandboxes,
`machines:run` to run commands and read and write files. A key of an agent or actor may not.
Each change to machines, accounts and templates is in the audit log ([server.md](../server.md), `SRV-017`).

## Machines

### POST /v1/machines

Adds a connected machine, and gives the token its machine program enrols with.

Who may: the owner, or an `engine` key with `machines:manage`.

```body CreateMachineRequest
name     string           Unique among machines
agents?  "*" | string[]   The agents whose actors may work on it, by ID or name. None without it
```

```response 201 MachineTokenResponse
```

```errors
400  invalid_request  A name that is not a machine's (types.md), or an agent that is not there
401  unauthorized     No session or key
403  forbidden        No `machines:manage`
409  name_taken       Another machine has the name
```

### GET /v1/machines

Lists machines of both kinds.

Who may: the owner, or an `engine` key with `machines:manage` or `machines:run`.

```query
name?     string   Only the machine of this name
kind?     "connected" | "sandbox"
account?  string   Only the sandboxes of this account, by ID
agent?    string   Comma-separated agents, by ID or name: only the machines their actors that are not archived work on
actor?    string   Comma-separated actors, by ID: only the machines they work on
```

```response 200 MachineListResponse
items  Machine[]
```

```errors
400  invalid_request  More than 100 agents or 100 actors
401  unauthorized     No session or key
403  forbidden        Neither permission
404  not_found        An agent of `agent` that is not there
```

#### Agents and actors together keep the machines of either

### GET /v1/machines/{machine}

Reads a machine.

Who may: the owner, or an `engine` key with `machines:manage` or `machines:run`.

```response 200 Machine
```

```errors
401  unauthorized  No session or key
403  forbidden     Neither permission
404  not_found     No such machine
```

### PATCH /v1/machines/{machine}

Renames a machine, changes the agents it is for, or a sandbox's idle time.

Who may: the owner, or an `engine` key with `machines:manage`.

```body UpdateMachineRequest
name?                string
agents?              "*" | string[]   From now on. The actors already on it stay
idleTimeoutSeconds?  number           A sandbox's: 60 to 2,592,000
```

```response 200 Machine
```

```errors
400  invalid_request  A name that is not a machine's, an agent that is not there, an idle time out of range, or one for a connected machine
401  unauthorized     No session or key
403  forbidden        No `machines:manage`
404  not_found        No such machine
409  name_taken       Another machine has the name
```

### DELETE /v1/machines/{machine}

Removes a machine. A sandbox is deleted at its provider first.

Who may: the owner, or an `engine` key with `machines:manage`.

```query
force?  boolean   `true`: removed even when its provider could not delete it
```

```response 204
```

```errors
401  unauthorized            No session or key
403  forbidden               No `machines:manage`
404  not_found               No such machine
502  sandbox_provider_error  Its provider could not delete it, and nothing was removed: try again, or `force`
```

#### A sandbox whose create was never answered is deleted by its label

What its provider has under the machine's label is deleted ([Engine](engine.md#what-the-engine-made-at-a-provider-is-found-by-its-label)).

#### A sandbox whose provider refuses its account's key is still removed

It is left at the provider, and the server logs that.

#### Its connection is closed, and what was waited for there is lost

## Enrolment and connection

### POST /v1/machines/{machine}/token

Gives a connected machine a new token to enrol with. The one before no longer enrols.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 200 MachineTokenResponse
```

```errors
401  unauthorized  No session or key
403  forbidden     No `machines:manage`
404  not_found     No such machine
409  conflict      A sandbox: its machine program is given its token by the engine
```

### POST /v1/machines/{machine}/enrol

The machine program enrols with its token: the machine has its public key from then on, and the
token no longer enrols.

Who may: anyone with the machine's token, unexpired. No session or key.

```body EnrolMachineRequest
token      string   Its one-time token
publicKey  string   Base64 of its 32-byte Ed25519 public key
```

```response 200 EnrolMachineResponse
id  string   The machine's ID
```

```errors
400  invalid_request  A public key that is not 32 bytes of base64
401  unauthorized     A token that is not the machine's, was used, or is past `expiresAt`
404  not_found        No such machine
```

### GET /v1/machines/{machine}/connect

The machine program's WebSocket. It proves it is the machine by signing a nonce with its key; what
is said on it is the [machine program's](daemon.md#the-connection).

Who may: the machine program of an enrolled machine. No session or key.

```errors
503  unavailable  The server takes no machines
```

#### A program that does not prove it is the machine is told why, and the connection is closed

A machine not enrolled, a signature that is not its key's, or no answer to the nonce within
15 s. Nothing else is said on the connection.

## Commands

### POST /v1/machines/{machine}/commands

Runs a command on a machine, of no actor, and waits for it to end, or for as long as it is told.

Who may: the owner, or an `engine` key with `machines:run`.

```body RunMachineCommandRequest
command   string   Run with `bash -c`, not at a terminal
cwd?      string   Absolute, or from `~`. `~` without it
timeout?  number   The seconds it may run before it is stopped. No limit without it
wait?     number   The seconds the call waits for it to end: 30 without it, 0 to 300
```

```response 200 MachineCommand
```

```errors
400  invalid_request  No command, a `cwd` that does not start with `/` or `~`, a negative timeout, or a wait out of range
401  unauthorized     No session or key
403  forbidden        No `machines:run`
404  not_found        No such machine
409  machine_offline  A connected machine that is not connected; or a sandbox that cannot be had now: still being made, still starting, gone at its provider, or one its provider could not be asked about or start. Nothing is run
```

#### The command goes on when the wait runs out

It is answered as it stands: `starting` or `running`, with `output`. Its ending is stored whether
or not anyone still waits for it.

#### A sandbox is woken first

A sandbox that is asleep, or whose idle time is about to run out, is had first ([Engine](engine.md#a-sandbox-is-woken-before-it-is-used)).

#### A command asked for as its machine connects is run

Never `409 machine_offline` once the machine is online ([Machine program](daemon.md#the-connection)).

### GET /v1/machines/{machine}/commands

Lists a machine's commands, the newest first.

Who may: the owner, or an `engine` key with `machines:run`.

```query
limit?  number   50 without it
```

```response 200 MachineCommandListResponse
items  MachineCommand[]
```

```errors
400  invalid_request  A limit that is not a positive number
401  unauthorized     No session or key
403  forbidden        No `machines:run`
404  not_found        No such machine
```

### GET /v1/machines/{machine}/commands/{command}

Reads a command, waiting for it to end for as long as it is told.

Who may: the owner, or an `engine` key with `machines:run`.

```query
wait?  number   Seconds: 0 to 300, none without it
```

```response 200 MachineCommand
```

```errors
400  invalid_request  A wait that is not a number from 0 to 300
401  unauthorized     No session or key
403  forbidden        No `machines:run`
404  not_found        No such machine, or no such command of it
```

### POST /v1/machines/{machine}/commands/{command}/stop

Asks a command to stop, and waits up to 20 s for it to have ended. One that has ended is
answered as it is.

Who may: the owner, or an `engine` key with `machines:run`.

```response 200 MachineCommand
```

```errors
401  unauthorized  No session or key
403  forbidden     No `machines:run`
404  not_found     No such machine, or no such command of it
```

#### A stop asked while the machine is not connected is sent when it connects

It is answered at once, the command still running.

## Files

### GET /v1/machines/{machine}/files

Reads a part of a file on a machine. `x-file-size` is the whole file's size.

Who may: the owner, or an `engine` key with `machines:run`.

```query
path   string   Absolute, or from `~`, or else from the home folder
from?  number   The byte it starts at: 0 without it
max?   number   The most bytes it reads: 8 MiB without it, and at most
```

```response 200
```

```errors
400  invalid_request  No path
401  unauthorized     No session or key
403  forbidden        No `machines:run`
404  not_found        No such machine
403  machine_refused  Its machine program could not read or write it, and says why
409  machine_offline  It is not connected, and is not a sandbox that can be had now
```

#### An actor's `ctx.machine.read` and `write` are the same reads and writes

Of the machine the actor works on, with a path that is not absolute or from `~` taken from the
actor's folder on it.

### PUT /v1/machines/{machine}/files

Writes the body into a file on a machine, from a byte on.

Who may: the owner, or an `engine` key with `machines:run`.

```query
path   string   Absolute, or from `~`, or else from the home folder. Its folders are made
from?  number   The byte it is written at: 0 without it, which makes the file anew
```

```response 200 MachineFileWriteResponse
path  string
size  number   The file's size after
```

```errors
400  invalid_request  No path
401  unauthorized     No session or key
403  forbidden        No `machines:run`
404  not_found        No such machine
403  machine_refused  Its machine program could not read or write it, and says why
409  machine_offline  It is not connected, and is not a sandbox that can be had now
413  too_large        A body over 8 MiB
```

## Sandbox providers

### GET /v1/sandbox-providers

Lists the sandbox providers, as their adapters describe them.

Who may: anyone signed in: the owner, or any API key.

```response 200 SandboxProviderListResponse
items  SandboxProvider[]
```

```errors
401  unauthorized  No session or key
```

### GET /v1/sandbox-providers/{provider}

Reads a sandbox provider.

Who may: anyone signed in.

```response 200 SandboxProvider
```

```errors
401  unauthorized  No session or key
404  not_found     No such provider
```

## Sandbox accounts

### POST /v1/sandbox-accounts

Adds an account at a sandbox provider, with its API key. The key is checked with the provider and
kept sealed.

Who may: the owner, or an `engine` key with `machines:manage`.

```body CreateSandboxAccountRequest
provider  string               Its provider's ID
name      string               Unique among accounts
apiKey    string
config?   { string: string }   What its provider takes besides a key
```

```response 201 SandboxAccount
```

```errors
400  invalid_request         No name, or no API key
401  unauthorized            No session or key
403  forbidden               No `machines:manage`
404  not_found               No such provider
409  name_taken              Another account has the name
502  sandbox_provider_error  The provider refused the key
```

#### Its base template is built after the call

When the server hands out a Linux machine program. One that cannot be built yet is built when a
sandbox asks for it ([Engine](engine.md#templates-are-built-after-the-call-that-asks)).

### GET /v1/sandbox-accounts

Lists the accounts.

Who may: the owner, or an `engine` key with `machines:manage`.

```query
provider?  string   Only its accounts
```

```response 200 SandboxAccountListResponse
items  SandboxAccount[]
```

```errors
401  unauthorized  No session or key
403  forbidden     No `machines:manage`
```

### GET /v1/sandbox-accounts/{account}

Reads an account.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 200 SandboxAccount
```

```errors
401  unauthorized  No session or key
403  forbidden     No `machines:manage`
404  not_found     No such account
```

### PATCH /v1/sandbox-accounts/{account}

Renames an account, or changes its key or config. A new key or config is checked with the
provider first.

Who may: the owner, or an `engine` key with `machines:manage`.

```body UpdateSandboxAccountRequest
name?    string
apiKey?  string
config?  { string: string }   In place of the one it had
```

```response 200 SandboxAccount
```

```errors
400  invalid_request         An empty name
401  unauthorized            No session or key
403  forbidden               No `machines:manage`
404  not_found               No such account
409  name_taken              Another account has the name
502  sandbox_provider_error  The provider refused the key or config: nothing is changed
503  unavailable             Its provider is not this server's
```

### DELETE /v1/sandbox-accounts/{account}

Removes an account, and its base template at its provider.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 204
```

```errors
401  unauthorized            No session or key
403  forbidden               No `machines:manage`
404  not_found               No such account
409  conflict                It has sandboxes, or templates of its own: they are removed first
502  sandbox_provider_error  Its base could not be deleted at the provider, and was kept: try again
```

#### A build under way is stopped first

### GET /v1/sandbox-accounts/{account}/sandboxes

Lists an account's sandboxes, each with its `state` as its provider has it now.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 200 MachineListResponse
items  Machine[]
```

```errors
401  unauthorized  No session or key
403  forbidden     No `machines:manage`
404  not_found     No such account
```

#### Each state is the provider's now

`starting` while its create has not been answered, `gone` when the provider no longer has it,
and `unknown` for each when the provider could not be asked.

## Templates

### POST /v1/sandbox-accounts/{account}/templates

Builds a template from a script. It is answered as it begins to build, and built after the call.

Who may: the owner, or an `engine` key with `machines:manage`.

```body CreateSandboxTemplateRequest
name    string   Unique in the account
script  string   Run on a fresh sandbox before its disk is saved
```

```response 202 SandboxTemplate
```

```errors
400  invalid_request  No name, or no script
401  unauthorized     No session or key
403  forbidden        No `machines:manage`
404  not_found        No such account
409  name_taken       The account has a template of the name
503  unavailable      The server hands out no Linux machine program, which a template has put in; or its provider is not this server's
```

### GET /v1/sandbox-accounts/{account}/templates

Lists an account's templates, its base among them.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 200 SandboxTemplateListResponse
items  SandboxTemplate[]
```

```errors
401  unauthorized  No session or key
403  forbidden     No `machines:manage`
404  not_found     No such account
```

### GET /v1/sandbox-accounts/{account}/templates/{template}

Reads a template, with what its build has written so far.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 200 SandboxTemplate
```

```errors
401  unauthorized  No session or key
403  forbidden     No `machines:manage`
404  not_found     No such account, or no such template of it
```

### DELETE /v1/sandbox-accounts/{account}/templates/{template}

Removes a template, and its saved disk at its provider. A build under way is stopped first.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 204
```

```errors
401  unauthorized            No session or key
403  forbidden               No `machines:manage`
404  not_found               No such account, or no such template of it
502  sandbox_provider_error  It could not be deleted at the provider, and was kept: try again
```

### POST /v1/sandbox-accounts/{account}/templates/{template}/rebuild

Builds a template again, with the server's machine program: how sandboxes made from it take a new
version of it. It is answered as it begins to build.

Who may: the owner, or an `engine` key with `machines:manage` or `ops:manage`.

```response 202 SandboxTemplate
```

```errors
401  unauthorized  No session or key
403  forbidden     Neither permission
404  not_found     No such account, or no such template of it
409  conflict      It is being built
503  unavailable   The server hands out no Linux machine program; or its provider is not this server's
```

#### A rebuild keeps the template's disk until the new one is saved

Sandboxes are made from the one it had meanwhile, and a rebuild that fails leaves it `ready`,
with its `error`.

## Sandboxes

### POST /v1/sandboxes

Makes a sandbox at an account's provider, as a machine, and waits for its machine program to
connect, or for as long as it is told.

Who may: the owner, or an `engine` key with `machines:manage`.

```body CreateSandboxRequest
account              string           By ID or name
name?                string           `sandbox-<8 hex>` without it
template?            string           A template of the account, by ID or name. The account's base without it
size?                string           One of its provider's sizes, by ID. Its `defaultSize` without it
agents?              "*" | string[]   The agents whose actors may work on it. None without it
idleTimeoutSeconds?  number           60 to 2,592,000: 3600 without it
wait?                number           The seconds the call waits for its machine program to connect: 60 without it, 0 to 120
```

```response 201 Machine
```

```errors
400  invalid_request         A name that is not a machine's, an agent that is not there, an idle time or wait out of range, or a size its provider does not have (naming its sizes), refused before the provider is called
401  unauthorized            No session or key
403  forbidden               No `machines:manage`
404  not_found               No such account, or no such template of it
409  name_taken              Another machine has the name
409  conflict                Its template is being built or failed to build; without one, the account's base is being built, or was not there or failed and is now being built again
502  sandbox_provider_error  The provider failed to make it: nothing is kept
503  unavailable             The server does not know where a sandbox reaches it (`--public-url`), hands out no Linux machine program for a base that is not there, or its provider is not this server's
```

#### Its machine program is given the server's address

`--public-url`, else where the request came to. It enrols once with a token the engine made for
it, put in the sandbox as `~/.acentric-provision.json`.

#### It is answered when its wait runs out

Not yet `online`, it connects later.

#### A sandbox removed while it was being made is deleted at the provider once its create is answered

The call is `404 not_found`.

### POST /v1/machines/{machine}/start

Has a sandbox up, as a command would ([Engine](engine.md#a-sandbox-is-woken-before-it-is-used)):
started when it sleeps, and waited for until its machine program connects, up to 90 s.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 200 Machine
```

```errors
401  unauthorized     No session or key
403  forbidden        No `machines:manage`
404  not_found        No such machine
409  conflict         A connected machine, or a sandbox still being made
409  machine_offline  Gone at its provider, not started, or not connected in time
```

### POST /v1/machines/{machine}/stop

Stops a sandbox: it sleeps, with its disk kept.

Who may: the owner, or an `engine` key with `machines:manage`.

```response 200 Machine
```

```errors
401  unauthorized            No session or key
403  forbidden               No `machines:manage`
404  not_found               No such machine
409  conflict                A connected machine
502  sandbox_provider_error  Its provider failed to stop it
```

## Upgrades and downloads

### POST /v1/machines/{machine}/upgrade

Has an online machine's program become the server's version ([Machine program](daemon.md#an-upgrade)).

Who may: the owner, or an `engine` key with `machines:manage` or `ops:manage`.

```response 200 MachineUpdate
```

```errors
401  unauthorized     No session or key
403  forbidden        Neither permission
404  not_found        No such machine
409  machine_offline  It is not connected
```

#### A machine at the server's version is `current`, and nothing is sent

#### One whose system the server hands out no program for has `failed`, with why

### POST /v1/machines/upgrade

Upgrades every online machine whose version is not the server's, one after another.

Who may: the owner, or an `engine` key with `machines:manage` or `ops:manage`.

```response 200 BulkMachineUpgradeResponse
items  MachineUpdate[]   One for each machine it upgraded or tried to
```

```errors
401  unauthorized  No session or key
403  forbidden     Neither permission
```

### GET /downloads/machine/{os}/{arch}/acentric-machine

The server's machine program for a system: `darwin` or `linux`, `amd64` or `arm64`.
`X-Content-SHA256` is its digest.

Who may: anyone. No session or key.

```response 200
```

```errors
404  not_found  The server hands out none for the system
```

### GET /downloads/machine/{os}/{arch}/acentric-machine.sha256

The program's SHA-256, in hex.

Who may: anyone.

```response 200
```

```errors
404  not_found  The server hands out none for the system
```

### GET /install.sh

A POSIX `sh` script that installs the machine program, with the server's address in it
([Machine program](daemon.md#the-install-script)).

Who may: anyone. No session or key.

```response 200
```

```errors
400  invalid_request  The server's address is not a plain `http(s)` one: `--public-url`, else the request's `X-Forwarded-Proto` and `Host`
404  not_found        The server hands out no install script
```
