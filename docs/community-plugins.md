# Community plugins

A plugin adds node types to Brokoli, for example a new source or sink, as a
separate executable the server runs as a short-lived subprocess (ADR-002,
ADR-003). The **community catalog** lets you install one by name:

```bash
brokoli plugins install <name> --from community
```

You never download or trust a binary from a stranger. Authors submit a
_descriptor_, not a build: a small file that pins their public source
repository at an exact commit. The catalog's CI builds that source the same way
every time into a `.bkg` package (ADR-016), records its hash, and publishes it.
Installation verifies the download against that hash, re-hashes the unpacked
payload, and runs the plugin's own `spec` before anything is registered.

- [How it works](#how-it-works)
- [Installing a plugin](#installing-a-plugin)
  - [What install verifies](#what-install-verifies)
  - [Pinning the catalog and updating](#pinning-the-catalog-and-updating)
  - [Removing a plugin](#removing-a-plugin)
- [Publishing a plugin](#publishing-a-plugin)
  - [1. Write the plugin](#1-write-the-plugin)
  - [2. Submit a descriptor](#2-submit-a-descriptor)
  - [What review checks](#what-review-checks)
  - [What the build produces](#what-the-build-produces)
- [Worked example: a Python source](#worked-example-a-python-source)
- [Security](#security)
- [References](#references)

## How it works

```
author repo @ commit            brokoli-community-plugins            your Brokoli
---------------------           -------------------------            ------------
plugin source (pinned)  --PR-->  plugins/<name>/descriptor.yml
                                        |  (on merge)
                                        v
                                 build CI (ci-tools):
                                   checkout @ commit
                                   derive manifest from `spec`
                                   package .bkg + tree hash
                                   verify, sign, publish
                                        |
                                        v
                                 Release asset: <name>-<ver>.bkg
                                 index.json: name -> url + sha256  <--install--  brokoli plugins
                                                                                  install <name>
                                                                                  --from community
```

Three repositories play a part:

| Repository | Holds |
| --- | --- |
| the author's own repo | the plugin source, pinned at a commit by the descriptor |
| [`brokoli-community-plugins`](https://github.com/Tnsor-Labs/brokoli-community-plugins) | one `descriptor.yml` per plugin, and the published `index.json` |
| [`brokoli-plugin-ci-tools`](https://github.com/Tnsor-Labs/brokoli-plugin-ci-tools) | the reusable workflow that builds and packages a descriptor |

The author holds no signing key and uploads no binary. What review sees (a
commit) is exactly what gets built and published.

## Installing a plugin

```bash
brokoli plugins install example-hello --from community
```

The resolver fetches the catalog index, finds the named entry, downloads its
`.bkg`, and installs it into the plugin directory (`$BROKOLI_PLUGIN_DIR`, else
`$XDG_DATA_HOME/brokoli/plugins`, else `~/.brokoli/plugins`). List and inspect
what is installed:

```bash
brokoli plugins list
brokoli plugins inspect example-hello
```

### What install verifies

No plugin bytes execute, and nothing lands in the plugin directory, unless every
check below passes:

1. **Download digest.** The catalog index publishes the package's SHA-256. The
   download is streamed and hashed, and a mismatch is refused before the archive
   is ever opened (`ErrDigestMismatch`).
2. **Payload tree hash.** The package manifest records a canonical hash of each
   payload's file tree (ADR-016). Install re-hashes the unpacked payload and
   refuses it on any difference, so a package whose manifest and content
   disagree never installs.
3. **Spec agreement.** The plugin's own `spec` command is run and checked against
   the manifest (name and version). A plugin that does not describe itself the
   way its manifest claims is refused.

Each failure names which check failed (unknown name, digest mismatch, tree-hash
mismatch, or spec disagreement).

### Pinning the catalog and updating

`--from community` resolves against a configured index URL. In order of
precedence:

| Source | Notes |
| --- | --- |
| `--index-url <url>` | per-command override, useful for a mirror or a private catalog |
| `BROKOLI_PLUGIN_INDEX` | environment default |
| built-in default | the public community index |

The catalog serves one entry per plugin name (its current version).

To install from a local `.bkg` or a mirror without the catalog, point
`--index-url` at that index, or install the package directly:

```bash
brokoli plugins install ./example-hello-0.1.0.bkg
```

### Upgrading and rolling back

Install a plugin again to upgrade it. The command, the Plugins page and
`POST /api/plugins` all do the same: they replace the installed plugin with
what you install, whether its version is newer or older.

```bash
brokoli plugins install example-hello --from community
# Upgraded plugin example-hello from 0.1.0 to 0.2.0
#   To undo: brokoli plugins rollback example-hello
```

- The new version is checked in full, as above, before it becomes active. If a
  check fails, the installed version stays as it was.
- A node that is running when you upgrade finishes on the version it started
  with. Nodes that start later use the new one, so one run can use both.
- `brokoli plugins rollback example-hello`, the Plugins page or
  `POST /api/plugins/example-hello/rollback` returns to the version before the last
  upgrade. Rolling back again returns to the upgrade.
- Upgrade a running server through its Plugins page or API. The commands change
  the files only, and a server reads them when it starts.

In the plugin directory each version has a directory of its own: `example-hello` for
the first, then `example-hello@1`, `example-hello@2` and so on. The highest number is
the active one, and the last three are kept. That number counts installs; the
plugin's version is in its `manifest.json`.

### Removing a plugin

This removes every version of it.

```bash
brokoli plugins remove example-hello
```

## Publishing a plugin

### 1. Write the plugin

A plugin is an executable that speaks the Brokoli subprocess protocol (ADR-002,
ADR-003): subcommands over stdin/stdout as newline-delimited JSON (JSONL).

| Subcommand | Purpose |
| --- | --- |
| `spec` | Print a single JSON object describing the plugin: `protocol_version`, `name`, `version`, and the `node_types` it implements. |
| `check` | Validate a config (passed as one JSON line on stdin) and report `{"type":"status","status":"ok"}` or an error. |
| `discover` | For a source, list the streams a config exposes. |
| `read` | For a source, stream `record` lines out, then a final `state` line. |
| `write` | For a sink, consume `record` lines on stdin and report status. |
| `transform` | For a transform, consume `record` lines on stdin and stream new ones out. See [Transforming records](#transforming-records). |
| `plan` | Optional, for a source: divide a stream into units that are read one by one. See [Reading a source in units](#reading-a-source-in-units). |

Records and control messages are typed JSON objects, one per line:
`{"type":"record","data":{...}}`, `{"type":"state","value":{...}}`,
`{"type":"status","status":"ok"}`, `{"type":"stream","stream":{...}}`,
`{"type":"error","message":"..."}`.

The columns of a source are the keys of its records, in the order in which they first
appear. An integer keeps its exact value up to 64 bits. A `state` and the `params` of a
unit come back to the plugin with every number as it was written.

JSON has no bytes, so a cell that holds them, such as an image from a `bytea` or a `BLOB`
column, is an object with one key, `$brokoli:bytes`, and their base64:

```json
{"type": "record", "data": {"id": 7, "photo": {"$brokoli:bytes": "iVBORw0KGgo="}}}
```

A sink and a transform get such cells in this form, and a source or a transform that
returns this form returns bytes. A transform that passes the object on unchanged keeps
the bytes as they are. In Python, `base64.b64decode(cell["$brokoli:bytes"])` reads them.

Two more say what the plugin is doing. They are in the run's log as soon as the plugin
has written them, so somebody who watches a long read sees how far it is:

- `{"type":"log","level":"info","message":"..."}`, with the level `debug`, `info`, `warn`
  or `error`. What a plugin writes to stderr is logged too, as `info`.
- `{"type":"progress","progress":{"current":3,"total":10,"unit":"pages","rows_out":3000}}`.
  Every field is optional. Leave out `total` when it is not known. `message` adds a text,
  and `rate` how many units are done per second. This one is logged as
  `[progress] 3/10 pages (30%) · 3000 rows out`.

Flush stdout after such a line. Most languages keep some kilobytes back when stdout is not
a terminal, and the line then arrives when the plugin ends: in Python, use
`print(json.dumps(...), flush=True)`. Brokoli stores every line, so report progress every
few seconds and not for every record.

The `state` a source returns is its cursor. Brokoli stores it when the whole run
has succeeded, and passes it to the next run's `read` as `state`. When a later
node fails, the cursor stays where it was and the next run reads the same rows
again, so a sink may receive rows more than once but never misses any.
Resuming the failed run applies the cursor its source returned.

Changing the node's config resets the cursor, because the source may then read
something else. So does a new value of a plain variable or a parameter that the
config refers to. The cursor stays when a secret in the config is rotated, when a
value belongs to the run (`${run.date}`, `${interval.start}`), and when you change how
the node is run: `timeout`, `max_retries`, `retry_delay`, `retry_backoff`, `pool` or
`execution`.

A plugin can be written in any language. Its `runtime` class is one of
`python`, `node`, `jvm`, or `native` (a compiled binary). Interpreted runtimes
ship their source; `native` ships a compiled binary per platform.

#### Transforming records

A node type of kind `transform` makes new records from the ones it gets. Its plugin is
called with `transform`. The first line on stdin is `{"config": {...}}`, and every line
after it is a `record` of the input. What the plugin writes as `record` lines is the
node's output:

```python
    elif cmd == "transform":
        config = json.loads(sys.stdin.readline())["config"]
        for line in sys.stdin:
            row = json.loads(line)["data"]
            if row["country"] in config["countries"]:
                row["country"] = row["country"].upper()
                print(json.dumps({"type": "record", "data": row}))
```

- Answer each record as it comes, or read all of them first: Brokoli writes and reads at
  the same time.
- Read the input to its end, also when you have what you need. A plugin that ends before
  that fails the node, because the rest could be missing by mistake.
- The node needs an input, and a pipeline cannot start with it. It has no `stream`, and a
  `state` it returns is not kept.
- To report an error, write `{"type":"error","message":"..."}` and exit with a status
  other than 0. The node then has no output.

In a pipeline it is a node like any other, `plugin("Clean", "acme_clean", input=rows,
config={"countries": ["mz", "za"]})` in Python and `pipeline.plugin("Clean", "acme_clean",
{ input: rows, config: { countries: ["mz", "za"] } })` in TypeScript.

For code that belongs to one pipeline, a `code` node or a task is simpler. A transform is
for code that many pipelines share and that somebody installs once.

#### Doing something

A node type of kind `action` does something, such as starting a job in another system,
sending a message or waiting for a file. A pipeline may start with it, and it may also have
an input. Its plugin is called with `run`. The first line on stdin says what to do, and for
which attempt of which node:

```json
{"config": {"job": "load"}, "run": {"id": "01a2...", "pipeline_id": "orders", "node_id": "start_job", "attempt": 0, "idempotency_key": "01a2...:start_job:0"}}
```

The records of the input follow it, one per line, when the node has one. What the plugin
writes as `record` lines is the node's output, and an action with nothing to say writes none:

```python
    elif cmd == "run":
        params = json.loads(sys.stdin.readline())
        rows = [json.loads(line)["data"] for line in sys.stdin]
        job = start_job(params["config"]["job"], rows, request_id=params["run"]["idempotency_key"])
        print(json.dumps({"type": "record", "data": {"job_id": job.id, "state": job.state}}))
```

- When the run is cancelled or the node takes longer than its `timeout`, the plugin gets a
  `SIGTERM` and has five seconds to stop what it started elsewhere.
- Read the input to its end, as in a transform.
- A failed node is made again when it has `max_retries`. Each attempt has another
  `idempotency_key`. The key is the same only when the same attempt is made again, for
  example after the machine that ran it was lost.

#### Waiting without a process

An action that waits for something outside, such as a job on another system or a file, does
not have to stay alive for it. It can end and ask to be called again:

```python
    elif cmd == "run":
        params = json.loads(sys.stdin.readline())
        waited = params.get("waited")
        if waited:
            job = waited["state"]["job"]
        else:
            rows = [json.loads(line)["data"] for line in sys.stdin]
            job = start_job(params["config"]["job"], rows, request_id=params["run"]["idempotency_key"])
        state = job_state(job)
        if state == "failed":
            sys.exit(f"job {job} failed")
        if state == "done":
            print(json.dumps({"type": "record", "data": {"job_id": job}}))
        elif params["run"].get("can_wait"):
            print(json.dumps({"type": "wait", "seconds": 60, "state": {"job": job}, "message": f"job {job} is {state}"}))
        else:
            wait_here(job)
    elif cmd == "stop":
        cancel_job(json.loads(sys.stdin.readline())["waited"]["state"]["job"])
```

The run is put aside until the 60 seconds are over. It holds no process and no place among the
runs that execute, and a restart of the server does not lose it. Then the plugin is called with
`run` again, for the same attempt:

```json
{"config": {"job": "load"}, "run": {"id": "01a2...", "pipeline_id": "orders", "node_id": "start_job", "attempt": 0, "idempotency_key": "01a2...:start_job:0", "can_wait": true}, "waited": {"state": {"job": 7}, "since": "2026-01-02T03:04:05Z"}}
```

- `seconds` is more than 0, and may be a fraction. The server looks every two seconds, so a
  shorter wait takes that long. Each look starts a process and is kept in the history of the run,
  so for a wait of hours choose a minute or more.
- `state` is any JSON, and comes back in `waited` as it was. Brokoli stores it with the run
  and does not hide it, so keep credentials out of it. Take them from the config or a
  connection, which each call gets again.
- The records of the input come with the first call only. Keep in `state` what a later call
  needs of them.
- `message` says what the step waits for. The page of the run shows it, with the time of the
  next look and the time at which the step gives up. The log has it when it changes.
- A call that asks to wait has no records. The output comes from the call that is done.

What ends a wait:

| | What happens |
| --- | --- |
| The step is done | It writes its records and ends without `wait`, as any action. |
| The node's `timeout` | It counts from the first call of the attempt, waits included, and is 30 minutes unless the node sets it. So a step that waits for hours needs one. The plugin is called with `stop`, and the attempt fails. |
| A call that fails | The attempt fails. `stop` is not called: the plugin was running, and knows best what it leaves. |
| A retry (`max_retries`) | The next attempt starts from nothing: no `waited`, the input again and another `idempotency_key`. |
| The run is cancelled, or fails at another node | The plugin is called with `stop`. |

`stop` gets the same line as `run`, with a `reason`: `cancelled`, `timeout` or `failed`. It has
20 seconds to stop what `state` names, and nothing to answer. When it fails, the log of the node
says so and the run ends all the same. When the plugin is looking at that moment, it gets a
`SIGTERM` first, as every action does, and `stop` comes after it with the state of the last wait.

- `can_wait` says that the server takes a `wait`. An older one does not send it, and would take
  the end of the plugin for success. A plugin that finds no `can_wait` waits in its own process.
- In a preview, and on a worker that is given whole runs, the step waits in place: the same calls
  are made, no process stays alive between them, but the run keeps its place.
- A server that stops while the plugin is looking treats it like any step in progress. It waits
  for the look to end if it is given the time.
- A step in a group waits per item, and its item keeps one of the group's `max_parallel`.
- Only an action can wait. A source, a sink or a transform that asks for it fails.

#### Using saved connections

A plugin that needs a host and a password does not have to ask for them in the config. With
`connections` in its node type, it gets the saved connections that the node names:

```json
{"type": "acme_job", "kind": "action", "connections": true}
```

A node names one in `conn_id`, or several in the list `connections`. They are in the first
line on stdin, next to `config`, for `read`, `write`, `transform`, `plan` and `run`:

```json
{"config": {"conn_id": "jobs"}, "connections": {"jobs": {"type": "http", "host": "jobs.example.com", "port": 443, "login": "loader", "password": "...", "extra": {"region": "eu"}}}}
```

- The fields are `type`, `host`, `port`, `schema`, `login`, `password`, `extra` and
  `host_key`. The ones that a connection does not have are left out.
- A node can name the connections of its own workspace only. A name that is not one of them
  fails the node before the plugin starts.
- The password and the secret values in `extra` are hidden from the run's log, also when the
  plugin prints them. Do not write them to a file or put them in a record.
- The `max_concurrent` of a connection counts a node that names it, and the connection's page
  lists the node.
- A plugin that does not declare `connections` gets none, whatever the node names.

In a pipeline:

```python
plugin("Start the job", "acme_job", kind="action", config={"conn_id": "jobs", "job": "load"})
```

#### Saying what is wrong before a run

A plugin can say that a step will fail before its pipeline runs, for example because the
job that it names does not exist. It declares `validates` in its node type:

```json
{"type": "acme_job", "kind": "action", "validates": true}
```

The server then calls it with `validate` when somebody validates a pipeline. The first and
only line on stdin has every node of the pipeline whose type declares it:

```json
{"nodes": [{"id": "start_job", "name": "Start the job", "type": "acme_job", "config": {"job": "nightly", "day": "${param.day}"}}]}
```

The plugin writes a `problem` line for each thing that is wrong, and nothing when all is well:

```python
    elif cmd == "validate":
        for node in json.loads(sys.stdin.readline())["nodes"]:
            job = node["config"].get("job", "")
            if "${" not in job and job not in KNOWN_JOBS:
                print(json.dumps({"type": "problem", "node_id": node["id"], "message": f"there is no job {job!r}"}))
```

- A `problem` makes the pipeline invalid. With `"level": "warn"` it is a warning, for
  something that the step may still run with.
- References such as `${param.day}` are not filled in: their values are known in a run only.
  Do not call one wrong.
- The plugin gets no connections, and it should change nothing in another system.
- All plugins of a pipeline have 30 seconds together. One that fails or takes longer gives a
  warning, and the pipeline stays valid, since this says nothing about the pipeline.
- Only a person who may create or edit pipelines has plugins asked. Anybody else gets a
  warning that they were not.
- Saving, deploying and starting a pipeline do not call `validate`, so they do not wait for it.
  The step itself still has to check its config when it runs.

The answer is in `errors` and `warnings` of `POST /api/pipelines/validate`, for a definition,
and `GET /api/pipelines/{id}/validate`, for a saved pipeline. The tool `validate_pipeline`
of the [MCP server](mcp.md) gives it to an agent.

### Reading a source in units

A source that reads a large stream in one `read` starts over when it fails near
the end. A plugin that can divide the stream (into pages, files, days or
partitions) says so in its node type and implements `plan`:

```json
{"type": "source_orders", "kind": "source", "supports_plan": true}
```

1. Brokoli calls `plan` with `{"config": {...}, "stream": "orders", "state": {...}}`.
   `state` is the stream's cursor, and is absent on the first run.
2. The plugin prints one line per unit, and then the cursor that holds once all of
   them have been read:

   ```json
   {"type": "work_unit", "work_unit": {"unit_id": "2026-12-01", "label": "1 December", "params": {"day": "2026-12-01"}}}
   {"type": "work_unit", "work_unit": {"unit_id": "2026-12-02", "label": "2 December", "params": {"day": "2026-12-02"}}}
   {"type": "state", "value": {"day": "2026-12-02"}}
   ```

3. Brokoli calls `read` once per unit, with that unit's `params` as `unit`:
   `{"config": {...}, "stream": "orders", "state": {...}, "unit": {"day": "2026-12-01"}}`.
   The plugin prints the records of that unit only.

In Python, next to the commands of the example below:

```python
    params = json.loads(sys.stdin.readline())
    if cmd == "plan":
        days = days_after(params.get("state", {}).get("day"))
        for day in days:
            print(json.dumps({"type": "work_unit", "work_unit": {"unit_id": day, "params": {"day": day}}}))
        if days:
            print(json.dumps({"type": "state", "value": {"day": days[-1]}}))
    elif cmd == "read":
        for order in fetch_orders(params["config"], params["unit"]["day"]):
            print(json.dumps({"type": "record", "data": order}))
```

What to rely on:

- `unit_id` must be present and different for every unit, and every unit needs
  `params`. The run view lists each unit with its status, rows and duration.
- Set the node's `max_retries` for a failed unit to be read again. A retry keeps the
  plan and the rows of the units that succeeded, and reads only the others. This holds
  within one run: a new run plans again.
- One unit that still fails fails the node, so a source with a part missing never
  passes for a complete one.
- Units are read one at a time. The node's `execution.max_concurrency` raises that,
  when the source allows several requests at once. The rows keep the order of the plan.
- With `execution.max_concurrency` above 1, and workers started with
  `BROKOLI_INSTANCE_DISPATCH=1`, the units of a run are spread over the workers that have
  the same version of the plugin. So a plugin must not count on two units of a run, or its
  `plan` and a `read`, being on the same machine: what a `read` needs has to be in the
  unit's `params`. A worker reads a unit in one of its `BROKOLI_MAX_CONCURRENT_RUNS` slots,
  and the run that waits for it holds one too, so leave some free.
- A plan with no units is a run with nothing new to read, and succeeds with no rows.
- The cursor comes from `plan`. A `state` line from a unit's `read` covers only that
  unit, so Brokoli does not store it and logs a warning when the plan returned none.
- A plan may have up to `BROKOLI_MAP_MAX_ITEMS` units, and `max_concurrency` may go up
  to `BROKOLI_MAP_MAX_PARALLEL`.

### 2. Submit a descriptor

Open a pull request to
[`brokoli-community-plugins`](https://github.com/Tnsor-Labs/brokoli-community-plugins)
adding `plugins/<name>/descriptor.yml`. The descriptor pins your source and tells
the build how to run it; it does **not** list node types (the build derives those
from your plugin's `spec`, so the manifest cannot drift from the code):

```yaml
schema_version: 1
name: hello-py
version: 0.1.0
description: A hello-world source
license: Apache-2.0
homepage: https://github.com/your-org/brokoli-plugin-hello
maintainers:
  - your-github-username
source:
  # Pin the public repo and a full 40-character commit SHA. Quote the commit so
  # YAML keeps it a string (an unquoted all-digit SHA would be read as a number).
  repo: https://github.com/your-org/brokoli-plugin-hello
  commit: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4"
  subdir: .
runtime: python          # python | node | jvm | native
build:
  entrypoint: main.py     # file to run, relative to the payload root
  # For runtime: native, also say how to build it, once per platform, and for
  # which platforms. One has to be linux/amd64, where the build runs its spec.
  # A shell script is native too: cp plugin.sh "$PAYLOAD_DIR/"
  # command: CGO_ENABLED=0 go build -o "$PAYLOAD_DIR/hello" .
  # platforms:
  #   - { os: linux,  arch: amd64 }
  #   - { os: darwin, arch: arm64 }
```

The repository's `scripts/validate.py` and its CI check the descriptor against
`schema/descriptor.schema.json` on every PR.

### What review checks

- The descriptor validates against the schema, and `name` matches the directory.
- `source.commit` is a full 40-character SHA, so the build is reproducible and a
  reviewer sees exactly what will be built.
- The pinned source is public and available at that commit.
- A free plugin name and a declared license.

### What the build produces

On merge, the catalog calls the reusable build workflow
([`brokoli-plugin-ci-tools`](https://github.com/Tnsor-Labs/brokoli-plugin-ci-tools)),
which:

1. checks out your source at the pinned commit,
2. builds the payload (a source copy for interpreted runtimes; your
   `build.command` for `native`),
3. runs the plugin's `spec` to derive the manifest's node types, then packages a
   `.bkg` and **self-verifies** it (tree hash plus spec agreement),
4. does all of that a second time, and stops if the two packages differ,
5. signs the `.bkg` with the project key (authors never hold it),
6. publishes the `.bkg` as a GitHub Release asset and upserts the catalog
   `index.json` with its URL and SHA-256.

Steps 1 to 4 run your code, so they run on a machine that has no secrets and
cannot write to the catalog. The rest runs on another one, which gets the
package as a file and runs nothing that is in it. The project key is not set up
yet, so packages are published unsigned for now, and step 5 is skipped.

**Two builds have to give the same file.** Leave out what changes between them:
the time, random names, the folder it is built in. Go builds with `-trimpath`,
and `SOURCE_DATE_EPOCH` is the time of your commit. Anyone can then build the
package from your source and compare it with the published one.

**A published version does not change.** To publish a change, raise `version` in
the descriptor and in what your plugin's `spec` reports.

From then on, `brokoli plugins install <name> --from community` resolves and
installs it.

## Worked example: a Python source

A complete, minimal source plugin. The author repo holds just these two files.

`main.py`:

```python
#!/usr/bin/env python3
"""A minimal Brokoli source plugin: speaks the JSONL protocol."""
import json
import sys

SPEC = {
    "protocol_version": 1,
    "name": "hello-py",
    "version": "0.1.0",
    "description": "A hello-world source",
    "node_types": [
        {"type": "source_hello_py", "kind": "source", "display_name": "Hello Py Source"}
    ],
}


def main():
    cmd = sys.argv[-1] if len(sys.argv) > 1 else ""
    if cmd == "spec":
        print(json.dumps(SPEC))
    elif cmd == "check":
        print(json.dumps({"type": "status", "status": "ok"}))
    elif cmd == "discover":
        print(json.dumps({"type": "stream", "stream": {"name": "greetings", "mode": "full"}}))
    elif cmd == "read":
        for i, name in enumerate(["alice", "bob"]):
            print(json.dumps({"type": "record", "data": {"id": i, "message": f"hello, {name}"}}))
        print(json.dumps({"type": "state", "value": {"cursor": 2}}))
    else:
        print(json.dumps({"type": "error", "message": f"unknown command {cmd!r}"}))
        sys.exit(1)


if __name__ == "__main__":
    main()
```

`descriptor.yml` (submitted to the catalog as `plugins/hello-py/descriptor.yml`):

```yaml
schema_version: 1
name: hello-py
version: 0.1.0
description: A hello-world source
license: Apache-2.0
homepage: https://github.com/your-org/brokoli-plugin-hello
maintainers:
  - your-github-username
source:
  repo: https://github.com/your-org/brokoli-plugin-hello
  commit: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4"
  subdir: .
runtime: python
build:
  entrypoint: main.py
```

Try it locally before submitting. From a checkout of your plugin source, build
and self-verify a package with a `brokoli` that has the build commands, then
install it:

```bash
# Stage the payload and build a .bkg (the build CI does this for you on merge).
mkdir -p staging/payloads/py && cp main.py staging/payloads/py/
cat > staging/manifest.json <<'JSON'
{ "protocol_version": 1, "name": "hello-py", "version": "0.1.0",
  "packaging_version": 1,
  "node_types": [{"type":"source_hello_py","kind":"source"}],
  "payloads": [{"runtime":"python","os":"any","arch":"any",
                "path":"payloads/py","entrypoint":"main.py"}] }
JSON
brokoli plugins package staging --out hello-py-0.1.0.bkg --verify
brokoli plugins install ./hello-py-0.1.0.bkg
brokoli plugins list
```

`--verify` installs the package into a throwaway directory and runs its `spec`
against the manifest, the same drift check install performs.

## Security

- **No unverified bytes run.** Install refuses on a digest, tree-hash, or spec
  mismatch before registering anything (see
  [What install verifies](#what-install-verifies)).
- **Build from pinned source.** The catalog builds from a commit a reviewer
  approved; authors upload no binaries and hold no signing key. Their code never
  runs next to the key or a token that can write to the catalog.
- **Process isolation.** A plugin runs as a short-lived subprocess, one per
  invocation. It sees `PATH`, `HOME`, `LANG`, `LC_*`, `TZ`, `TMPDIR`, the proxy
  and certificate variables, and what the server's operator lists in
  `BROKOLI_PLUGIN_PASS_ENV` (names separated by commas, or `*` for all). It
  never sees the server's encryption key, signing secret or database URL, nor
  the server's other settings unless they are listed. A faulty or slow plugin can fail its
  node but is terminated with the run; it is not loaded into the server.

## References

- [`brokoli-community-plugins`](https://github.com/Tnsor-Labs/brokoli-community-plugins) — the catalog and descriptor schema.
- [`brokoli-plugin-ci-tools`](https://github.com/Tnsor-Labs/brokoli-plugin-ci-tools) — the reusable build workflow.
- ADR-002 (plugin protocol), ADR-003 (hybrid model), ADR-004 (runtime in OSS), ADR-016 (`.bkg` packaging and distribution), in [`docs/adr`](./adr).
