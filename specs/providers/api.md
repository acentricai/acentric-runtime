# API

The routes of providers, accounts and sign-ins. Each says who may call it, what it takes, what
it answers, how it fails, and what it must do.

## Providers

### GET /v1/providers

Lists the providers this server has turned on.

Who may: anyone signed in: the owner, or any API key.

```response 200 ProviderListResponse
items  Provider[]  Every provider turned on
```

```errors
401  unauthorized  No session or key
```

#### Only the providers turned on are listed

`chatgpt`, `claude` and `antigravity` are off unless the server turns them on (`ACENTRIC_CHATGPT=on`,
`ACENTRIC_CLAUDE=on`, `ACENTRIC_ANTIGRAVITY=on`). Off, they are not listed, and cannot be read or signed in to.

### GET /v1/providers/{provider}

Reads one provider. With `?account=acc_…` on ChatGPT, returns only supported models
listed for that account. This query requires the owner or `accounts:manage`. Refresh
when changing accounts. The unfiltered route remains the server catalog.

Who may: anyone signed in: the owner, or any API key.

```path
provider  string  The provider's ID
```

```response 200 Provider
```

```errors
401  unauthorized  No session or key
400  invalid_request  Account filter empty, unsupported or for another provider
403  forbidden  No permission to manage the selected account
404  not_found  No enabled provider or selected account has the ID
422  provider_failed  The account needs sign-in or the catalog request was refused
503  unavailable  The live catalog could not be loaded
```

## Accounts

### POST /v1/accounts

Adds an account to a provider that takes an API key. A plan's account is made by signing in
instead.

Who may: the owner, or a server key with `accounts:manage`.

```body CreateAccountRequest
provider  string   The provider's ID
name      string   Unique among all accounts
apiKey    string   Checked with the provider before it is kept
baseUrl?  string   Where its calls go, for a provider that allows another (`auth.customBaseUrl`)
default?  boolean  Make it the provider's default
```

```response 201 Account
```

```errors
400  invalid_request  `name` is empty
400  invalid_request  `apiKey` is empty
400  invalid_request  The provider signs in instead of taking a key
400  invalid_request  `baseUrl` for a provider that takes none
400  invalid_request  `baseUrl` is not an http or https URL with a host
401  unauthorized     No session or key
403  forbidden        The key may not manage accounts
404  not_found        No provider has the ID
409  name_taken       Another account has the name
422  provider_failed  The provider refused the key
503  unavailable      The provider could not be reached
```

#### Nothing is kept unless the provider takes the key

The key is checked with the provider first, at `baseUrl` when there is one. A key it refuses is
`422 provider_failed`; a provider that cannot be reached, or is overloaded, `503 unavailable`;
and one that says the request is not one it takes, `400 invalid_request`.

#### A base URL is kept without a slash at its end

#### An account made the default takes it from the one that was

With `default: true` the new account is the provider's default, and the one that was is not.

### GET /v1/accounts

Lists the accounts, newest first.

Who may: the owner, or a server key with `accounts:manage`.

```query
provider?  string  Only the accounts of this provider
limit?     number  How many to a page: 50 without it, 200 at most
cursor?    string  The `nextCursor` of the page before
```

```response 200 AccountListResponse
items       Account[]       Newest first
nextCursor  string | null   The next page's cursor; null on the last page
```

```errors
400  invalid_request  `limit` is not a positive whole number
400  invalid_request  `cursor` is not one this list gave
401  unauthorized     No session or key
403  forbidden        The key may not manage accounts
```

#### Accounts come newest first

#### A provider's accounts are listed alone

With `provider`, only that provider's accounts are listed.

#### The list comes in pages

A page has at most `limit` accounts. `nextCursor` gives the next page, and is `null` on the
last one.

### GET /v1/accounts/{account}

Reads one account.

Who may: the owner, or a server key with `accounts:manage`.

```path
account  string  The account's ID, `acc_…`
```

```response 200 Account
```

```errors
401  unauthorized  No session or key
403  forbidden     The key may not manage accounts
404  not_found     No account has the ID
```

### PATCH /v1/accounts/{account}

Changes an account. A field left out is left as it is.

Who may: the owner, or a server key with `accounts:manage`.

```path
account  string  The account's ID, `acc_…`
```

```body UpdateAccountRequest
name?     string          Unique among all accounts
apiKey?   string          A new key
baseUrl?  string | null   A new base URL; `null` for the provider's own
default?  true            Make it the provider's default
```

```response 200 Account
```

```errors
400  invalid_request  `name` is empty
400  invalid_request  `apiKey` is empty
400  invalid_request  `apiKey` or `baseUrl` for an account signed in to a plan
400  invalid_request  `baseUrl` for a provider that takes none
400  invalid_request  `baseUrl` is not an http or https URL with a host
400  invalid_request  `default` is `false`
401  unauthorized     No session or key
403  forbidden        The key may not manage accounts
404  not_found        No account has the ID
409  name_taken       Another account has the name
422  provider_failed  The provider refused the key
503  unavailable      The provider could not be reached
```

#### A new key or base URL is checked before anything changes

The provider is asked again, with the new key or the one kept, at the new base URL or the one
kept. When it refuses, nothing of the change is kept, the name neither.

#### A null base URL goes back to the provider's own

#### A default is moved, never taken away

`default: true` makes the account the provider's default. `default: false` is refused: making
another account the default is how one stops being it.

### DELETE /v1/accounts/{account}

Deletes an account.

Who may: the owner, or a server key with `accounts:manage`.

```path
account  string  The account's ID, `acc_…`
```

```response 204
```

```errors
401  unauthorized  No session or key
403  forbidden     The key may not manage accounts
404  not_found     No account has the ID
409  conflict      An actor that is not archived uses it
422  provider_failed  Local account deleted but remote sign-out could not be confirmed
```

#### Deleting a plan's account signs it out

The server asks the plan to revoke the renewable session. If this cannot be confirmed,
the account stays deleted locally and the response advises disconnecting the app at the provider.

### A provider's first account is its default

### Deleting the default makes the newest left the default

## Sign-ins

A sign-in makes an account of a plan, or signs one in again. The person opens its `url`, signs in
with the plan, and the sign-in is completed with what the plan gave back.

### POST /v1/sign-ins

Starts a sign-in: for a new account, with `provider` and `name`, or for an account to sign in
again, with `account` alone.

Who may: the owner, or a server key with `accounts:manage`.

```body StartSignInRequest
provider?  string   The plan's provider, for a new account
name?      string   The new account's name
default?   boolean  Make the new account the provider's default
account?   string   The account to sign in again
```

```response 201 SignIn
```

```errors
400  invalid_request  Neither `provider` and `name`, nor `account`
400  invalid_request  `account` with `provider` or `name`
400  invalid_request  The provider takes a key instead of signing in
401  unauthorized     No session or key
403  forbidden        The key may not manage accounts
404  not_found        No provider has the ID
404  not_found        No account has the ID
```

#### A sign-in for an account names it

Its `account` is the account's ID, and `null` for a new account.

### GET /v1/sign-ins/{signIn}

Reads a sign-in that is not completed yet.

Who may: the owner, or a server key with `accounts:manage`.

```path
signIn  string  The sign-in's ID, `sin_…`
```

```response 200 SignIn
```

```errors
401  unauthorized  No session or key
403  forbidden     The key may not manage accounts
404  not_found     No sign-in has the ID, or it expired or ended
```

### POST /v1/sign-ins/{signIn}/complete

Completes a sign-in with what the plan gave back, as its `flow` asks: the address the plan sent
the person back to, the code it showed, or nothing.

Who may: the owner, or a server key with `accounts:manage`.

```path
signIn  string  The sign-in's ID, `sin_…`
```

```body CompleteSignInRequest
url?   string  The address the plan sent the person back to, for `callback_url`
code?  string  The code the plan showed, for `code`
```

```response 200 Account
```

```errors
400  invalid_request  The plan says what was given is not of its kind
401  unauthorized     No session or key
403  forbidden        The key may not manage accounts
404  not_found        No sign-in has the ID, or it expired or ended
422  provider_failed  The plan refused it
503  unavailable      The plan could not be reached
```

#### A new account has the sign-in's name and default

#### A completed sign-in ends

Reading it after is `404 not_found`.

### DELETE /v1/sign-ins/{signIn}

Gives a sign-in up.

Who may: the owner, or a server key with `accounts:manage`.

```path
signIn  string  The sign-in's ID, `sin_…`
```

```response 204
```

```errors
401  unauthorized  No session or key
403  forbidden     The key may not manage accounts
404  not_found     No sign-in has the ID, or it expired or ended
```

#### The plan is told a sign-in was given up

### A sign-in expires

Ten minutes after it started, unless the plan gives it less or more. After, it is
`404 not_found`, and the plan is told it was given up.

### A wrong code can be given again

When the plan refuses what was given in a way that can be put right, such as a mistyped code,
the sign-in is kept, and the right one can be given.

### A failure that cannot be put right ends the sign-in

When the plan refuses in a way that cannot be put right, such as a code that has expired, the
answer is `422 provider_failed`, and after it the sign-in is `404 not_found`.

### Signing an account in again keeps it

The account keeps its ID, name and default, with the new credential, and is no longer signed
out.
