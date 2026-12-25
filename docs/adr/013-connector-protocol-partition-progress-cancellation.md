# ADR-013: Extend the plugin protocol with work-unit planning, structured progress, and cancellation

**Status:** accepted
**Date:** 2026-08-04

## Context

Brokoli already made the core decision the RFC's "polyglot connector protocol" (§8) is asking for. ADR-002 through ADR-005 already chose a small, language-neutral protocol for connectors: a plugin is any executable that supports a handful of subcommands (`spec`, `check`, `discover`, `read`, `write`) and speaks newline-delimited JSON over stdin/stdout — modeled on Airbyte's connector protocol (`pkg/plugins/protocol.go`'s package doc comment). This already means a connector can be written in any language that can read and write a line of JSON. That's the hard part, and it's done.

What it doesn't give us yet is what the RFC's *physical planning* vision (§18.2, "pagination expansion, dataset partition discovery, dynamic instance expansion") needs from a connector:

- **No way for a connector to describe independent work units.** `discover` returns a list of streams (tables, endpoints); `read` then reads one stream start-to-finish as a single blocking invocation. There's no equivalent of "here are the 100 pages of this API call, each of which the host can schedule, retry, and report progress on independently" — which is exactly the shape [#30](https://github.com/Tnsor-Labs/brokoli/issues/30)'s in-process pagination loop and [#31](https://github.com/Tnsor-Labs/brokoli/issues/31)'s in-node `.expand()` had to build inside the *engine* instead, because the *protocol* has nowhere to express it for an external plugin.
- **No structured progress, only logs.** `MsgLog` (`pkg/plugins/protocol.go`) carries a level and a free-text message. There's no typed message carrying the RFC §17 dimensions — current/total/unit, rows in/out, bytes in/out, rate — that a UI could render as a real progress bar instead of a scrolling log.
- **No way to ask a running plugin to stop.** A plugin invocation blocks until it exits on its own or the host's overall timeout fires. [Tnsor-Labs/brokoli#29](https://github.com/Tnsor-Labs/brokoli/pull/29) (merged) threaded a real, cancellable `context.Context` all the way through `extensions.ExecutionContext` for in-process executors — but `pkg/plugins`'s subprocess runner doesn't use it to signal a running plugin process yet.

One thing worth calling out as a genuine, already-working win, not a gap: `MsgState` already gives plugins a real checkpoint/resume mechanism — a source can emit an incremental-sync cursor that the host persists and hands back on the next invocation of the same stream. That's most of what RFC §16.1 asks for; it just isn't named "checkpoint" in this codebase.

## Decision

Extend the existing protocol rather than design a new one:

1. **Add a `plan` command.** Given a config, a source plugin returns a list of independent work units (the RFC's "partitions" — a page range, a file list, a table's partitions, whatever makes sense for that connector) instead of just a list of streams. The host can then schedule, retry, and track each unit the way [#31](https://github.com/Tnsor-Labs/brokoli/issues/31)'s `expansion_instances` table already does for in-process `.expand()` — this is the natural generalization of that mechanism to external plugins, not a separate design.
2. **Add `MsgProgress`.** A new JSONL message type alongside the existing `MsgRecord`/`MsgState`/`MsgStream`/`MsgLog`/`MsgStatus`/`MsgError`, carrying the RFC §17 progress dimensions. Kept as an *addition* to the message set — old plugins that never emit it keep working exactly as today, per the protocol doc comment's own stated compatibility rule ("Unknown types are ignored by the host so old plugins don't break new hosts and vice versa").
3. **Wire cancellation through to the subprocess.** `pkg/plugins`'s runner already gets a real `context.Context` from the engine as of #29; use it to signal the child process (e.g. terminate on context cancellation) instead of only relying on the plugin exiting on its own.

## Consequences

### Positive

- Pagination and dynamic expansion become something a *plugin author* can implement for their own connector, using the same work-unit model the engine now uses internally for `.expand()` — instead of every such capability having to be built into the Go engine directly, as `#30`/`#31` had to do because the protocol had no other way to express it.
- A UI (whenever that work happens) has a real, structured signal to render instead of parsing log lines.
- Cancelling a run can actually stop a long-running external fetch instead of waiting for it to finish or time out.

### Negative

- `plan`/`discover` overlap conceptually (both describe "what can this connector produce") and need a clear, documented relationship rather than becoming two competing ways to ask the same question — this is the first concrete design question anyone picking this up should resolve, ideally by making `plan` an optional refinement step after `discover` rather than a replacement for it.
- Existing plugins don't gain planning/progress/cancellation for free — a plugin has to be updated to implement `plan` and emit `MsgProgress` to benefit. That's expected and consistent with how `MsgState` adoption already works (some plugins support incremental sync, some don't).

### Deferred

- Additional connector transports beyond local subprocess — a gRPC-based long-running connector service, or a container-job transport, for connectors that shouldn't be spawned as a short-lived process per invocation (RFC §8.2 lists both). ADR-004 already chose to keep the plugin runtime simple and in OSS; revisit this only if a real need for long-running/remote connectors shows up, not speculatively.
- Generated multi-language protocol bindings and a formal conformance test suite (RFC §20) — valuable, but a larger, separate effort once the protocol additions above have shipped and stabilized.
- Renaming `MsgState` to something more obviously "checkpoint" — not worth a breaking rename for a naming preference; document the mapping instead.

## Alternatives considered

- **Design a brand-new protocol from the RFC's §8 sketch (Protobuf/gRPC, generated bindings for Go/Python/Rust/Java) instead of extending the existing one.** Rejected — the existing subprocess/JSONL protocol already delivers the actual goal (language-neutral connectors) and has four accepted ADRs and real plugins built against it. Replacing it would be a much larger, riskier effort for a benefit (a different transport) that isn't the thing actually blocking anyone today.
- **Fold `plan` into `discover` instead of adding a new command.** Considered, but `discover` already has a settled meaning (list the available streams) and reusing it for "and also break each stream into schedulable work units" would overload it in a way that's hard to version safely. A new, optional command is a smaller, additive change.

## Follow-ups

- Tracked in [Polyglot connector protocol: work-unit planning, progress, and cancellation](https://github.com/Tnsor-Labs/brokoli/issues) (see the companion issue opened alongside this ADR).
- Whoever picks up a milestone from that issue should come back and update this ADR — resolve the `plan`/`discover` relationship question explicitly once decided, and add a dated "Update" section once the additions have shipped.

## Update — 2026-08-08: M1 (`MsgProgress`) shipped

`MsgProgress` landed as an additive message type (`pkg/plugins/protocol.go`), parsed by the subprocess runner and surfaced through a new optional `Runner.ProgressHandler`. Decisions made while implementing:

- **Nested, not flat.** RFC §17's example puts `current`/`total`/`unit` at the top level of the event. The message is instead nested under a `progress` object, matching how every other typed payload in `Message` is carried (`Stream`, `Data`). The wire format is therefore `{"type":"progress","progress":{...}}`.
- **`run_id` / `logical_node_id` / `instance_id` omitted.** The host already knows all three from `extensions.ExecutionContext`; having the plugin restate them adds no information and creates a second, possibly disagreeing source of truth. `instance_id` becomes meaningful only with M4's per-work-unit tracking and can be added then.
- **`Current`/`Total` are pointers.** A nil `Total` distinguishes "total unknown" (cursor pagination) from "total is zero" — a distinction a plain int cannot carry.

### Known limitation: progress is not yet live

`Manager.Execute` accumulates plugin output into a slice returned in `extensions.ExecutionResult.Logs`, which `engine/runner.go` replays into the run log only *after* the plugin process exits. Progress therefore arrives in one burst at node completion rather than in real time — the same behavior `MsgLog` already has, not a regression introduced here.

Real-time delivery needs a progress sink on `extensions.ExecutionContext` (the same shape `Context` was added in [#29](https://github.com/Tnsor-Labs/brokoli/issues/29)) so the engine can emit progress events as they arrive. That is deliberately out of scope for M1, which establishes the wire format and the handler seam it would plug into.

## Update — 2026-08-09: M2 (cancellation) shipped

The subprocess runner now uses the `context.Context` #29 threaded into
it. On cancellation or timeout the plugin's process group is sent
SIGTERM, and `exec.Cmd.WaitDelay` bounds the grace period before the
process is killed and the I/O pipes are closed. Decisions made while
implementing:

- **Process group, not process.** Plugins are usually wrappers — the reference plugins are shell scripts, and a Python connector is typically a shim that execs the interpreter. Signalling only the direct child killed the wrapper and orphaned the process doing the work. The more serious effect was that the orphan kept the stdout pipe open, so `DecodeStream`'s read to EOF never returned and a cancelled run could block indefinitely.

- **`WaitDelay` rather than a hand-rolled escalation timer.** The standard library already kills the process and closes the pipes once the delay elapses, which makes the grace period four lines instead of a goroutine and a timer. Its escalation calls `Process.Kill` and so reaches only the direct child; a group SIGKILL after `Wait` sweeps any survivor.

- **Grace period is an unexported field defaulted from a constant.** No plugin has needed a different value, so it stays off the package's API surface; unexported rather than a bare constant only so the cancellation tests need not pay the full period on every run.

- **Cancellation is reported below the plugin's own error and above everything else.** Closing the pipes makes the lower rungs of the error ladder report the host's shutdown as a plugin fault. A plugin that managed to emit `MsgError` still wins, because it explains more and the caller already knows it cancelled.

- **`Runner.Spec` left alone.** It bypasses the JSONL decoder for a short install-time call with no records to lose; the added indirection would buy nothing today.

### Known limitations

- **Non-Unix platforms get a reduced contract.** `os.Process` supports only `Kill` there, so a plugin gets no graceful signal, and killing a process tree on Windows needs Job Objects. `Run` still cannot block indefinitely on any platform, but by a different route than the process group: it always derives a deadline from `r.timeout`, so the context eventually fires, `Cancel` runs, and `WaitDelay` then bounds the wait before the process is killed and the pipes are closed.

- **The engine does not wait for the runner's cleanup.** `engine/runner.go`'s per-attempt `select` returns as soon as the attempt context is done and abandons the goroutine executing the node, so nothing consumes `Run`'s result on the cancel path. That is pre-existing and deliberate — #96 left attempt goroutines as they were — but it means the process cleanup runs unobserved.

- **`DeadlineExceeded` still cannot name which deadline fired.** `Manager.Execute` derives a timeout from the attempt context's deadline and `Runner.Run` applies it again, so the engine's node timeout and the runner's own expire together and report identically. Not fixed here: correcting it means changing which component owns the plugin deadline, which is a behavior change to the dispatch path rather than an error-reporting fix.

- **An orphan holding stdout delays a run until its timeout, not until the grace period.** If a plugin's own process exits while a child it spawned still holds stdout, nothing observes the exit. `Run` reads stdout to EOF before calling `Wait` — it has to, since `StdoutPipe`'s contract is that `Wait` closes the pipe — and `WaitDelay`'s "process exited, pipes still open" branch runs *inside* `Wait`, so it never applies on this path. The read stays blocked until the runner's own timeout fires, at which point the group SIGTERM sweeps the child, stdout reaches EOF, and the read returns as a timeout. That is still an improvement: before this change the same situation blocked for as long as the orphan lived, because killing only the direct child left it holding the pipe. But the wait is the full timeout rather than the grace period. Making `WaitDelay` effective here means giving `Cmd` ownership of the stdout copy instead of using `StdoutPipe`, which is a restructure of `Run` rather than a condition change. Raised in review on Tnsor-Labs/brokoli#100 and covered by `TestRunner_SweepsOrphanWhenPluginExitsFirst`.

## Update — 2026-08-16: M3 phase 1 (`plan` command, protocol layer) shipped

The `plan`/`discover` relationship this ADR's Negative consequences flagged as unresolved is now settled: `plan` is an optional, per-stream refinement step after `discover`, not a replacement for it. A node type opts in with `NodeTypeDecl.SupportsPlan` (`pkg/plugins/manifest.go`); `Validate` rejects it set on anything but `kind=source`. `discover` had no real callers to break at the time this was decided, so there was no cheaper moment to fix the relationship than now.

`CmdPlan`/`MsgWorkUnit` landed as an additive protocol pair (`pkg/plugins/protocol.go`), parsed by the subprocess runner and exposed through `Runner.Plan`. A `WorkUnit`'s `UnitID` is the plugin's own name for one piece of work; the host derives its own durable instance key from it rather than the plugin dictating that key directly — the same split `MsgState` already draws between what the plugin knows (the cursor value) and what the host owns (persisting and replaying it). A later `read` call for one planned unit goes through a new `Runner.ReadUnit`, kept as a separate method rather than a new parameter on `Read`, so every existing caller of `Read` is untouched by this change.

**Correction to this ADR's original Decision (item 1):** scheduling and tracking work units "the way `#31`'s `expansion_instances` table already does" is superseded. ADR-015 (logical and physical execution plans), which landed five days after this ADR, already generalizes that exact tracking model — `models.PhysicalPlan`/`PhysicalInstance` and `store.PhysicalPlanStore`/`PhysicalInstanceStore`, already implemented and wired into `engine/runner.go`. ADR-015's own Follow-ups said as much ("update ADR-013 when connector `plan` work units use this model"); that update is this paragraph. The engine-wiring slice of M3 will persist work units through that model, not `ExpansionInstance`.

### Known limitation: not wired to the engine yet

Nothing calls `Runner.Plan` outside of tests. `pkg/plugins/manager.go`'s dispatch still calls `Read` unconditionally for every source, whether or not its manifest sets `SupportsPlan`. `engine/planner.go`'s `planNode` has no case for a plan-capable plugin node yet, so such a node still projects as `WorkUnitSingle` in the physical plan explanation. That is the next slice: teaching the planner and `Manager.Execute` to call `Plan` and dispatch one `ReadUnit` per unit — sequentially, per the scope agreed on `#39` — persisting each as a `models.PhysicalInstance`.

## Update, 2026-12-23: the engine reads planned units (M3)

A source whose node type declares `supports_plan` is now read in the units its plugin plans. `extensions.UnitReader` is the optional capability of a node executor, `pkg/plugins.Manager` implements it, and `engine/executors.go` runs the units.

**Units are instances of the node.** They go through the same fan-out as a mapped node (ADR-050), so each has its record, attempt, lease and log lines, keyed by `unit_id`. This replaces the 2026-08-16 note that units would be persisted through `PhysicalInstanceStore`: ADR-050's instances already project to `models.PhysicalInstance`, and they are what a worker is given when instances are dispatched. The new kind `connector` tells them apart from `pagination` and `expansion`.

**The plan owns the cursor.** The protocol did not say whose `state` counts when a stream is divided. A unit knows only what it read, and units may finish in any order, so the last one to report cannot speak for the stream. `plan` receives the cursor and returns the one its units add up to. The host stores it once every unit has been read and the run has succeeded. State from a unit's `read` is not stored.

**A plan holds for the whole run.** A retry reads the units that failed from the first plan. Planning again could name other units and a later cursor, and would then store a cursor past a unit that was never read.

**One at a time unless asked.** Sequential reads are what #39 agreed on. `execution.max_concurrency`, which already sets how many pages of a paginated source are fetched at once, raises it. Only the author knows what the source allows, so the host does not guess.

**A failed unit fails the node.** There is no policy to skip one, as `map` has: a source with a part missing would look complete.

The status of this ADR moves to accepted: planning, structured progress and cancellation all ship. Two follow-ups stay on #39: placing units on remote workers (M4), for which `extensions.UnitPlan` is plain data that can travel, and showing progress live instead of when the call returns.

## Update, 2026-12-25: units on other workers (M4)

The units of a source are sent to other workers as ADR-017 instances, when the node reads more than one at a time and the run is executed by a worker of a deployment with instance dispatch. One at a time, another worker would not make the read faster, so those stay with the run. So do the units of a source inside a group, whose items share one node id, by which a worker's result is found.

**A worker reads only units planned by the plugin it has.** A plugin's `params` mean something to that version of it only. A unit requires the capability `plugin:<name>@<version>`, which every worker advertises for the plugins it has. This needs a queue that hands out jobs by capability (`extensions.CapabilityJobQueue`). With any other, the units stay with the run.

**No secret is on the queue.** A plugin usually gets its credentials through `${var.*}` or `${secret.*}` in its node's config, so the resolved config of the node holds them. The job carries the config as the author wrote it, with the run's parameters, start time and data interval, and the worker resolves it. Sending it half resolved, for the worker to finish, was rejected: a parameter whose text looks like a reference would then be resolved too, and whoever may start a run could read a secret.

**The plan stays with the run.** The run that planned completes the units and stores the cursor, as before. A worker reads a unit and settles its attempt, and writes the plugin's log lines to the run's log.

Showing progress live is what remains on #39.

## Update, 2026-12-25: what a plugin says is shown at once

`extensions.ExecutionContext` has a `Log` function, and the plugin manager gives it every log and progress line as it arrives. This lifts the limitation noted under the first update. An executor that does not use it returns its lines in `ExecutionResult.Logs`, as before.

It is one function for text, not a sink for typed progress. The run log is where a person looks, it is already stored, streamed to the browser and masked, and a worker that reads a unit for another one writes to it too. A progress bar would need the numbers as an event of their own. That can be added next to `Log` when a view exists that shows it.

Units that are read at the same time write at the same time, so each of their lines starts with the unit's id.

With this, all milestones of #39 are done.
