# Limiting how many nodes use a connection

A database has a limit on how much it can do at once, and Brokoli can run many
pipelines at once. Set **Maximum concurrent nodes** on a connection
(`max_concurrent` in the API) to bound how many nodes use it at the same time:

```json
{
  "conn_id": "warehouse",
  "type": "postgres",
  "host": "db.internal",
  "max_concurrent": 4
}
```

A fifth node that uses `warehouse` waits until one of the four finishes. Its
run log says so:

```
waiting for connection pool "warehouse" (4/4 in use)
```

The node does not fail, and its timeout starts only when it has a slot.
Cancelling the run ends the wait. Empty or 0 means no limit, which is the
default.

## What counts

- One slot is one attempt of one node, for as long as it works. A node that
  timed out but is still running keeps its slot until it has really stopped.
- A retry gives its slot back and takes a new one.
- The limit counts nodes, not database connections: one node can open more
  than one.
- A `migrate` node takes a slot of its source and one of its destination. It
  can hold one while it waits for the other. Nodes that copy between the same
  two connections in opposite directions do not block each other: both ask in
  the same order.
- A change to the limit applies to the next node that asks. Nodes that already
  have a slot keep it, so after lowering the limit the count can stay above it
  until they finish.
- Connections in different workspaces have separate limits, also when they
  have the same name.

## Counting a node that has no connection of its own

A node takes a slot of each connection it names (`conn_id`, or `source_conn_id`
and `dest_conn_id` in a `migrate`). A node that reaches
the same system in another way, such as a `code` node with its own client, can
name the connection in `pool`:

```json
{
  "id": "refresh",
  "type": "code",
  "config": { "language": "python", "pool": "warehouse", "script": "..." }
}
```

`pool` replaces the connections the node names: only that one is counted.

A group that names a `pool` keeps its slot while its steps wait for slots of
other connections. Do not combine that with nodes that take the same limits the
other way round: they can wait for each other until a run is cancelled.

A `pool` that names no connection fails the node. A limit that is not applied
would otherwise look like one that is.

## Several servers

The limit covers every server that shares the database. Each server records the
slots it holds in the `connection_slots` table.

A slot is held for 15 seconds and renewed every 5. When a server dies, its
slots free themselves within 15 seconds, so no cleanup is needed. If a server
cannot reach the database for longer than that while a node works, the node
goes on, and for that time the count can be one too low.

A server that waits for a slot held by another one asks again after 0.2 to 3
seconds, so a node can start that long after the slot became free. Waiting
nodes are not served in order.

If the database stays out of reach for 30 seconds while a node waits, the node
fails with that error.

While you upgrade, servers on a version without shared limits count only their
own nodes. The limit covers all servers once all of them are upgraded.
