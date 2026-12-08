# Schedules

Every actor's model has a `schedule` tool: it sets something for its later self, at a time,
after a while, or on a cron. When it fires, the actor is woken with a notice in its mailbox. It
is how an agent follows up tomorrow, checks a deploy in ten minutes, or does something every
morning.

## What it can schedule

- **A note**: what the model wrote for its later self. It wakes the actor when it fires.
- **A script** (`code`), for an actor with no machine: it runs as the `code` tool's scripts do,
  and wakes the actor only when it returns something (anything but `null`, `undefined` or
  `false`). A check that finds nothing stays quiet, and costs no call of the model.
- **A command** (`bash`), for an actor with a machine: it runs on the machine, and wakes the
  actor when it prints something, or fails. A command that exits `0` and prints nothing stays
  quiet.

## When

- `in`: after so many seconds.
- `at`: at a time (ISO 8601).
- `cron`: on a 5-field cron `expression`, in a time zone (`tz`), at most `maxRuns` times when it
  has them. A script or command on a cron that fails three times in a row is stopped, and the
  actor told why; one that reaches `maxRuns` tells it so once, quietly.

## What it is

A schedule is a task, `t1`, `t2`, ... of the actor's, stored like everything else, so it
survives a restart. `stop` with its ID takes it back. `GET /v1/actors/{actor}/tasks` lists an
actor's tasks, its schedules among them, and `POST /v1/actors/{actor}/tasks/{task}/stop` stops
one from outside.
