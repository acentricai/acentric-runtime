# Subagents

An actor can hand work to other actors: it **spawns** them, gives them work by message, and hears
back from them by message. Each subagent is an actor like any other, with its own conversation,
its own model and, if it has one, its own machine. It keeps going after it reports, so a
follow-up needs no second briefing.

## Listing the agents an actor may spawn

A subagent is another agent you deployed. The agent that spawns lists it under a name of its own
(an alias), by the name it was deployed under:

```ts
export default new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: 'You plan the work, and hand research to researchers.',
  subagents: {
    researcher: {
      description: 'Looks a question up on the web and reports back.',
      create: () => ({ model: { provider: 'anthropic', id: 'claude-sonnet-5-5' } }),
    },
  },
});
```

`agent` is the deployed agent's name, the alias without it. The model is told each subagent's
`description`, and decides when to spawn one. It gets two tools:

- `spawn_agent` (`agent`, `name`, `params`) creates one, idle, under a name the model chooses.
- `message_agent` sends it work, and anything after: a change, a question.

A subagent's answer reaches the spawning actor as a notice in its mailbox, which wakes it. A
subagent talks only to the actor that spawned it (as `parent`), and to its own subagents:
messages go up and down, never across. `stop` with a subagent's name stops it and everything it
started.

## What a subagent is created with

Every subagent has a `create`, which gives it its model: a provider has no default model, as an
actor created through the API has to name one. Whatever else `create` leaves out, the subagent
gets the spawning actor's model accounts, and, when its agent has `machine: true`, the spawning
actor's machine, in the same directory. `schema` and `create` let you decide, from what the
model gives and from the spawning actor's context:

```ts
subagents: {
  deep_researcher: {
    agent: 'researcher',
    description: 'For questions that need a long look.',
    schema: z.object({ topic: z.enum(['legal', 'technical']) }),
    create: ({ topic }, context) => ({
      model: { provider: 'anthropic', id: 'claude-opus-5-5', reasoning: 'high' },
      machine: null,
      configuration: { topic, for: context.actor.name },
    }),
  },
},
```

`schema` is what the model fills in, as `params`, when it spawns one. `create` returns:

| Field           | Left out                                                                  |
| --------------- | ------------------------------------------------------------------------- |
| `model`         | Required, with `provider` and `id`. `reasoning` is `medium` when left out. |
| `configuration` | None: the subagent's own schema fills in its defaults.                    |
| `machine`       | The spawning actor's machine, directory and variables. `null` gives it none. |
| `secrets`       | The subagent's agent's own.                                               |
| `mcps`          | None. `inheritMcps: true` (or a list of names) gives it the spawning actor's, whose headers stay sealed. |

What it returns is checked as a creation is: the model against the agent's providers, the
configuration against its schema. One deployed agent can be listed more than once, each under
its own alias, such as a quick researcher and a thorough one.

## Seeing them

`GET /v1/actors/{actor}/subagents` lists the actors an actor spawned, and
`GET /v1/actors?parent=<actor>` the same. Each one's conversation is read as any actor's.
