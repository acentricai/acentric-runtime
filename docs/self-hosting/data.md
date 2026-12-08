# What the server keeps, and for how long

Everything is in its folder of data (`/var/lib/acentric` in the image): a SQLite database, and
the images and files of conversations as files beside it ([backups.md](backups.md)). On Postgres,
the database is there, and the files in the folder of data.

| What                                                                                                   | Kept                        | Removed                                                                                                       |
| ------------------------------------------------------------------------------------------------------ | --------------------------- | ------------------------------------------------------------------------------------------------------------- |
| Agents, their deployments and secrets                                                                  | For as long as the agent is | With the agent (`DELETE /v1/agents/{agent}`, `?force=true` while it has actors)                               |
| Actors: their conversations, mailboxes, compactions, tasks, stores, secrets, and the images and files only they had | For as long as the actor is | With the actor, once it is archived (`DELETE /v1/actors/{actor}`), its subagents with it; or, with `ACENTRIC_RETAIN_ARCHIVED`, that long after it was archived |
| Usage: what each call of a model used and cost                                                         | For ever                    | With `ACENTRIC_RETAIN_USAGE`, that long after the call                                                        |
| The audit log                                                                                          | For ever                    | With `ACENTRIC_RETAIN_AUDIT`, that long after it was written                                                  |
| The owner's sessions                                                                                   | Until they expire           | When they expire                                                                                              |

The settings take a time such as `90d` or `12h`, from an hour to 100 years. Without them, nothing
is removed for its age. Deleting an actor is not undone; what it cost stays in the usage, and its
deletion is in the audit log.

## How it is removed

Every hour, the server removes what has had its day. What a setting removed is in the audit log,
as `retention.removed` with how many of each, and in the log as `removed old data`.

**What is removed is in the backups taken before**, until those go as well: how long you keep
backups, and copies of them, is how long what was removed is kept.

## The disk

A database gives back to the disk what is removed from it, as it goes, once it has been compacted
once. To give back what it holds, with the server stopped:

```sh
acentric-server compact
```

It writes a copy of the database as it goes, so it needs as much room free again. How it is run
in each recipe is as for `acentric-server restore` in its README.
