# Types

A machine is one object, `Machine`, of either kind: a sandbox's is the same, with what its
provider has of it in `sandbox`. A sandbox provider is one object its adapter writes once,
`SandboxProvider`: Boat's is in `internal/machine/sandbox/boat_describe.go`, and its page lists
its values.

## A machine

```shape Machine
id          string                                      `mch_…`
name        string                                      Unique among machines: 1 to 63 lowercase letters, digits, `-` and `_`, from a letter or digit, not starting as an ID does (`mch_`)
kind        "connected" | "sandbox"                     A computer of the owner's, or one the engine made at a sandbox provider
agents      "*" | string[]                              The agents whose actors may work on it: every agent, the ones deployed later too, or these, by ID. `[]` is none
enrolled    boolean                                     Its machine program has enrolled: it has the machine's key
online      boolean                                     Its machine program is connected now
os          string | null                               As its machine program last said: `darwin` or `linux`
arch        string | null                               `amd64` or `arm64`
home        string | null                               The home folder of the user its machine program runs as
hostname    string | null
version     string | null                               Its machine program's version
current     boolean | null                              Its version is the server's. Null until it has said one
sandbox     SandboxDetails | null                       What its provider has of it; null for a connected machine
createdAt   ms
enrolledAt  ms | null
lastSeenAt  ms | null                                   When it last connected or went away
```

```shape SandboxDetails
account             string                                              Its account's ID
provider            string                                              Its provider's ID
providerSandboxId   string | null                                       What the provider calls it; null until its create is answered
template            string | null                                       The template it was made from, by ID
size                string                                              One of its provider's sizes, by ID
idleTimeoutSeconds  number                                              How long it may be idle before it sleeps: 60 to 2,592,000
state               "starting" | "running" | "stopping" | "stopped" | "error" | "gone" | "unknown"  How its provider last had it
```

Of `state`, `gone` is a sandbox its provider no longer has, and `unknown` one whose provider could
not be asked.

```shape MachineTokenResponse
machine    Machine
token      string    What its machine program enrols with, once
expiresAt  ms        30 minutes after it was given
```

## A command

A command is run on a machine from outside, of no actor: an actor's `bash` is the harness's.

```shape MachineCommand
id         string                                                          `c1`, `c2`, … of its machine
machine    string                                                          Its machine's ID
command    string                                                          Run with `bash -c`
cwd        string                                                          Where it ran: absolute, or from `~`
timeout    number | null                                                   The seconds it could run before it was stopped; null for no limit
status     "starting" | "running" | "exited" | "stopped" | "failed" | "lost"  `starting` until its machine has said it has it
exit       number | null                                                   Its exit status, once it ended
stoppedBy?  "stop" | "timeout" | "output"                                   What stopped one that is `stopped`: asked to, its timeout, or writing over 256 MiB
ranMs      number
bytes      number                                                          All it wrote, stdout and stderr together
lines      number
tail       string                                                          The end of what it wrote, once it ended
log        string                                                          The file on the machine all of its output is in
error?     string                                                          Why one `failed` could not be started, or why one is `lost`
images?    ShownImage[]                                                    What it showed with `show`
startedAt  ms
endedAt    ms | null
output?    string                                                          For one that has not ended: the last 64 KiB it has written so far, read from its log. Absent when that could not be read
```

Of `status`, `exited` is one that ended by itself; `lost` is one its machine no longer has and
left nothing to say how it ended: its machine restarted, or it was killed from outside.

```shape ShownImage
path       string
mediaType  "image/png" | "image/jpeg" | "image/gif" | "image/webp"
data       string                                                 Base64
```

## A sandbox provider

Every provider takes an API key for an account, keeps a sandbox's disk while it sleeps, and makes
sandboxes from templates the engine builds there with the machine program in them.

```shape SandboxProvider
id           string                  `boat`
name         string                  To show
idle         "provider" | "engine"   Who puts a sandbox to sleep once its idle time runs out: the provider, by a timer the engine sets and puts off, so that a sandbox sleeps even while the engine is not there; or the engine, by stopping it at the provider
sizes        SandboxSize[]           The only sizes a sandbox can be
defaultSize  string                  The size of a sandbox made without one, by ID
```

```shape SandboxSize
id        string   What a sandbox asks for: `small`
name      string   To show
vcpu      number
memoryGB  number
diskGB    number   0 when the provider does not say
```

## A sandbox account

```shape SandboxAccount
id         string               `sba_…`
provider   string               Its provider's ID
name       string               To show
account    string | null        Who its API key is at the provider, as the provider says
config     { string: string }   What its provider takes besides a key: Boat's `baseUrl`. Never a secret
sandboxes  number               Its sandboxes
createdAt  ms
```

Its API key is never shown: it is kept sealed.

## A template

What a sandbox is made from: a sandbox of the provider's own, with the server's Linux machine
program and its boot put in, its script run, and its disk saved. Each account has a `base`,
with no script.

```shape SandboxTemplate
id                  string                             `tpl_…`
account             string                             Its account's ID
name                string                             Unique in its account
base                boolean                            The account's own, built when it was added
providerTemplateId  string | null                      What the provider calls its saved disk; null until a build saved one
script              string                             Run before its disk is saved; empty for the base
status              "building" | "ready" | "failed"
output              string                             What its build wrote, as it writes it
error               string | null                      Why its build failed. A template being rebuilt stays `ready` when the rebuild fails, with why
createdAt           ms
finishedAt          ms | null                          When its last build ended
```

## An upgrade

```shape MachineUpdate
machine       string                                         Its ID
name          string
fromVersion?  string                                         Its machine program's version before
toVersion     string                                         The version it is now, or was to be
status        "upgraded" | "current" | "offline" | "failed"
error?        string                                         Why one `failed`
```
