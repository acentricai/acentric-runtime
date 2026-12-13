# Engine

What the engine does with a provider's [object](types.md#a-provider) that no field
says. Everything else a field says is all there is to it.

## Reasoning

### Reasoning is sent from a mark on

Each actor has a mark: where its reasoning starts being good. Every answer before it is sent
without its reasoning. The mark only moves forward, to the end of the conversation, so reasoning
left out once is never sent again. It moves when:

- a part of the call the model's reasoning is `boundTo` differs from the last call's;
- the actor moves to another provider, even when it later moves back;
- the engine writes a summary, on a model bound to anything;
- the provider refuses reasoning with `stale_reasoning`. The call is sent once more, and a
  second refusal fails the turn.

A switch of model within a provider leaves the mark in place. The OpenAI API and ChatGPT adapters use `readableFrom` to filter individual answers before replay.
A provider's own compaction moves nothing.

### In place, a call keeps what it was sent with

On a model with `levelInPlace` or `toolsInPlace`, calls go on being sent with the level, or the
tools, the conversation's first call had, and the change is the provider's message at the
conversation's end. A tool given in place, and then offered as it was before, is given again.
This lasts until the instructions or web search change, or the actor moves to another provider:
then calls are sent with what they offer now. After a compaction, a tool given in the part
compacted is given again.

## Compaction

### A conversation is compacted at 80% of what its model reads

Of the model's `maxInput`, or its `contextWindow`. An agent can set its own threshold for each
model.

### A dearer long context is not reached

On a provider that is not a `plan`, a model whose `longContext` starts below the threshold is
compacted at its first `over` instead.

### The newest 20,000 tokens are kept

About the newest 20,000 tokens are kept as they are: after an `older` block or a summary, and,
of `all`, the user's messages among them, before its item. An agent can set its own number.

### A compaction of the provider's own that leaves nothing is written instead

When the provider's own compaction leaves nothing, or the conversation is too long for it, the
model is asked for a summary. It is asked three times at most, each for a shorter one.

### A call too long for its model compacts once

When a provider says a call is longer than its model reads, the conversation is compacted and
the call sent once more. On a provider that compacts `inside`, the turn fails.

### A compaction another provider cannot read is passed over

After a switch, a compaction of a provider whose compaction is not `readable` is not sent: the
engine sends the latest one it can, or the whole conversation, folded into summaries a window at
a time when it is longer than the model reads.
