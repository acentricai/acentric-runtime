# Limits, and how large a server to run

What holds one server back, and what to give it. One server is the whole of it: it keeps
everything in one database, and two servers never share one
([deploy/README.md](../../deploy/README.md)). A server that has outgrown its machine is given a
larger one. This engine has not been measured under load yet: what follows is what holds it back,
in the order it does, not numbers of its own.

## What holds a server back, in order

1. **`ACENTRIC_MAX_TURNS`, 1,000 without it.** It is how many actors are in a turn at once; the
   rest wait their turn, in order. A turn mostly waits for its model, so this, not the machine, is
   what holds a server back first when it is too low. Lower it for a small machine.
2. **The disk.** Each step of a turn is committed to the database before the next, and each
   commit waits for the disk to say it is written. A disk that answers faster (a local NVMe disk,
   or io2 in place of gp3 on AWS) lets more turns through.
3. **Agents' code**, which runs in `ACENTRIC_CODE_PROCESSES` workerd processes (2 without it, up
   to 64), each with all of its isolates on one thread: give it more for agents whose tools work
   hard in their code rather than wait.
4. **CPU,** after that.

## What it takes

- **The server** itself: a few hundred megabytes, more with many actors in a turn at once.
- **Each workerd process**: its own runtime, and what agents' code holds.
- **Each Claude session** (on a server with `ACENTRIC_CLAUDE=on`): a Claude Code process of a few
  hundred megabytes for each actor in a turn on a Claude plan, at most `ACENTRIC_CLAUDE_SESSIONS`
  (one per 600 MB of the machine's memory, 2 at least, without it).
- **The disk**: the database, the images and files of conversations, and its own backups (each
  about the size of the database and those files), with room for a backup and a tenth more free.

2 CPUs and 4 GB, as the recipes start with, is enough to begin; watch the metrics
(`acentric_turns_*`, `acentric_model_call_duration_seconds`, the process's own) and the disk, and
give it more when turns wait.

## Limits of the API

| What                                | Limit                    |
| ----------------------------------- | ------------------------ |
| Actor input JSON, including inline recordings | 51 MiB |
| Source video | MP4 or WebM, up to 50 MiB after base64 encoding, 24 hours, 8,192 pixels per side and 36 megapixels |
| Video decoding per server | 2 concurrent reads, 30 seconds of processing per read |
| One video read | 120 seconds, 60 fps, 120 frames and 24 MiB of JPEG output |
| Each output frame | 4 megapixels, up to 4,096 pixels per side |
| Other JSON requests, including deployments | 25 MiB |
| A chunk of a file to or from a machine | 8 MiB                 |
| A script of `code`                  | 64 MiB of memory, 10,000 calls, 16 at once |
| A command's output kept             | 256 MiB, then it is stopped |
| Images `show` gives the model       | 5 a command, 5 MiB each  |
| An actor's store                    | 10 MiB                   |
