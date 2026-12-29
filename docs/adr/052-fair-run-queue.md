# ADR-052: A fair order for runs that wait for a slot

**Status:** accepted (2026-12-27)
**Date:** 2026-12-27

## Context

Work waits for a slot in two places. A run in the server's own process waits
for one of `BROKOLI_MAX_CONCURRENT_RUNS` slots (`Engine.runSem`, 4 unless set).
With separate workers, runs and the items of mapped nodes wait in the job queue
(`extensions.JobQueue`). Both serve whoever came first.

So one tenant can stop all others. If one starts 500 runs, the next run of
anybody else waits for all of them. Limits on the number of runs per day do not
help: they say how much a tenant may do and not when the others get their turn.

ADR-015 and ADR-018 left this open (#224).

A simulation of 8 slots, with the wait of one run of tenant B:

| Before it in the queue | First come, first served | Fair order | Fair order, at most 6 slots per tenant |
|---|---|---|---|
| 500 runs of a minute | 61 min | 30 s | |
| 20 runs of an hour | 119 min | 59 min | 0 s |

The second row matters. An order decides who gets the next free slot. It cannot
free a slot that a long run has.

## Decision

**1. Jobs are claimed in a fair order.** Every job gets a tag when it is
enqueued, and the job with the lowest tag is claimed first:

```
tag   = max(clock, last tag of the tenant) + 1
clock = the tag of the job claimed last
```

This is start-time fair queuing. Tenants that have work waiting take turns, and
the jobs of one tenant keep their order. A tenant that was idle starts at the
clock, so it can neither save up turns nor owe any.

**2. A tenant is the organization of the pipeline, or its workspace on a server
without organizations.** The engine decides that in one place and puts it on the
job as `RunJob.Tenant`. A queue does not work it out for itself.

**3. A tenant can have a limit of slots**, `BROKOLI_MAX_SLOTS_PER_TENANT`, none
unless set. A claim passes over the jobs of a tenant that is at its limit. They
keep their tags, so they are next when one of its slots is free.

**4. One implementation for core.** A package holds the order and the limit. The
engine's own slots and the in-memory queue use it. A queue that several
processes share needs its own, because the tags and the claim have to be one
step in its database. The same test suite runs against all of them.

## Consequences

### Positive

- A burst of any size puts at most one of its jobs before the next job of
  another tenant.
- It costs one number per job and one per tenant that has work waiting. A
  tenant whose last tag is behind the clock need not be remembered.
- A server with one tenant behaves as before.
- Nothing starves: a tag never changes, and the clock passes every one.

### Negative

- A shared queue has to order by the tag. A plain list or stream cannot.
- With a limit, slots can stay free while a tenant has work waiting. That is
  what the limit is for, and why there is none by default.
- An hour counts as much as a second. A tenant with long runs gets more of the
  time than one with short runs.

### Deferred

- Weights: a tenant with weight 3 adds a third to its tag. The order allows it,
  and nobody has asked for it.
- Priorities among the jobs of one tenant. `RunJob.Priority` exists, and nothing
  reads it.
- Counting time and not jobs. The time is only known at the end, so the tag
  would have to be corrected then.

## Alternatives considered

- **Take turns over one queue per tenant.** It gives the same order. It needs a
  list of tenants that several processes agree on, where the tag needs a number.
- **The tenant with the fewest running jobs goes first.** It also helps with
  long runs. But it needs an exact count of what runs, and a worker that dies
  leaves the count wrong until its claims expire.
- **Only a limit per tenant.** The simplest. Alone it either wastes slots or
  leaves the first row of the table as it is, because the limit has to be low
  enough for the worst day.

## Follow-ups

- The package, the engine's slots, the in-memory queue and `RunJob.Tenant`.
- The test suite for shared queues.
- `BROKOLI_MAX_SLOTS_PER_TENANT`, and the waiting runs in the metrics.

All of it is done. The metrics say how many tenants have runs waiting, the most of
one tenant and the age of the oldest, and not the name of any: `/metrics` answers
without a login, so a label per tenant would tell anybody who the tenants are and
how busy each is.
