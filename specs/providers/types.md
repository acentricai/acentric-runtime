# Types

Each provider is one record, a `provider.Provider`, that its adapter writes once: Anthropic's is
in `internal/provider/anthropic/describe.go`. Its models are inside it, and each model's
reasoning is inside the model. The engine reads the whole record and nothing else about a
provider. The API returns a part of it. Each provider's page lists its record's values.

## A provider

The whole record. `id`, `name`, `auth`, `webSearch` and `models` are also in the API; the rest is
the engine's only.

```shape provider.Provider
id                      string                `anthropic`, `openai`, `chatgpt`, `fireworks`, `claude`
name                    string                To show
auth                    ProviderAuth          How an account gets in
plan                    boolean               Its calls are a share of a subscription, not charged by the token
webSearch               boolean               It searches the web itself. An agent that searches, on a provider that does not, is given the server's search, and is refused while the server has none
format                  string                The shape its answers are stored in. Another provider's answers are sent to it as what they said and the tools they called, without their reasoning
callIDs                 regexp                What a tool call ID sent to it must match; another's that does not is sent as a new one. None is `^[A-Za-z0-9_-]{1,64}$`
needsSQLite             boolean               It keeps sign-ins or sessions only one SQLite server holds: a server on Postgres that turns it on does not start
renewBefore             duration              How long before an access token ends it is renewed; none when its accounts have none
signedOutOnAuthFailure  boolean               A call refused as unauthorised signs the account out, until it is signed in again
compaction              provider.Compaction   How its conversations are made shorter
cache                   provider.Cache        How it caches what a call sent
models                  provider.Model[]      The only models an actor of it can be given. Any other is refused, `400 invalid_request`
```

```shape ProviderAuth
type            "api_key" | "sign_in"                     With a key, or by signing in to a plan
customBaseUrl?  boolean                                   An account may send its calls somewhere other than the provider's own API
flow?           "callback_url" | "code" | "device_code"   How a sign-in is completed
```

## A model

One of a provider's `models`. `id`, `name`, `contextWindow`, `maxOutput`, `input` and `price` are
also in the API; the rest is the engine's only.

```shape provider.Model
id             string
name           string                                  To show
contextWindow  number                                  Tokens
maxInput       number                                  The most tokens it reads, when less than `contextWindow`
maxOutput      number                                  The most it writes in one answer; none when its provider does not say. A call may write as much, unless it asks for less
input          ("text" | "image" | "file")[]           An image or file goes only to a model that takes it; to another it is a line saying it was left out
price          ModelPrice | null                       Null when not known: its calls then have no cost
levels         { low, medium, high, xhigh, max: string }  What each of the engine's reasoning levels is sent as
reasoning      provider.Reasoning                      What keeps its reasoning good
```

## A model's reasoning

```shape provider.Reasoning
kept          boolean                           Its reasoning is sent back to it, and it reasons on from it
boundTo       ("instructions" | "tools" | "webSearch" | "account")[]  After one of these changes, the reasoning before is no good. Every earlier message is bound too, on a model bound at all, and the engine never edits one
onMismatch    "refused" | "dropped" | "stale"   What the provider does with reasoning sent after such a change: fails the call with `stale_reasoning`; throws it away; or either, or reads it as if nothing changed
readableFrom  string[] | null                   Models whose reasoning it reads after a switch, itself among them; another's is dropped, unbilled. Null is any
levelInPlace  boolean                           A level is changed by the provider's message at the end of the conversation, and calls keep the level they had; otherwise calls are sent with the new level
toolsInPlace  boolean                           Tools are given by the provider's message at the end of the conversation, and taken away by each call's choice of tools; calls keep the tools they had
```

Of `boundTo`, `instructions` is the system prompt as sent; `tools` is the tools offered, by
their whole definitions; `webSearch` is whether the provider's own search is offered; `account`
is the account a call is made with.

## A provider's compaction

```shape provider.Compaction
mode              "older" | "all" | "inside" | "summary"
readable          boolean                                 What its own compaction leaves can be read as text, and sent to another provider as a summary
keptAtTurnChange  boolean                                 The part kept after its compaction starts where the model's turn and another's change over
```

| `mode`    | Who compacts                | What stands for what came before                        |
| --------- | --------------------------- | ------------------------------------------------------- |
| `older`   | the provider, when asked    | its block, before the newer part the engine keeps       |
| `all`     | the provider, when asked    | its item, standing for the whole conversation           |
| `inside`  | the provider, when it will  | its own copy of the conversation; the engine never does |
| `summary` | the engine, with the model  | a summary in a user message, before the newer part kept |

A compaction's `kind` in the API is the `mode` that made it: `older`, `all` or `summary`.

## A provider's cache

```shape provider.Cache
marked  boolean  Each call says where what it caches ends; otherwise the provider decides
chosen  boolean  A call may name one of its model's retentions, and one the model does not have is `invalid_request`; otherwise every call has the first
```

How long an entry is kept, and what writing it costs, are each model's: its price's
`cacheWrites`.

## A model's price

US dollars a million tokens. Every call's cost is worked out from these, a plan's too: a plan's
call costs what the same call through the API would. A call with tokens of a kind that has no
price has no cost. The price is in the API as it is.

```shape ModelPrice
input         number              A token read
output        number              A token written, reasoning among them
cacheRead?    number              A token read from the cache
cacheWrites?  CacheWritePrice[]   A token written to the cache, at each of the model's retentions. The first is a call's when it asks for none
longContext?  LongContextPrice[]  Dearer prices for the whole of a call whose prompt is long, lowest `over` first
multipliers?  PriceMultiplier[]   What the whole of a call's cost is multiplied by, for how its answer says it was served
```

```shape CacheWritePrice
retention  string  As a call asks for it: `5m`, `1h`, `30m`, `12h`
ttl        number  Milliseconds an entry is kept after it was last written or read
price      number  A token written to be kept that long
```

```shape LongContextPrice
over          number             The prompt's size, in tokens, over which these prices are the call's
input         number
output        number
cacheRead?    number
cacheWrites?  CacheWritePrice[]
```

```shape PriceMultiplier
field  string  What the answer says it in: `service_tier`, `speed`, `inference_geo`
value  string  What it says
times  number
from?  ms      From when the answer was served; absent for always
```

Of a field's multipliers, the one of the value the answer says, and the latest `from` not after
it, applies; the call's cost is multiplied by one of each field. A field the answer does not say
is 1×. A value none names has no price, and the call no cost.

## What the API returns of it

`GET /v1/providers` returns each provider's record with only these fields. Each means what it
means in the record.

```shape Provider
id         string
name       string
auth       ProviderAuth
webSearch  boolean
models     ProviderModel[]
```

```shape ProviderModel
id                string
name              string
contextWindow     number
maxOutputTokens?  number                         The model's `maxOutput`; absent when its provider does not say
input             ("text" | "image" | "file")[]
price?            ModelPrice                     Absent when not known
```

## An account

The API's own: a way in to a provider, with a key or by signing in.

```shape Account
id          string                                         `acc_…`
provider    string
name        string                                         Unique among every provider's accounts
credential  "api_key" | "access_token" | "local_sign_in"   Its kind; the credential itself is sealed and never given back
baseUrl     string | null                                  Where its calls go; null for the provider's own
signIn      AccountSignIn | null                           A plan's; null for a key's
default     boolean                                        Its provider's default. A provider has one, while it has accounts
actors      number                                         Actors that are not archived using it. While any do, it is not deleted
createdAt   ms
```

```shape AccountSignIn
email       string | null  Who signed in, when the plan says
signedOut?  string         Why the plan signed it out; absent once it is signed in again
```

## A sign-in

```shape SignIn
id         string                                    `sin_…`
provider   string
flow       "callback_url" | "code" | "device_code"
url        string                                    Where the person signs in
userCode   string | null                             The code to type there, for `device_code`
account    string | null                             The account signed in again; null for a new one
expiresAt  ms                                        Until when it can be completed; kept in the server's memory only
```
