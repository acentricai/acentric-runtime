# Compaction

A conversation that grows too long for its model is made shorter. Each provider declares how,
as its [CompactionRules](properties.md#compaction). The engine decides when to compact, and
reads what to do from those rules.

## Modes

| Mode      | Providers         | Who writes it                     | What stands for the older part            | Reasoning after it |
| --------- | ----------------- | --------------------------------- | ----------------------------------------- | ------------------ |
| `older`   | Anthropic         | the provider, asked in a call     | one signed block, with the newer turns kept after it | kept |
| `all`     | OpenAI, ChatGPT   | the provider, asked in a call     | one sealed item, with the user's newest messages kept before it | kept |
| `inside`  | Claude plan       | Claude Code, on its own           | Claude Code's own summary                 | dropped            |
| `summary` | Fireworks         | the actor's model, as plain text  | a summary in a user message               | dropped, on a bound model |

| Provider  | Summary readable | Kept part starts at a turn change |
| --------- | ---------------- | --------------------------------- |
| Anthropic | yes              | yes                               |
| OpenAI    | no               | no                                |
| ChatGPT   | no               | no                                |
| Claude    |                  |                                   |
| Fireworks |                  |                                   |

A readable summary can be sent to another provider as text. An unreadable one is passed over
after a switch: the engine sends an earlier compaction it can use, or the whole conversation.

## When

### A conversation is compacted at 80% of what its model reads

The threshold is 80% of what the model reads: its `contextWindow`, or its `maxInput` when that
is less. A model with no window declared is taken as 200,000 tokens. OpenAI's models read
922,000 of their 1,050,000, so a ChatGPT conversation is compacted at 737,600. An agent can set
its own threshold for a model.

### A model with a dearer long context is compacted before it

When a provider charges by the token, and the model's price rises above a number of input
tokens that is less than the threshold, the conversation is compacted at that number instead.
Haiku 5.5 is compacted at 100,000 tokens, and OpenAI's models at 272,000. A plan is not charged
by the token, so this does not apply to the ChatGPT and Claude plans.

### The newest 20,000 tokens are kept

In `older` and `all` modes, about the newest 20,000 tokens are kept as they are. An agent can set
its own number.

### A call too long for its model compacts once and is sent again

When a provider says a call is longer than its model reads, the conversation is compacted and
the call is sent once more. A provider that compacts on its own (`inside`) has nothing for the
engine to compact, so the turn fails.

### A provider's compaction that writes nothing falls back to a written summary

When the provider's own compaction writes nothing, or the call is too long for it, the engine
asks the actor's model for a written summary instead. It tries three times, each time asking
for a shorter summary.

## What each mode needs

### Anthropic's kept part starts where the speaker changes

The newer turns kept after an `older` block start where the model's turn and the other side's
turn change over. The kept part never starts at a tool result, and never inside an earlier
compaction. Otherwise, Anthropic joins the first kept message to the block, and the reasoning in
the kept turns fails its check.

### Anthropic's compaction call is the actor's own call

The compaction call has the same model, instructions and tools as the actor's calls, so the
reasoning in the kept turns stays good. Reasoning from before a change of instructions or tools
is already dropped, so it cannot fail.

### OpenAI's compaction is the whole conversation

OpenAI is sent the whole conversation and returns one sealed item. The item is kept after the
user's newest messages, and stands for everything else.

### A written summary moves the reasoning mark

On a bound model, a written summary drops the reasoning of every answer before it (see
[Reasoning](reasoning.md)).
