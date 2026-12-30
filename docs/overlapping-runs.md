# Runs that must not overlap

A pipeline that runs every ten minutes and one day takes fifteen has two runs
at once. Often that is fine. It is not when both write the same table, or when
the second one reads what the first is still writing. Say what should happen
instead in the pipeline's schedule settings, under **When another run is still
going**, or with the pipeline's `overlap`:

| `overlap` | A new run while another one has not ended |
|---|---|
| `allow` | starts as well. The default. |
| `wait` | waits, and starts when the runs before it have ended |
| `skip` | does not run. It is in the history as blocked, with the run it was skipped for |

The setting applies to every way a run starts: the schedule, the editor, the
API, a webhook, and another pipeline that finished.

## Which one to choose

Take `skip` when the next run does the work of the skipped one anyway, such as a
full refresh of a table. Take `wait` when every start has its own work: a run
that loads one hour of data, or one that a webhook starts for one file.

A skipped run is gone. With `skip`, a change that arrives while a run is at work
is picked up by the next start and not before.

Some runs are never skipped, because nothing else would do their work. With
`skip` they wait, as with `wait`:

- a slice of a backfill
- a scheduled run of a pipeline that catches up after downtime
- a retry
- a run that a `call` step of another pipeline started

## What counts as another run

Every run of the same pipeline that has not ended. That includes a run that
waits at a `wait` step for a file, and one that no worker has taken from the
queue yet.

Other pipelines do not count, and neither does the run that called this one: a
pipeline that calls itself does not wait for itself.

## While a run waits

- Its status is `waiting`, and the run's page names the run before it. It holds
  no slot and no worker.
- Runs start in the order in which they were asked for, one at a time, within a
  few seconds of the end of the run before.
- It waits as long as it takes, also over a restart of the server. Cancel it
  like any other run, and the next one moves up.
- It runs the version of the pipeline it was started with, not a later edit.
- Its dependencies were checked when it was asked for. They are not checked
  again when it starts.

A run that hangs holds up all that wait for it, so give the steps of such a
pipeline a timeout.

## For the pipelines that depend on this one

A run that was skipped or still waits is not the last run of its pipeline: a
dependency on the pipeline, or a `wait` step for it, looks at the last run that
started. Agents that are told about `run.blocked` do not hear of skipped runs.

## API

`GET /api/runs/{id}` has `blocked_by_run_id` for a run that was skipped, and
for one that waits a `waits` entry with the condition `turn` and the run it
waits for in `run_id`.

A server that knows the setting has `run-overlap` among the
`supported_execution_features` of `GET /api/capabilities`. An older one refuses
a pipeline that has it, and says which field it does not know.
