# Brokoli Examples

These examples run against a local Brokoli server and use the built-in sample
data, so no external service is needed.

## Hello World (Python)

Start the server and install the Python SDK:

```bash
brokoli serve
pip install brokoli
```

Deploy and run the pipeline:

```bash
brokoli deploy examples/hello-world.py --server http://localhost:8080
brokoli run hello-world --server http://localhost:8080
```

Then open `http://localhost:8080` and inspect the run. The pipeline reads the
built-in employee dataset, adds a greeting column, and writes
`/tmp/brokoli-hello-world.csv`.

## Hello World (TypeScript code node)

[`hello-world-typescript.mjs`](hello-world-typescript.mjs) is a dependency-free
Node.js runner for a TypeScript code-node example. It uses Node's built-in
`fetch` to create or update a pipeline, run it, and poll the result.

The runner calls the REST API directly because the
[Brokoli TypeScript SDK](https://github.com/Tnsor-Labs/brokoli-typescript) is
not yet published to npm; it can migrate to the SDK once a package is available.

TypeScript code nodes require **Node.js >= 20 on the machine running the
Brokoli server**. Node is optional for Brokoli and is never downloaded by the
installer. If the server has JWT authentication enabled, either provide a
pre-issued bearer token or let the example log in with the local admin account:

```bash
BROKOLI_USERNAME=admin \
BROKOLI_PASSWORD='your-admin-password' \
node examples/hello-world-typescript.mjs
```

A fresh server may still be in first-run setup; create the admin account in
the UI (or complete the installer's setup prompt) before running the example.
`BROKOLI_TOKEN` is also supported for an already-issued bearer token.

Run the example from the repository root (on the same machine as this local
server):

```bash
node examples/hello-world-typescript.mjs
```

The `.mjs` runner works directly with Node 20 without a TypeScript loader or an
npm-installed transpiler. Override the server or output location when needed:

```bash
BROKOLI_SERVER=http://localhost:8080 \
BROKOLI_OUTPUT=/tmp/my-hello-world.csv \
node examples/hello-world-typescript.mjs
```

The code node reads the built-in employee dataset, mutates the materialized
`rows` array in place to add `greeting`, and assigns `output_data` with the
updated `columns` and `rows`. That is intentional: `rows` is mutable in the
TypeScript worker contract. `rowsStream()` is the read-only streaming
alternative. The worker v1 executes JavaScript emitted by the authoring side,
so this small inline script is JavaScript-compatible rather than using
TypeScript-only syntax that would require on-worker transpilation.

The run detail shows the execution plan and node evidence. The dashboard and
Lineage view make the same run useful after the first demo: you can see what
was planned, what ran, and how the output relates to the input.

## Hello World (Java task)

[`hello-world-java`](hello-world-java) runs a Java method as a pipeline node. The
task is a public static method that receives the rows of the node before it and
returns rows ([`Greet.java`](hello-world-java/Greet.java)). Kotlin, Scala and
Groovy work the same way, because Brokoli runs the compiled classes; add their
runtime library to the bundle with `--jar`.

It needs a **JDK 17 or newer on the machine that runs the tasks**: the server, or
its workers. A JRE is not enough, because Brokoli compiles its small task runner
with `javac` the first time. Brokoli uses the JDK it finds on `PATH` and never
downloads one.

With the server running, sign in with a token and run the script:

```bash
BROKOLI_TOKEN=... examples/hello-world-java/run.sh
```

The script compiles the class, packs it with `brokoli bundle jvm`, uploads the
bundle, creates the pipeline in
[`pipeline.json`](hello-world-java/pipeline.json) and runs it. The result is in
`/tmp/brokoli-hello-world-java.csv`. The pipeline names the bundle by its digest,
so it runs exactly the classes that were uploaded. To run changed code, upload the
new bundle and put its digest in the pipeline.

To try a task without a server, run its bundle on your machine:

```bash
brokoli bundle inspect greet.tar.gz
echo '{"name": "Ana"}' | brokoli bundle run greet.tar.gz --input - --pipeline pipeline.json
```

`inspect` shows what is in the bundle, and whether this machine has the runtime
for it. `run` starts the task the way a pipeline run does and writes the rows it
returns. With `--pipeline` it checks the rows against what the pipeline declares,
and uses the timeout and the parameters set there. The task runs as you, without a
sandbox, so what it does to other systems is done. `brokoli bundle run --help` has
the other options.

The [Brokoli JVM SDK](https://github.com/Tnsor-Labs/brokoli-jvm), which declares
tasks and pipelines in code, is in development.

## A triage agent

[`agents/triage`](agents/triage/README.md) is a reference agent for
[agent triggers](../docs/agent-triggers.md). When a run fails it asks
Brokoli why over MCP, asks a model whether the cause is in the pipeline's
definition, and if it is, validates the fix and proposes it as a change
request for a person to apply. It runs as a webhook receiver or as a
scheduled job that reads the agent's feed.
