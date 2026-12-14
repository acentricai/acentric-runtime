# Antigravity

A Google Antigravity plan, signed in to through Google's Antigravity CLI (`agy`), and called
through its ACP server, `agy acp`. The CLI keeps the conversation, and the engine sends it only
what is new. Its models are Google's Gemini 4 Neon and Gemini 4 Hydrogen.

Google allows a plan to be used this way: through the CLI, unmodified, from another program over
ACP, with the program's own instructions, tools (as MCP servers) and agents. It does not allow
the plan's sign-in to be used outside the CLI, so nothing here reads it.

## Values

Written from the adapter's object by `go run ./tools/providers`; see [Types](types.md#a-provider).

<!-- values -->
| Provider | Value |
| --- | --- |
| `id` | `antigravity` |
| `auth` | `sign_in`, `code` |
| `plan` | yes |
| `webSearch` | yes |
| `format` | `anthropic-messages` |
| `renewBefore` | — |
| `signedOutOnAuthFailure` | yes |
| `compaction.mode` | `summary` |
| `compaction.readable` | no |
| `compaction.keptAtTurnChange` | no |
| `cache.marked` | no |
| `cache.chosen` | no |

| Model | Name | `contextWindow` | Reads | `maxOutput` | `input` | `levels`: low, medium, high, xhigh, max |
| --- | --- | --- | --- | --- | --- | --- |
| `gemini-4-neon` | Gemini 4 Neon | 1,048,576 | 500,000 | 65,535 | text, image, file, audio | low, medium, high, xhigh, xhigh |
| `gemini-4-hydrogen` | Gemini 4 Hydrogen | 1,048,576 | 500,000 | 65,535 | text, image, file, audio | low, medium, high, xhigh, xhigh |

| Model | `kept` | `boundTo` | `onMismatch` | `readableFrom` | `levelInPlace` | `toolsInPlace` |
| --- | --- | --- | --- | --- | --- | --- |
| `gemini-4-neon` | no | nothing | — | `gemini-4-neon`, `gemini-4-hydrogen` | no | no |
| `gemini-4-hydrogen` | no | nothing | — | `gemini-4-neon`, `gemini-4-hydrogen` | no | no |

| Model | Prompt | `input` | `output` | `cacheRead` | `cacheWrites` |
| --- | --- | --- | --- | --- | --- |
| `gemini-4-neon` | any | not known |  |  |  |
| `gemini-4-hydrogen` | any | not known |  |  |  |
<!-- /values -->

## The CLI

### It is installed only for a server that turns it on

A server started with `ACENTRIC_ANTIGRAVITY=on` downloads the CLI the first time, into
`<data>/antigravity/cli/<version>`, and from then on runs it from there. What it downloads is
exactly what this version was built and tested with: the server ships each platform's file and
its SHA-512, as Google's updater lists them, and refuses a file that does not match. A version of
the server with another is what installs another; the CLI does not update itself
(`AGY_CLI_DISABLE_AUTO_UPDATE`). `ACENTRIC_ANTIGRAVITY_BINARY` names a CLI already installed, and
nothing is downloaded.

### Each account has a folder of its own

An account's CLI runs with `<data>/antigravity/accounts/<id>` as its home, and keeps its sign-in
in a file there, not in the system's keychain (which holds one sign-in for every folder). Nothing
of the host's own CLI is read: its settings, rules, skills, MCP servers and sign-in stay where
they are.

### Signing in is with a code

`agy acp --login` prints a link to Google's sign-in. The person signs in there and is shown a
code, which is given back to the CLI. The CLI keeps the sign-in, and renews it.

## Requests

### One conversation for each actor

An actor's calls go to one of the CLI's conversations, each in an `agy acp` process of its own.
A process that has had nothing to do for a while is stopped (`ACENTRIC_ANTIGRAVITY_IDLE`, two
minutes), only so many are kept at once (`ACENTRIC_ANTIGRAVITY_SESSIONS`, one for each 300 MB of
the host's memory), and the conversation is loaded again at its next call. The actor's session
log names the conversation and the last answer the engine stored of it. When the conversation
has gone past that answer (the CLI was stopped after it wrote one the engine did not store), a
new conversation starts, as after a handoff.

### The model sees the engine's instructions and tools

Each conversation runs the provider's own main agent, which leaves out the CLI's instructions,
tools, rules, skills and subagents (`excludeDefaultComponents`, `tools: []`). The engine's
instructions, and then the [note](#the-note) below, are sent with every start and load as the
agent's `systemPrompt.append`. What the CLI still adds, which no setting takes out:

- its wrapper around the instructions, `<System Prompt>`;
- its tools `manage_task`, `list_resources` and `read_resource`;
- around each message sent to the model, `<USER_REQUEST>`, then the server's local time in
  `<ADDITIONAL_METADATA>`.

An agent with web search is also given the CLI's own `search_web`, which the CLI runs itself.

### The engine's tools are an MCP server of the provider's

Each conversation is given an MCP server over HTTP on `127.0.0.1`, at a path and with a key of
its own, loaded at once (`eagerMcpServers`). The CLI names its tools `mcp_engine_<name>`, and
adds to each an argument `toolSummary`. The engine is given each call by the tool's own name,
without `toolSummary`.

### An answer's calls reach the engine together

The CLI runs the calls of an answer one at a time, in the order the model wrote them, each when
the one before has its result. When the first reaches the MCP server, the provider reads the
whole answer from the CLI's record of the conversation, and the engine is given every call in it.
The engine runs them its own way, at once ([HAR-002]), and the CLI is given their results as it
calls each.

### A message while tools run goes with their results

A message for the model that comes while its calls wait is put at the end of the last result,
after `Sent while your tools ran:`.

### A call that takes longer than three minutes ends the turn

The CLI gives up on a call of an MCP server after three minutes. Before it does, the provider
cancels the turn, and the CLI shows the model its calls as cancelled. Once the engine has their
results, they are sent to the model as a message, headed `Results of your tool calls`, and the
turn goes on there. The same is done for calls whose conversation was stopped while they ran.

So that a command or a script does not come to that, a `bash` or `code` call that would wait
longer than 150 seconds is given to the engine with `wait: 150`: past it, the engine runs it in
the background and sends its result as a notice, as it does for any provider. A shorter `wait`
is kept as the model gave it. Only this provider lowers it.

### A long result is cut by the provider

The CLI shows the model only about 10,000 characters of a call's results, and points it at a
file of the rest that it has no tool to read. A result longer than 9,000 characters is cut by the
provider instead: its first 6,000 and last 3,000 characters, with a line saying how many were
cut between them.

### Levels

Each model has `low`, `medium`, `high` and `xhigh`. The engine's `max` is sent as `xhigh`. The
level, and the model, are changed in the conversation the CLI keeps, without starting another.

### Reasoning is the CLI's to keep

The CLI keeps each answer with Gemini's thought signatures in its conversation, and sends them
back itself. No thinking reaches the engine.

### The engine compacts

The engine compacts by asking the model for a written summary, before the CLI would compact on
its own: the CLI compacts at 512,000 tokens, and the models are said to read 500,000. A summary
starts a new conversation, sent what came before as text. In that text, results the model has
already answered are cut to their first 4,000 characters; those it has yet to read are cut as any
result is, to their first 6,000 and last 3,000.

### A call is counted, not priced

Usage is read from the CLI's record of each answer. Its `input_tokens` are those not read from
the cache, and its `cache_read_tokens` come on top: what the model read is both. No price is known for Gemini 4 Neon or Hydrogen, so calls have no cost.

## The note

Put after the engine's instructions:

```text
# Additional instructions

- Your tools are named `mcp_engine_<name>`: `mcp_engine_bash` is the `bash` tool, and so on. Their descriptions start "This is a tool from the engine MCP server."
- Do not call `manage_task`, `list_resources` or `read_resource`: they are not part of your work.
- Each message is wrapped in `<USER_REQUEST>` tags, followed by `<ADDITIONAL_METADATA>` with a local time. That time is the server's, not that of the person you work with.
- The calls of one answer run at the same time. When a call needs another's result, make it in a later answer.
- A result longer than 9,000 characters is cut in the middle, with a line saying how much was cut. When you need what was cut, ask for less at a time: a narrower command, or the output in parts.
- A call that runs longer than three minutes is shown to you as cancelled. Its result comes after, in a message headed "Results of your tool calls". The same happens to calls cut off by a restart.
- A call shown as cancelled may still have run. Before you make a call with an effect again (one that writes, sends, deploys or pays), check whether the first took effect.
- A message that came while your tools ran is at the end of their last result, after "Sent while your tools ran:".
```

With web search, one more line: ``- Your web search is `search_web`.``

## Failures

| The CLI says                                      | The engine's failure | Tried again |
| ------------------------------------------------- | -------------------- | ----------- |
| `Authentication required` (`-32000`), or a sign-in that has ended | `auth`, and the account is signed out | no |
| A quota or rate limit (`RESOURCE_EXHAUSTED`, `429`, `quota`) | `rate_limit` | after a minute |
| `SUBSCRIPTION_REQUIRED`, or the account is restricted | `rate_limit` | no |
| A model the account's plan does not have: not among the models the CLI offers it when the conversation starts, or `Unknown model ID` | `rate_limit`, saying which of the two models the plan has | no |
| Another `-32602`                                  | `invalid_request`    | no          |
| The process ends, or does not answer              | `other`              | yes         |

## Differs from the docs

- **No setting takes out `manage_task`, `list_resources` or `read_resource`.** `disabledTools`
  and `enabledTools` are not read for them.
- **A server passed over ACP has no time limit of its own.** `timeoutSeconds` is read only in a
  `mcp_config.json`, and the workspace's is not reliable: its tools are missing at a
  conversation's first call, and after it is loaded in another process.
- **`AGY_CLI_AUTO_COMPACT_OVERRIDE` is not read by `agy acp`.** The interactive CLI reads it.

## Checked with real calls

On 2026-12-14, `agy` 1.5.30, signed in to a Google AI Ultra plan, on Gemini 4 Neon and Hydrogen:

- The main agent's own body is all of the instructions, inside `<System Prompt>`, and
  `systemPrompt.append` follows it. A load sends the new `append`, and the new MCP servers; a
  change of the agent's body is not taken by a conversation that has one.
- The calls of an answer reach the MCP server one at a time, against a server that can take them
  at once; the answer, with all of them, is in the record before the first does.
- A turn cancelled while a call runs ends at once as `cancelled`; MCP's `notifications/cancelled`
  is sent, and the call is shown to the model as cancelled. Progress notifications do not extend
  the three minutes.
- A process stopped while a call waits leaves the call with no result; loaded again, the model
  is shown it as cancelled by a restart. Nothing goes on by itself.
- A result is cut at about 10,000 characters in all, not by part.
- `/context` in the interactive CLI says both models compact at 512,000 tokens, of a window of
  1,048,576; under `agy acp`, a conversation of 196,000 tokens with the override at 100,000 was
  not compacted.
- With `SSH_CONNECTION` set, `AGY_ACP_FORCE_FILE_STORAGE=1` and a folder of its own, a CLI with no
  sign-in there answers `Authentication required`, though the host is signed in.
- Images, audio, PDF documents and video in a message are read; so is an image in a result.
