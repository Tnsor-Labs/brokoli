# Change data capture from PostgreSQL

A Migrate node can follow a Postgres table through its write-ahead log (WAL). The
first run copies the table. Each later run applies the inserts, updates and deletes made
since the previous one, without querying the table again.

## Set up the source

The source needs three things:

1. **Logical decoding.** Set `wal_level = logical` and restart Postgres. Managed services
   have their own switch for it (`rds.logical_replication` on Amazon RDS,
   `cloudsql.logical_decoding` on Cloud SQL).
2. **A role that may replicate** and owns the table, since the node creates a publication
   for it:

   ```sql
   ALTER ROLE brokoli WITH REPLICATION;
   ALTER TABLE public.orders OWNER TO brokoli;
   ```

3. **Room for one replication slot per node.** Compare `max_replication_slots` and
   `max_wal_senders` with the number of tables you capture. Both default to 10.

No extension is installed on the source. The node reads Postgres's own `pgoutput` format.

## Configure the node

```json
{
  "id": "orders",
  "type": "migrate",
  "name": "Follow orders",
  "config": {
    "cdc": true,
    "source_conn_id": "shop",
    "source_table": "public.orders",
    "source_query": "SELECT * FROM public.orders",
    "dest_conn_id": "warehouse",
    "dest_table": "orders",
    "key_columns": ["id"],
    "create_table": true
  }
}
```

| Setting | Meaning |
| --- | --- |
| `cdc` | `true` reads the change log. |
| `source_table` | The table to capture, with its schema if it is not in the search path. |
| `source_query` | What the first run copies. |
| `key_columns` | The columns that identify a row. Required. |
| `delete_policy` | `soft_delete` keeps removed rows and stamps `__brokoli_deleted_at`. |
| `cdc_max_batch` | How many changes one run applies before it stops. Default 10000. |

The changes are written with an upsert, whatever `mode` says. A destination that has none,
such as ClickHouse or BigQuery, is refused before anything is created on the source.

`key_columns` must be the table's primary key. Postgres sends only the primary key of a
deleted row. To use other columns, make the source send the whole old row:

```sql
ALTER TABLE public.orders REPLICA IDENTITY FULL;
```

Without either, the run fails and names the missing column.

## What a run does

- **First run.** Creates a publication and a replication slot, copies the table, and
  stores the log position from before the copy. The next run repeats any change made
  during the copy, which has no effect on a row that already has it.
- **Later runs.** Confirm the stored position to the source, so it can recycle the log
  before it, then read up to the end of the log at that moment. The changes are written
  in one destination transaction and the new position is stored after it commits. If the
  run fails, the next one reads the same changes again.

A run stops at the end of the transaction that reaches `cdc_max_batch`, never inside one.
A larger transaction is read and written in parts of `cdc_max_batch` changes, so its size
does not decide how much memory the worker needs. The parts share the run's destination
transaction: a reader of the destination sees the whole source transaction or none of it.
Only the last state of a row that changed several times in a part is written.

`TRUNCATE` on the source empties the destination table, in order with the other changes.
Under `delete_policy: soft_delete` it marks every row as removed instead. The run log says
when it happens. On a large destination table this takes time, because the rows are
deleted one by one: truncating the destination would lock out its readers.

While a run reads or writes, it reports to the source every 10 seconds, so a slow
destination does not end the connection. A source with a `wal_sender_timeout` below that
does end it. The default is 60 seconds.

Schema changes are not applied: a column added at the source must be added to the
destination before a row that has it arrives.

## Replication slots

A slot makes its database keep WAL until the pipeline has read it. The WAL grows while
the pipeline is disabled or failing, so watch it on the source:

```sql
SELECT slot_name, active,
       pg_size_pretty(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)) AS kept
FROM pg_replication_slots
WHERE slot_name LIKE 'brk\_slot\_%';
```

`max_slot_wal_keep_size` on the source puts a limit on it. A slot that passes the limit is
invalidated by Postgres. Drop it, and the next run copies the table again.

The slot is `brk_slot_<pipeline id>_<node id>` and the publication
`brk_pub_<pipeline id>_<node id>`, with characters other than letters and digits as `_`.
A name longer than 63 characters ends in a digest instead.

Brokoli drops both when the pipeline is deleted, when the node is removed or stops using
`cdc`, and when it is pointed at another table or connection. Pausing a pipeline keeps
them, so it continues where it stopped.

Only one connection can read a slot. When a run has lost its connection, Postgres notices
after `wal_sender_timeout` (60 seconds by default) at the latest, and the slot is taken until
then. The next run waits for it for up to 90 seconds.

### Slots left behind

The change to the pipeline is kept even if the source cannot be reached. The server then
logs a line starting with `[cdc]` that names the slot. v0.29.0 and earlier never
dropped slots. In both cases, drop them on the source by hand once no pipeline uses them:

```sql
SELECT pg_drop_replication_slot('brk_slot_...');
DROP PUBLICATION IF EXISTS "brk_pub_...";
```

### When the slot is gone

If somebody drops the slot of a live pipeline, the next run logs a warning, copies the
table again and starts a new slot. Changes made in between are covered by the copy, except
deletes: a row removed at the source in that time stays in the destination. Empty the
destination table first if that matters.
