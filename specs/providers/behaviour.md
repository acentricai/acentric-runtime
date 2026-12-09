# Behaviour

What holds across the routes: how accounts and their defaults are kept, how a key is checked,
and how a sign-in lives.

## Accounts

### A provider's first account is its default

### A provider has one default account

At most one account of each provider is its default. Making another the default, when it is
added or changed, takes it from the one that was.

### Deleting the default makes the newest left the default

When a provider's default account is deleted, its newest account left, if any, becomes the
default.

### Account names are unique across providers

A name another account has, of any provider, is `409 name_taken`.

### A key is never given back

A key is sealed when it is kept, and no answer carries it: an account says only the kind of
credential it has.

### An account in use is not deleted

While an actor that is not archived uses an account, deleting it is `409 conflict`. The
account's `actors` says how many do.

## Checking with a provider

### A key is checked with the provider

When a key is added or changed, the provider is asked whether it takes it, and how it answers
decides the request's:

| The provider                              | The request              |
| ----------------------------------------- | ------------------------ |
| takes the key                             | goes on                  |
| refuses it                                | `422 provider_failed`    |
| cannot be reached, or is overloaded       | `503 unavailable`        |
| says the request is not one it takes      | `400 invalid_request`    |

## Sign-ins

### A sign-in expires

A sign-in can be completed until its `expiresAt`: ten minutes after it started, unless the
plan gives it less or more. After, it is `404 not_found`, and the plan is told it was given up.

### A wrong code can be given again

When the plan refuses what was given in a way that can be put right, such as a mistyped code,
the sign-in is kept, and the right one can be given.

### A failure that cannot be put right ends the sign-in

When the plan refuses in a way that cannot be put right, such as a code that has expired, the
sign-in ends: the answer is `422 provider_failed`, and after it the sign-in is `404 not_found`.

### Signing an account in again keeps it

The account keeps its ID, name and default. Its credential is the new one, and it is no
longer signed out (`signIn.signedOut`).

### A sign-in not completed is lost when the server stops

Sign-ins are kept in the server's memory only. After a restart, one is started again.

## Calls

### A call has to name its model

A provider has no model of its own to fall back on. A call that names none is `invalid_request`,
and nothing is sent. An actor always has a model, given when it is created.

## Plan providers

### Plan providers are off unless turned on

`chatgpt` and `claude` are not listed, and cannot be read or signed in to, unless the server
turns them on (`ACENTRIC_CHATGPT=on`, `ACENTRIC_CLAUDE=on`).

### Plan providers need SQLite

A server that turns a plan provider on with Postgres does not start.
