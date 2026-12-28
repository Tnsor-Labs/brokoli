# ADR-015: Persist logical and physical execution plans separately

**Status:** accepted
**Date:** 2026-08-09

## Context

The Python SDK authors a compact logical graph. The current Go runner executes that graph directly with static Kahn-wave scheduling. Pagination and dynamic expansion create concurrency inside node handlers rather than scheduler-visible work. Expansion instances are sequential, page retries are internal to the HTTP fetcher, distributed workers claim whole pipelines, and physical attempts are not consistently connected to the lease/fencing interfaces already present in storage.

This model cannot provide the core Brokoli Next promise: one readable logical node becoming many independently scheduled, observable, checkpointed, and retryable physical instances.

Conflating the two graphs also creates a UI problem. Expanding a 100-page source into 100 authored nodes makes the pipeline unreadable, while hiding all page work inside one node makes progress, retries, placement, and failures invisible.

## Decision

Brokoli stores the authored logical pipeline and the per-run physical execution plan as separate, linked models.

The logical plan is immutable for a deployed pipeline version. It contains user intent: logical nodes and edges, data contracts, connector/runtime requirements, policies, and code/package references.

The physical plan is created by the Go planner for each run. It contains stages, work units, dependencies, executor placement, materialization boundaries, retry scope, concurrency/rate-limit groups, and stable physical instance keys.

The first implementation follows these rules:

1. Planning occurs at run creation for statically knowable work and incrementally when an upstream collection, connector plan, or dataset manifest reveals dynamic work.
2. Every physical instance links to one logical node and has a deterministic key. The default key is derived from logical node ID, input digest, and collection index; connectors or SDK policy may provide a stable domain key. Two constraints make this key trustworthy rather than aspirational. First, "input digest" is defined: when an input moved by reference, the digest is the checksum its manifest already carries (ADR-012) and costs nothing; for inline values a declared-cheap derivation is used — never a full re-hash of large inline data per instance. Second, key derivation must not freeze before SDK node IDs are deterministic (the SDK roadmap's first milestone): keys derived from churning IDs would make every recompile look like a fleet of new instances, destroying cross-run reuse and history continuity.
3. `NodeRun` remains the logical-node summary shown in the default graph. Physical instances and their attempts are separate records. Existing `ExpansionInstance` data migrates into or becomes a compatibility projection of the physical-instance model.
4. `ExecutionAttempt` represents one leased attempt of a physical instance. Claims, heartbeats, fencing generations, cancellation, retry timing, and lost-worker recovery attach to that attempt.
5. Collections and partition lists are represented by manifests. The planner and scheduler read and materialize claims in bounded batches rather than loading an entire dynamic collection into memory. The runtime value envelope is ADR-012's versioned manifest extended with scalar and collection kinds — one wire shape, a minor version bump — not a parallel wrapper invented beside the one that shipped.
6. Retry is scoped to the smallest declared durable work unit. Successful sibling instances remain complete and their immutable outputs are reused.
7. Pagination, `.expand()`, connector `plan`, and dataset partitions converge on the same work-unit abstraction. They do not create separate schedulers.
8. The UI shows the logical graph by default and physical stages/instances on demand. Planner explanations are available before execution.
9. The initial planner does not perform cost-based optimization, task fusion, shuffle optimization, or automatic parallelization of arbitrary Python. Those require later executor and data-contract decisions.

Physical plans are persisted so recovery, audit, retry, and UI explanations do not depend on reconstructing planner choices from mutable code after a crash.

Three storage prerequisites are part of this decision, because the plan model is the largest schema change this repository has proposed and the current substrate has already shown its limits:

- The store contract is split into composed capability interfaces before plan/instance storage lands. The monolithic interface has grown past one hundred methods and force-breaks every hand-written downstream implementation on each addition; the split costs an afternoon now and prevents a compile-break-per-milestone treadmill.
- Schema changes are purely additive, or a versioned migration mechanism is adopted first — decided here, not mid-PR. The existing idempotent-DDL approach has already produced a real upgrade bug: an index created against a column no migration adds, silently disabling a subsystem on upgraded installs.
- Retention is owned by the milestone that creates instances. Physical plans multiply row counts by orders of magnitude; the existing run-purge paths extend to instances before large expansions ship, or self-hosted installs bloat first and get a cleanup tool second.

## Consequences

### Positive

- Logical pipelines remain readable regardless of runtime scale.
- Pages, files, partitions, and mapped items gain one scheduling and retry model.
- A failed instance can be retried without rerunning successful siblings.
- Worker leases and fencing can protect the actual unit being executed rather than only a whole pipeline.
- The UI can explain placement, concurrency, progress, retries, and materialization while preserving the authored graph.
- Persisted planner decisions make recovery and historical debugging deterministic.

### Negative

- Run creation and recovery gain a new persisted model and migration burden.
- Incremental planning requires careful transactional boundaries between upstream completion, manifest publication, instance creation, and queue publication.
- Large expansions can create many database records; bounded materialization, retention, and indexing are required.
- Existing `NodeRun`, `ExecutionAttempt`, and `ExpansionInstance` responsibilities overlap and must be clarified without breaking run history.
- Planner behavior becomes a compatibility surface that requires versioning and explanation.

### Deferred

- Cost-based executor selection and adaptive concurrency.
- Operation fusion, predicate/projection pushdown, partition pruning, and shuffle planning.
- Cross-run caching and global content deduplication.
- Streaming plans with unbounded work-unit discovery.
- Exact UI design for very large instance sets.
- The durable scheduler's fairness, tenant quota, and queue-priority algorithm; this needs a dedicated ADR.

## Alternatives considered

- **Expand logical nodes before persistence.** Rejected because it destroys the authored graph, makes runtime-dependent node counts impossible, and creates noisy pipeline versions.
- **Keep expansion inside each node handler.** Rejected because the scheduler cannot place, lease, retry, cancel, or observe individual work units.
- **Use a separate model for pagination, mapping, and connector partitions.** Rejected because these are the same scheduling problem with different discovery mechanisms.
- **Generate physical plans on demand without persistence.** Rejected because recovery and audit could produce different decisions after code, connector, policy, or capacity changes.
- **Build cost-based optimization in the first planner.** Rejected because durable identity, retry, and recovery are prerequisites; optimization can evolve after correctness is proven.

## Follow-ups

- Tracked in [brokoli#90](https://github.com/Tnsor-Labs/brokoli/issues/90), milestones M2 and M3.
- Add a dedicated ADR for durable node scheduling, leases, fairness, and backpressure before wiring distributed dispatch.
- Define migrations/projections for `NodeRun`, `ExecutionAttempt`, and `ExpansionInstance`.
- Update ADR-013 when connector `plan` work units use this model.
- Add API and UI contracts for planner explanations and instance pagination, using the keyset cursor convention the run-history work established rather than a second pagination style.
- Prove lost-worker recovery with the crash harness already in the repository — a worker killed mid-instance, fenced out, and its instance retried without disturbing successful siblings — as an acceptance gate for durable dispatch, not a follow-up.
- Deliver instance-level progress on the established realtime pattern: the live channel is a change signal, the database is the source of record. Live state is evicted; at instance scale, treating it as truth would reproduce a bug this project has already fixed once.

## Update — 2026-08-18: promoted to accepted

The core decision — logical pipeline and per-run physical plan as separate, linked models — is shipped and load-bearing, not aspirational: `models.PhysicalPlan`/`PhysicalStage`/`PhysicalWorkUnit`/`PhysicalInstance` and `models.ExecutionAttempt` are real, persisted, and the identity scheme (deterministic instance keys, fencing generations) this ADR specified is what ADR-017's remote instance dispatch claims, leases, and settles against end-to-end — including a real multi-pod Kubernetes deployment, not just in-process tests (see ADR-017's own 2026-08-12 updates).

Fencing correctness at the instance level specifically — a stale, previously-fenced-out attempt writing after a newer claim has taken over — is covered by `TestExecuteInstanceJob_StaleAttemptDoesNotClobberWinningArtifact` and by [#240](https://github.com/Tnsor-Labs/brokoli/pull/240) (fencing a gap in instance-level artifact writes found and fixed after this ADR's design was already in production). That is the safety property the Follow-ups' "crash harness" item cared about; a literal kill-a-real-worker-process integration test (as opposed to fencing-generation unit coverage of the same failure mode) remains open.

Genuinely still open, tracked separately rather than blocking this ADR:
- The literal crash-harness proof (kill a real worker process mid-instance) — the fencing-generation safety net this would exercise is unit-tested (above), but not proven with an actual killed process.
- Cost-based optimization, operation fusion, and shuffle planning — explicitly out of scope for the first planner (Decision point 9).
- The durable scheduler's fairness/tenant-quota/queue-priority ADR this document calls for: [ADR-052](./052-fair-run-queue.md).
- Streaming plans with unbounded work-unit discovery, and UI design for very large instance sets.

## Update - 2026-12-23: a killed worker, for real

The acceptance gate in the Follow-ups is met.
`TestAKilledWorkersItemIsFinishedByAnother` (`cmd/killed_worker_test.go`) starts
two real `brokoli serve --mode worker` processes, kills with SIGKILL the one in
the middle of an item, and checks that the other finishes it, that the run
succeeds, and that every item already done ran once. It runs with the ordinary
test suite. ADR-017's update of the same date says what it does and does not show.

Still open from the list above: fairness between tenants, which [ADR-052](./052-fair-run-queue.md) decides (#224).

## Update - 2026-12-28: pages are work units everywhere they can be

Pages of a source that tells how many there are (`end_flag`, `total_pages_path`)
are now instances too, so every source whose pages can be asked for on their own
is read by the workers. Pages that depend on the one before are still read by one
process. ADR-017 has the details and the reasons. With this, what #267 asked for
is done: the killed-worker proof, the pages, and fairness between tenants
(ADR-052).
