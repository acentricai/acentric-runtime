# Engine

What the engine does with machines that no route says, and with a sandbox provider's
[description](types.md#a-sandbox-provider) that no field says. A provider's adapter only does
what the engine asks of the provider: what to ask, and when, is all here.

## Being online

### A machine is online while its machine program is connected

It is online once the program has proven it is the machine ([Machine program](daemon.md#the-connection)),
with what the program says of its system (`os`, `arch`, `home`, `hostname`, `version`), and
offline when the connection ends. A newer connection of the same machine takes the place of the
one it had, and leaves it online. A sandbox that connects is `running`.

## Commands

### Commands outlive the machine program, its connection and the engine

A command does not run under the machine program ([Machine program](daemon.md#commands-run-on-their-own)).
The engine waits for each command it started on a machine, not on a connection: as the server
starts, before any machine can connect, it waits again for each command of the machine's own and
each actor's `bash` command that had not ended. On each connection the program says which
commands run and which ended, and the engine settles each it waits for:

- one the machine runs is running;
- one the machine has an ending for waits for that ending;
- one it was never given is sent again, or is `stopped` when a stop was asked for first;
- one it was given and no longer has is `lost`.

The engine acknowledges each ending once it has stored it, and the machine sends an ending again
on every connection until it is acknowledged.

### A stop is kept until its machine connects

A stop asked for while the machine is not connected is sent when it connects. Until then the
command still runs. A command whose stop was asked for before the engine sent it is `stopped`
without being run; one whose stop was asked for before its machine said it had it is sent the
stop again once it has.

## Sandboxes

### A sandbox is woken before it is used

A command, a file read or write, or a start, on a sandbox that is not connected, or whose idle
time is within 60 s of running out or not known (as after a restart), first asks its provider how
the sandbox is. Asks of one sandbox are one at a time, and two commands that ask together share
the one answer.

- `gone`: refused, `409 machine_offline`, and the sandbox is `gone`.
- `running`: its idle time is put off, and the command waits for its machine program.
- `starting`: the command waits for its machine program, then its idle time is put off.
- any other: it is started, asked again every 2 s while its provider says it is still stopping,
  and the command waits for a connection made since the start began.

The command waits up to 90 s, and is refused, `409 machine_offline`, after them, or when the
provider could not be asked or could not start it. Nothing is run.

### A sandbox sleeps once it is idle

Each sandbox has an idle time (`idleTimeoutSeconds`), and a moment it runs out, counted from when
a command last started or ended, and never while one runs. Once it runs out, the sandbox sleeps:
it is stopped, and its disk is kept. Who stops it is its provider's `idle`:

- `engine`: the engine stops it. It looks every few seconds.
- `provider`: the provider stops it when a timer of its own runs out, which the engine sets, so
  that a sandbox sleeps even while the engine is not there. The engine sets the timer again soon
  after a command starts (at most every 30 s), every half of the idle time (from 30 s to
  10 min) while commands run, and once more after the last ends. A provider that could not be
  asked is asked again after 60 s.

### What the engine made at a provider is found by its label

Each sandbox is made with the labels `acentric.machine` (the machine's ID) and `acentric.account`,
and each template's builder with `acentric.template` and `acentric.account`. What the engine
lost track of is found by its label and deleted:

- a sandbox whose create was never answered, when its machine is removed;
- a sandbox the provider made though its create failed, as its answer was lost;
- a builder a build left, when the build ends, and as the server starts.

### A sandbox removed while it was being made is deleted at the provider

Once its create is answered. What its machine program wrote of it meanwhile (its enrolment, that
it is online) goes with it.

### Templates are built after the call that asks

A template is answered `building`, and its `output` is written as it builds, every 2 s at most.
Deleting a template, or its account, stops its build first.

- **Its disk is saved under a name of the server's own,** never one the account chose:
  `acentric-<account>-<template>` for its first build, and for each rebuild whichever of that
  name and the same with `-b` the template is not using. What an earlier rebuild left under the
  name is deleted first.
- **A rebuild keeps the disk it had** until the new one is saved. Sandboxes are made from it
  meanwhile; one that fails leaves the template `ready`, with its `error`. One that succeeds
  deletes the old disk.
- **A build that fails** deletes what it saved, and the template is `failed`, with its `error`.
- **As the server starts,** builds the last run left unfinished have failed (a rebuild's
  template stays `ready`, with the disk it had), and what each was saving is deleted.

### A sandbox made without a template is made from its account's base

While the base builds, the create is `409 conflict`. One that failed or is not there is built
again first (`503 unavailable` when the server hands out no Linux machine program), and the create
is `409 conflict` while it builds.

### A size is checked before the provider is asked

A sandbox is the size its create asked for, by ID, or its provider's `defaultSize`. A size not
among the provider's `sizes` is `400 invalid_request`, naming them.

## Which agents work on a machine

### An actor is put on a machine only when the machine is for its agent

A machine is for the agents its `agents` says: `"*"` is every agent, the ones deployed later too,
and a list is those, by ID (given by ID or name; one that is not there is `400`). A machine made
without it is for none. An actor is created on a machine, by a client or as a subagent, whether
it is given the machine or works where its parent does, only when the machine is for its agent,
else `400 invalid_request`: "The machine X is not for the agent Y: whoever keeps the machines says
which agents work on it". Changing a machine's `agents` leaves the actors already on it there.
