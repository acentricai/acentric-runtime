# Reasoning

An answer can carry the model's reasoning. The model writes better later answers when it reads
its own earlier reasoning. So every answer is kept with its reasoning, and the reasoning is sent
back whenever it is still good. When reasoning is still good is the provider's rule, declared
for each model as its [ReasoningRules](properties.md#reasoning). The engine acts only on those
rules.

## What each model declares

| Model                      | Kept | Bound to                                  | After a change | Reads reasoning of            |
| -------------------------- | ---- | ----------------------------------------- | -------------- | ----------------------------- |
| `claude-fable-5-2`         | yes  | instructions, tools, webSearch, account   | dropped        | Fable 5.2, Opus 5.5, Sonnet 5.5, Haiku 5.5 |
| `claude-opus-5-5`          | yes  | instructions, tools, webSearch, account*  | dropped        | Opus 5.5, Sonnet 5.5, Haiku 5.5 |
| `claude-sonnet-5-5`        | yes  | instructions, tools, webSearch, account   | dropped        | Sonnet 5.5, Haiku 5.5         |
| `claude-haiku-5-5`         | yes  | instructions, tools, webSearch, account   | dropped        | Haiku 5.5                     |
| `gpt-6.2-astra`            | yes  | instructions, tools, webSearch, account   | dropped        | Astra, Sol, Luna              |
| `gpt-6.2-sol`              | yes  | instructions, tools, webSearch, account   | dropped        | Sol, Luna                     |
| `gpt-6.1-terra`            | yes  | none                                      |                | Terra, Luna                   |
| `gpt-6-luna`               | yes  | none                                      |                | Luna                          |
| Fireworks models           | yes  | none                                      |                | any                           |

The Claude plan's models are Anthropic's and declare the same, but Claude Code keeps that
conversation. It does not ask for thinking after a change to be dropped, so there Fable 5.2
refuses it, and the others are `stale`. ChatGPT's models are OpenAI's and declare the same.

\* Anthropic does not list Opus 5.5 as bound to its account. It is declared bound anyway,
because that is the safe answer: losing reasoning costs some tokens, while sending reasoning that
is no good costs a failure or a worse answer.

## What the engine does with them

### Reasoning goes only to the provider that wrote it

An answer from another provider is sent as what it said and the tools it called, without its
reasoning. Each provider counts as its own here, even when two share a format: Anthropic and the
Claude plan, and OpenAI and ChatGPT.

### A change to what reasoning is bound to drops the reasoning before it

When a call's instructions, tools, web search or account differ from the last call's, and the
model is bound to that part, the earlier answers are sent without their reasoning. The engine
keeps a mark of where reasoning starts being good. This mark only moves forward, so reasoning
that was dropped once is never sent again.

### A switch of provider drops the reasoning before it

When an actor moves to another provider, the reasoning of earlier answers is not sent again, even
after it moves back.

### A change of tools is made in place where the model takes it

On a model with `toolsInPlace`, a call goes on being sent with the tools its calls were sent
with, so the reasoning bound to them stays good. A tool offered now that the model was not
given, or was given as it was before, is given by the provider's own message at the end of the
conversation. A tool no longer offered is left out of what the call lets the model call. This
lasts until the instructions or web search change, or the actor moves to another provider.
Then the call is sent with the tools offered now. After a compaction, a tool given in the part
compacted is given again.

### A switch of model within a provider changes nothing

The engine sends the same history. A model that cannot read another model's reasoning drops it,
without a failure and without billing it. Switching back reads it again.

### A refused call is sent once more without the reasoning

On a model that refuses reasoning after a change, a `stale_reasoning` failure moves the mark to
the end of the conversation and sends the call once more. A second refusal fails the turn.

### A summary the provider did not write drops the reasoning before it

On a bound model, a written summary moves the mark to the end, because the summary edits what
came before. A provider's own compaction keeps the mark where it is (see
[Compaction](compaction.md)).

### A change of level keeps the reasoning where the model allows it

On a model whose level can change in place, the change is added as a message at the end of the
conversation. Calls are still sent with the level they started with, so nothing earlier changes.
On any other model, the call is sent with the new level.

## Levels

The engine has five levels: `low`, `medium`, `high`, `xhigh` and `max`. Each model's
[LevelMap](properties.md#model) says what each level is sent as.

| Models                     | low   | medium | high  | xhigh | max   | In place                        |
| -------------------------- | ----- | ------ | ----- | ----- | ----- | ------------------------------- |
| Anthropic's four           | low   | medium | high  | xhigh | max   | yes: a `system` message that sets the effort |
| OpenAI's four              | low   | medium | high  | xhigh | max   | yes: a `configuration_update` item |
| ChatGPT                    | low   | medium | high  | xhigh | max   | no                              |
| Claude plan                | low   | medium | high  | xhigh | max   | no                              |
| `deepseek-v4p1-flash-1017` | low   | high   | high  | high  | max   | no                              |
| Other Fireworks models     | low   | high   | high  | max   | max   | no                              |

No level turns reasoning off. Every model in the catalog reasons at every level.
