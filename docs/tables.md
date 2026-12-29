# Steps that work on a whole table

A Python step normally gets its rows one by one, as dicts. It can get them as
one table instead, a [`pyarrow.Table`](https://arrow.apache.org/docs/python/generated/pyarrow.Table.html),
and it can return one:

```python
import pyarrow as pa
import pyarrow.compute as pc

from brokoli import Pipeline, sink_db, source_db, task

with Pipeline("Order totals", schedule="0 5 * * *"):
    orders = source_db("Orders", conn_id="shop", query="SELECT id, amount, quantity FROM orders")

    @task
    def totals(orders: pa.Table) -> pa.Table:
        total = pc.multiply(orders["amount"], orders["quantity"])
        return orders.append_column("total", total)

    sink_db("Save", conn_id="warehouse", table="order_totals", input=totals(orders))
```

The annotation of the first parameter is what asks for a table.

Use a table when the step computes with whole columns: sums, joins, windows,
a model that scores a matrix. Keep the rows when it handles each one on its
own, such as with a request for each.

## Why it is faster

Between two steps, large data is stored as Arrow. For a step on rows, every
value of it becomes JSON and then a Python object, and the result goes the
same way back. A step on a table gets a copy of the stored file, mapped into
memory, and what it returns is stored as it is.

For 200,000 rows of eight columns, with one product per row, from the store to
the store on a laptop:

| | Time |
|---|---|
| on rows | 2.5 s |
| on a table | 0.16 s |

`go test ./engine -run XXX -bench BenchmarkScriptOnATable` measures it on your
machine.

A table also takes less memory. A row of those eight columns is about 900 bytes
of Python objects, and about 80 bytes in a table.

## With other libraries

Any library that reads Arrow can take the table, mostly without a copy. A step
may return any object with the
[Arrow stream interface](https://arrow.apache.org/docs/format/CDataInterface/PyCapsuleInterface.html):
a table or a reader of record batches of pyarrow, or a data frame of polars or
of pandas 2.2 and later.

```python
import polars as pl
import pyarrow as pa

@task
def best_customers(orders: pa.Table) -> pa.Table:
    return (
        pl.from_arrow(orders)
        .group_by("customer")
        .agg(pl.col("amount").sum())
        .sort("amount", descending=True)
        .head(100)
        .to_arrow()
    )
```

```python
import pyarrow as pa

@task
def daily(orders: pa.Table) -> pa.Table:
    frame = orders.to_pandas()
    totals = frame.groupby("day", as_index=False)["amount"].sum()
    return pa.Table.from_pandas(totals)
```

An index of a pandas frame becomes a column if it has a name, and is left out if
it has none.

A result that is larger than memory can be a reader. The batches are written as
they are made:

```python
import pyarrow as pa

@task
def cleaned(orders: pa.Table):
    def batches():
        for batch in orders.to_batches(max_chunksize=50_000):
            yield batch.filter(batch["amount"].is_valid())
    return pa.RecordBatchReader.from_batches(orders.schema, batches())
```

## Without the SDK

`input_as: "table"` in the config of a `code` step with a Python script makes
`rows` a table. Its columns are also in `columns`, as always. The script leaves
its table in `output_data`:

```python
import pyarrow.compute as pc

output_data = rows.append_column("total", pc.multiply(rows["amount"], rows["quantity"]))
```

A Python `task` step takes the same setting. There the bundle's function gets
the table.

A script or a task on rows may return a table too, without any setting. With the
SDK, a step on rows that returns a pandas data frame returns its rows, as before.

## What it needs

The Python that runs the step has to have `pyarrow`. The step fails and says so
if it does not. In your own image:

```dockerfile
RUN pip install pyarrow
```

A step can use another interpreter with `python_path`. A step with a
`task_bundle` cannot take a table, since only the standard library can be
imported in it.

With a [memory limit](code-execution-policy.md) on the step, leave room for
pyarrow. It reserves more address space than it uses, and the limit is on the
address space.

The server has to advertise the `task-tables-v1` execution feature. An SDK does
not deploy such a step to a server without it.

## On a worker

A step on a table only goes to a worker that has tables, so during an upgrade it
waits for a new one. A `task` step with more than 10,000 rows is sent its table
as Arrow. For the 200,000 rows above that is 16 MB instead of 31 MB, and a tenth
of a second of work instead of one, on the server and the worker together.
`BenchmarkTableForAWorker` measures it. When a row holds a value without an Arrow
type, such as a list, the rows are sent as text and the worker makes the table.

## Types

A column has the same type wherever its rows come from. It does not depend on
the database, nor on whether the step runs on the server or on a worker.

| In the rows | In the table that the step gets |
|---|---|
| whole number | `int64` |
| number | `float64` |
| true or false | `bool` |
| text, and dates, times and decimals, which are text in rows | `string` |
| bytes | `binary` |
| a list or an object | as pyarrow makes it from the values |
| missing, or null | null |

A column with whole numbers and others is `float64`. A column that is null in
every row is `string`.

What a step returns becomes this in the next one:

| In the table that the step returns | In the rows |
|---|---|
| any integer | whole number. One past the range of `int64` is an error. |
| any float | number |
| `bool` | true or false |
| `string`, or a dictionary of them such as a category | text |
| `binary` | bytes |
| date | text, `2026-12-29` |
| timestamp | text in UTC, `2026-12-29T10:00:00Z` |
| decimal | text with all its digits |
| list, struct, map, time, duration | an error that names the column: convert it, or return rows |

Two columns cannot have the same name.

The contract of a `task` step applies to a table as it does to rows, and `NaN`
is refused in what such a task returns. Leave a missing number null.
