# Machines

A **machine** is a computer an actor's `bash` runs on. It is one of two kinds:

- **connected**: a computer of the owner's, which runs the machine program, `acentric-machine`,
  enrolled once with a token;
- **sandbox**: a computer the engine makes at a **sandbox provider** (Boat), with an **account**
  the owner adds there, from a **template** the engine builds with the machine program in it.

Either way the machine program connects out to the server, and the engine asks it to run
commands and to read and write files. Nothing connects in to a machine.

There are three parts, and each page is one of them:

- the engine: what it keeps of machines, and what it does with them;
- the machine program: what runs on a machine;
- a sandbox provider's adapter: what is particular to Boat. The engine acts on its
  [description](types.md#a-sandbox-provider) and nothing else of it.

What an actor does on its machine is the harness's: its `bash` tool, scheduled `bash` checks, and
the `tools` command in its commands ([harness.md](../harness.md), `HAR-015` to `HAR-017`).

- [API](api.md)
- [Types](types.md)
- [Engine](engine.md)
- [Machine program](daemon.md)
- [Boat](boat.md)
