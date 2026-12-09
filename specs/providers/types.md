# Types

What the API answers with. Each is checked against the struct of the same name in
`internal/protocol`.

## Provider

```shape Provider
id            string                The provider's ID: `anthropic`, `openai`, `fireworks`, `chatgpt`, `claude`
name          string                Its name, to show
auth          ProviderAuth          How an account gets in
billing       "metered"             Each call is priced at the API's prices, a plan's too
capabilities  ProviderCapabilities  What it does itself
models        ProviderModel[]       The models it is known to have
```

## ProviderAuth

```shape ProviderAuth
type            "api_key" | "sign_in"                     With a key, or by signing in
customBaseUrl?  boolean                                   An account may send its calls elsewhere
flow?           "callback_url" | "code" | "device_code"   How a sign-in is completed
```

## ProviderCapabilities

```shape ProviderCapabilities
webSearch   boolean                                  It searches the web itself
compaction  "older" | "all" | "inside" | "summary"   How it makes a long conversation shorter
```

## ProviderModel

```shape ProviderModel
id                string      The model's ID
name              string      Its name, to show
contextWindow?    number      The most tokens it reads
maxOutputTokens?  number      The most it writes
input             string[]    What it takes: `text`, `image`, `file`
price?            ModelPrice  What its calls cost; absent when it is not known
```

### An image or file goes only to a model that takes it

An image or a file is sent to a model only when its `input` says it takes that kind. A model
the catalog does not list takes text only. Otherwise it is sent as a line of text that says it
was left out, and the model's instructions do not say it can look at images.

## ModelPrice

US dollars a million tokens. A call's cost is worked out from its model's price, a plan's call
too. A call with tokens of a kind that has no price here has no cost.

```shape ModelPrice
input         number               A token it reads
output        number               A token it writes
cacheRead?    number               A token read from the cache
cacheWrites?  CacheWritePrice[]    A token written to the cache, at each retention the model has, the one a call has when it asks for none first
longContext?  LongContextPrice[]   Dearer prices for a long prompt, lowest first
multipliers?  PriceMultiplier[]    What the whole of a call's cost is multiplied by, for how it was served
```

## CacheWritePrice

```shape CacheWritePrice
retention  string  The retention's name, as a call asks for it: `5m`, `1h`, `30m`, `12h`
ttl        number  Milliseconds an entry is kept after it was last written or read
price      number  A token written to be kept that long
```

Usage says how many tokens were written at each retention, where the provider says. Tokens it
does not tell apart were written at the first.

## LongContextPrice

The prices of the whole of a call whose prompt is over a size.

```shape LongContextPrice
over          number             The size the prompt is over, in tokens
input         number             A token it reads
output        number             A token it writes
cacheRead?    number             A token read from the cache
cacheWrites?  CacheWritePrice[]  A token written to the cache, at each retention
```

## PriceMultiplier

```shape PriceMultiplier
field  string  What the answer says it in, such as `service_tier` or `speed`
value  string  What it says, such as `priority`
times  number  What the call's cost is multiplied by
from?  ms      From when; none for always
```

The multipliers for each field the model's multipliers name are taken together: for each, the
one for the value the answer says, the latest whose `from` is not after the answer, and the
call's cost is multiplied by all of them. A field the answer does not say is 1×. A value none of
them names has no price, and the call has no cost. A plan's answers, which say nothing of how
they were served, are not multiplied.

## Account

```shape Account
id          string                                       `acc_…`
provider    string                                       The provider's ID
name        string                                       Unique among all accounts
credential  "api_key" | "access_token" | "local_sign_in"   The kind of credential it has, never the credential
baseUrl     string | null                                Where its calls go, when not the provider's own
signIn      AccountSignIn | null                         For an account of a plan; null for one with a key
default     boolean                                      The provider's default account
actors      number                                       How many actors that are not archived use it
createdAt   ms
```

## AccountSignIn

```shape AccountSignIn
email       string | null   Who signed in, when the plan says
signedOut?  string          Why the plan signed it out, until it is signed in again
```

## SignIn

```shape SignIn
id         string                                    `sin_…`
provider   string                                    The plan's provider
flow       "callback_url" | "code" | "device_code"   How it is completed
url        string                                    Where the person signs in
userCode   string | null                             The code to type there, for `device_code`
account    string | null                             The account signed in again; null for a new one
expiresAt  ms                                        When it can no longer be completed
```
