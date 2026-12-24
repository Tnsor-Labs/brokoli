# Generators: pipelines that make pipelines

A **generator** is a pipeline whose last step creates, updates and retires
other pipelines. Use one when how many pipelines you need, or what is in
them, follows from data: one pipeline per customer, per table, per site.

- **It is an ordinary pipeline.** Its schedule, triggers, retries, run
  history and logs are those of any pipeline. What makes it a generator is
  an `apply_pipelines` node.
- **What it makes are ordinary pipelines too**, with their own schedules,
  runs and versions. They keep their history from one generation to the next.
- **It acts for a person**: whoever last saved it, with the permissions that
  person has when it runs.

If you only need to repeat some steps for each item within one run, use
[mapping](mapping.md) instead.

This is phase 4 of [ADR-050](adr/050-dynamic-pipelines.md).

## An example

This generator reads a list of shops and makes a pipeline for each one:

```json
{
  "name": "Shop loads",
  "pipeline_id": "shops",
  "schedule": "0 5 * * *",
  "enabled": true,
  "nodes": [
    {
      "id": "shops", "type": "source_db", "name": "Shops",
      "config": {"conn_id": "crm", "query": "SELECT id, name, api_url FROM shops WHERE active"}
    },
    {
      "id": "build", "type": "code", "name": "Build",
      "config": {
        "language": "python",
        "script": "output_data = {'columns': ['key', 'pipeline'], 'rows': [{'key': r['id'], 'pipeline': {'name': 'Load ' + r['name'], 'enabled': True, 'schedule': '0 * * * *', 'nodes': [{'id': 'get', 'type': 'source_api', 'name': 'Orders', 'config': {'url': r['api_url'] + '/orders'}}, {'id': 'put', 'type': 'sink_db', 'name': 'Save', 'config': {'conn_id': 'warehouse', 'table': 'orders_' + str(r['id'])}}], 'edges': [{'from': 'get', 'to': 'put'}]}} for r in rows]}"
      }
    },
    {
      "id": "apply", "type": "apply_pipelines", "name": "Apply",
      "config": {"apply": "auto", "max_pipelines": 200}
    }
  ],
  "edges": [{"from": "shops", "to": "build"}, {"from": "build", "to": "apply"}]
}
```

## The input

`apply_pipelines` takes exactly one input, with one row for each pipeline:

| Column | Holds |
|---|---|
| `key` | What names the pipeline among its generator's, from one run to the next: text, or a whole number. Up to 200 bytes, and unique. |
| `pipeline` | The definition, in the form `POST /api/pipelines` takes: an object, or the JSON text of one. |

The key is what keeps a pipeline the same pipeline. Use something that does
not change, such as a customer's ID, not their name.

The `pipeline_id` is made for you: the generator's own, a dot, and the key
(`shops.42`). A key with characters a `pipeline_id` cannot have gets a short
digest, so two keys never share one. When a pipeline that is not this
generator's already has that `pipeline_id`, the run fails and leaves it alone.

What a definition says about its identity is not used: its `id`,
`pipeline_id`, `workspace_id` and `org_id`. A generated pipeline is always in
its generator's workspace.

## Settings

| Setting | Default | |
|---|---|---|
| `apply` | `review` | `review` lets a person decide on each change; `auto` makes the changes. |
| `max_pipelines` | 100 | The run fails when more are returned. At most 1000. |
| `max_nodes` | 500 | The most nodes in each pipeline, those inside groups included. |
| `allow_empty` | `false` | Whether no rows at all is a possible answer. |
| `run_on_input_change` | `false` | Whether it [runs when its input changes](#running-when-the-input-changes). |

An empty input usually means that a source is broken, and applying it would
retire every pipeline. So the run fails, unless `allow_empty` is set.

A pipeline can have one `apply_pipelines` node, not inside a group and not
mapped. A generated pipeline cannot itself be a generator.

## What a run does

Everything is checked first. When one definition is wrong, the run fails,
lists what is wrong with each, and changes nothing. Then, for each key:

| The key | `auto` | `review` |
|---|---|---|
| is new | creates the pipeline | creates it paused, for someone to look at and enable |
| has the same definition | does nothing, and makes no version | the same |
| has another definition | saves it as a new version | proposes it as a [change request](change-requests.md) |
| is no longer returned | retires the pipeline | the same |
| is back | resumes the pipeline | keeps it paused, for someone to enable |

- **Retiring pauses a pipeline** and marks it. Its runs and versions are
  kept, and nothing is deleted. Like any paused pipeline, it is not started
  by its schedule or by a pipeline that it depends on, unless a dependency
  has `when_paused`.
- **Pausing by hand lasts.** Whether a pipeline is enabled is taken from its
  definition when it is created. After that it is yours: a generator does not
  resume what a person paused.
- **A declined change stays declined** until the generator returns something
  else. A newer definition replaces a change still open.
- **Enabling or pausing a pipeline makes its open change out of date**, like
  any save. The next run proposes it again.
- **A failure while saving can leave some pipelines done and others not.**
  Run the generator again: what already matches is left alone.
- **The newest run counts.** When two runs overlap, the one that started
  first is refused if the other has applied.

The node's output has a row for each pipeline (`key`, `pipeline_id`, `name`,
`action`, `detail`), so a step after it can, for example, send a
notification. The run's log has a line for each change.

### When the same input gives another answer

A generator should return the same definitions for the same input. When the
step feeding `apply_pipelines` had the same settings and the same input as
last time but returned another definition, that change becomes a change
request even with `auto`, and says why. The usual cause is a date, a random
value or an unordered set in the code.

This is only checked when Brokoli can see everything the step reads: the step
has an input of its own, and its settings do not refer to variables or to the
run. Code that calls an API itself is not noticed.

## Running when the input changes

With `run_on_input_change`, a generator also runs each time another pipeline
writes something it reads. Its schedule and its other triggers still apply.

```json
{"id": "apply", "type": "apply_pipelines", "name": "Apply",
 "config": {"apply": "auto", "run_on_input_change": true}}
```

What a pipeline reads and writes is what its lineage shows: the file or table
of each source and sink. So a run starts when

- another pipeline in the same workspace succeeds,
- one of its sinks has the same file or table in lineage as one of the
  generator's sources, and
- the generator is enabled.

Some things to know:

- **Only Brokoli's own writes are seen.** Keep a schedule too when something
  else can change the source, such as a person or an application.
- **Names must match.** `orders` and `public.orders` are two tables in
  lineage. For a query, the table is the first one it names. The connection is
  not part of a table's name, so a table with the same name in another
  database also starts a run, which finds nothing to change.
- **The writer's success is what counts**, whether or not it changed any rows.
- **Several writes make few runs.** Writes that finish while the generator
  runs because of an earlier one are answered by one more run after it.
- **A generator never runs because of its own run.** If running it leads to
  the pipeline that writes its input, through a trigger dependency, a `call`
  or another such generator, that pipeline does not start it.

A generator that reads only from an API, or whose files and tables have no
name Brokoli can tell, has nothing to watch, and is refused when it is saved.

## Whose permissions

A generator acts as the person who last saved it: their name is on the
versions, change requests and audit log entries it makes. On every run, that
person must

- still have an account, and still belong to the generator's workspace;
- have `pipelines.create` when a pipeline is new, and `pipelines.edit` to
  change or retire one.

Otherwise the run fails, says whose access is missing, and changes nothing.
Someone who has the access takes the generator over by saving it.

- Pausing or resuming a generator does not take it over.
- Applying a change request to a generator, or rolling one back, is a save:
  it then acts for whoever did that.
- Saving with an API key or as an agent leaves no person to act for, so its
  runs are refused until a person saves it. An agent can propose a change to
  a generator, and the person who applies it answers for it.
- A distribution that saves pipelines another way, such as from a repository,
  decides who a generator saved that way acts for.
- A run only applies the definition that person saved. One that changed
  since the run started, or was changed outside Brokoli, is refused.

**What a generator reads decides what it makes.** Someone who can change its
source data, or a variable it uses, can influence pipelines made with its
author's permissions. Use `review` when you do not trust the source as much
as you trust the author.

## Changing a generated pipeline

A generated pipeline is read-only: the editor says so, and the API refuses
the save. Change the generator instead. You can still run it, pause it, and
clone it; the clone is an ordinary pipeline.

Deleting a generated pipeline makes its generator create it again on the next
run. Deleting the generator deletes none of its pipelines. They become
ordinary ones, which you can edit.

## API

| | |
|---|---|
| `GET /api/pipelines/{id}/generated` | The pipelines a generator made, with their keys, their last change, any open change request, and when they were retired. |
| `GET /api/pipelines/{id}/generator` | The generator that made a pipeline, or `404`. |

`source` is `generated` on a generated pipeline.

## Where generators run

Only the server can save pipelines, because only it can check what the
generator's author may do.

- **The server runs its own pipelines:** nothing to set up.
- **The server hands its runs to workers:** the worker runs the generator and
  sends what it returned to the server, which checks it and applies it. The
  server uses its own record of the generator, its version, its settings and
  its author, so a worker can only return definitions.

The distribution that provides the workers has to support this. If it does,
`supported_execution_features` in `GET /api/capabilities` lists
`pipeline-generators`. If it does not, the generator does not start, and the
error says so.

With workers:

- A generator is only given to a worker that can send its result. If none can,
  its run waits in the queue.
- A worker can send at most 32 MB for one run.
- If the connection drops, the worker sends the result again. The server does
  not apply it twice, and gives the same answer as the first time.
