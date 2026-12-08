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
defaultModel  string                The model an actor gets when it names none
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
images      boolean                                  It takes images
files       boolean                                  It takes files
compaction  "older" | "all" | "inside" | "summary"   How it makes a long conversation shorter
```

## ProviderModel

```shape ProviderModel
id                string      The model's ID
name              string      Its name, to show
contextWindow?    number      The most tokens it reads
maxOutputTokens?  number      The most it writes
input?            string[]    What it takes: `text`, `image`, `file`
price?            ModelPrice  What its calls cost; absent when it is not known
```

### An image or file goes only to a model that takes it

An image or a file is sent to a model only when its provider takes that kind, in
`capabilities`, and the model does too, in `input`. A model with no `input` takes what its
provider does. Otherwise it is sent as a line of text that says it was left out, and the
model's instructions do not say it can look at images.

## ModelPrice

US dollars a million tokens. A call's cost is worked out from its model's price, a plan's call
too. A call with tokens of a kind that has no price here has no cost.

```shape ModelPrice
input          number       A token it reads
output         number       A token it writes
cacheRead?     number       A token read from the cache
cacheWrite?    number       A token written to the cache
cacheWrite1h?  number       A token written to the cache for an hour
above?         PriceTier[]  Dearer prices for a long prompt, lowest first
```

## PriceTier

The prices of the whole of a call whose prompt is over a size.

```shape PriceTier
inputTokens    number  The size the prompt is over
input          number  A token it reads
output         number  A token it writes
cacheRead?     number  A token read from the cache
cacheWrite?    number  A token written to the cache
cacheWrite1h?  number  A token written to the cache for an hour
```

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
