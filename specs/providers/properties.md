# Properties

What the engine knows of each provider and each of its models, declared once in the provider
module and read from nowhere else. The harness keeps the conversation and decides nothing about
a provider: it reads these. They are internal; the API shows only what [Types](types.md) has.

## Provider

```shape ProviderRules
format           string           The shape its answers are kept in: `anthropic-messages`, `openai-responses`, `fireworks-responses`
callIds          string           The pattern a tool call ID it is sent must match; another provider's IDs that do not are given new ones
chargedPerToken  boolean          Its calls cost money by the token; false for a plan, whose use is a share of a subscription
needsSQLite      boolean          It keeps sign-ins or sessions only one SQLite server can hold, so it is refused on Postgres
renewBefore?     number           Milliseconds before an access token ends that it is renewed
signedOutOnAuthFailure  boolean   A call refused as unauthorised means the account's sign-in has ended: it is kept signed out until it is signed in again
compaction       CompactionRules  How its conversations are made shorter
cache            CacheRules       How it keeps what a call sent, for a later call that starts the same
models           ModelRules[]     Its models' rules, by the catalog's IDs
other            ModelRules       The rules of a model it has that is not in `models`
```

They are declared in `internal/provider`, by each provider's adapter, as its `Rules()`.

## Model

```shape ModelRules
id         string                    The model's ID, as in the catalog
maxInput?  integer                   The most tokens it reads, when that is less than its `contextWindow`
levels     LevelMap                  What each of the engine's reasoning levels is sent as
reasoning  ReasoningRules            What its reasoning needs to stay good
```

```shape LevelMap
low     string  Sent for `low`; empty when nothing is sent
medium  string  Sent for `medium`
high    string  Sent for `high`
xhigh   string  Sent for `xhigh`
max     string  Sent for `max`
```

## Reasoning

```shape ReasoningRules
kept           boolean                             It is sent back with each answer and the model uses it
boundTo        string[]                            What it is tied to: after one of these changes, what came before is no good
onMismatch?    "refused" | "dropped" | "stale"     What the provider does with reasoning sent after such a change; none when it is bound to nothing
readableFrom?  string[]                            The models whose reasoning it reads after a switch to it; another's it drops, unbilled
levelInPlace   boolean                             Its level can be changed by a message in the conversation, keeping the reasoning
toolsInPlace   boolean                             It can be given tools by a message in the conversation, and have tools taken from what it may call by the call's choice of tools, keeping the reasoning
```

A binding is one of `instructions` (the system prompt, as sent), `tools` (the tools offered,
by their whole definitions), `webSearch` (whether the provider's own web search is offered) and
`account` (the account the call is made with).

`onMismatch` is what reasoning sent after a change meets: `refused` is a failure
(`stale_reasoning`), `dropped` is thrown away without a word, and `stale` is that the
provider may refuse it or may let the model read it, billed, as if nothing changed. Every
earlier message is bound too, on every model that binds at all: the engine never edits one.

## Compaction

```shape CompactionRules
mode               "older" | "all" | "inside" | "summary"  Who compacts, and what is kept (see [Compaction](compaction.md))
summaryReadable    boolean                                 What it compacts to can be read as text, so another provider can be sent it as a summary
keptAtTurnChange   boolean                                 The part kept after it starts where the model's turn and another's change over
```

## Cache

```shape CacheRules
retentions  CacheRetention[]  How long it can be asked to keep what it caches, the one a call has when it asks for none first
marked      boolean           A call says where what it caches ends; otherwise the provider decides
chosen      boolean           A call can ask for any of the retentions, by its name
```

```shape CacheRetention
name?   string   How a call asks for it, such as `1h`; none when it cannot be asked for
ttl?    number   Milliseconds an entry is kept after it was last written or read; none when the provider says no time
write   number   What a token written to the cache costs, as a multiple of the model's input price at the call's size
```

A token read from the cache costs the model's `cacheRead` price, whatever the retention. A
retention's `write` is what the catalog's `cacheWrite` is for the first, and `cacheWrite1h` for
Anthropic's `1h` and OpenAI's `12h`. Where the retentions are `chosen`, a call names the one it
wants, and a name the provider does not keep is an `invalid_request` failure; a call that names
none has the first. The engine names none yet, so every call has the first.
