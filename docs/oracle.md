# Oracle

Database nodes read from Oracle and write to it through an `oracle`
connection. The driver is [go-ora](https://github.com/sijms/go-ora), a pure-Go
implementation of Oracle's network protocol. It needs no Oracle Instant
Client and no CGO, so the single static binary keeps working on every
release target.

`source_db`, `sink_db`, `migrate` in both directions and **Test connection**
work against it. Writes append, overwrite or upsert, and can create the table:
see [Writing to Oracle](#writing-to-oracle).

- [Connection configuration](#connection-configuration)
- [Reading through the native driver (experimental)](#reading-through-the-native-driver-experimental)
- [Driver options](#driver-options)
- [Python](#python)
- [TypeScript](#typescript)
- [How values come back](#how-values-come-back)
- [Column names](#column-names)
- [Large results](#large-results)
- [Writing to Oracle](#writing-to-oracle)
- [Testing the connection](#testing-the-connection)
- [Security](#security)
- [Testing against Oracle Database Free](#testing-against-oracle-database-free)

## Connection configuration

Create a connection of type **Oracle**:

| Field | Required | Meaning |
| --- | --- | --- |
| `host` | yes | The listener's host name or address. |
| `port` | no | The listener's port. `0` or empty means `1521`. |
| `schema` | yes, unless `sid` is set | The **service name**, such as `ORCLPDB1` or `FREEPDB1`. For a pluggable database, use the PDB's service, not the container's. |
| `login` | yes | The database user. |
| `password` | yes | The user's password. It can be a [secret reference](secret-references.md). |
| `extra` | no | A JSON object of [driver options](#driver-options). |

The connection becomes this URI, which is what the driver receives:

```text
oracle://etl_reader:<password>@db.example.com:1521/ORCLPDB1
```

The login and password are URL-escaped when the URI is built, so a password
containing `@`, `/`, `:` or `#` works as typed. The URI is never shown by
the API, and the password is removed from any error the driver reports
(see [Security](#security)).

## Driver options

`extra` accepts these go-ora options, and only these. Anything else is
dropped, so an `extra` value cannot redirect the connection to another host,
user or service.

| Key | Example | Meaning |
| --- | --- | --- |
| `sid` | `"ORCL"` | Connect by SID instead of service name, for an old non-CDB database. |
| `instance name` | `"orcl2"` | Connect to one named instance of a RAC service. |
| `ssl` | `true` | Use TCPS. The listener must have a TCPS endpoint, usually on port 2484. |
| `ssl verify` | `true` | Verify the server's certificate. Leave it on; turn it off only for a test server with a self-signed certificate. |
| `connect timeout` | `30` | Seconds to wait for the listener. |
| `encryption` | `"required"` | Oracle native network encryption: `required`, `requested`, `accepted` or `rejected`, matching the server's `SQLNET.ENCRYPTION_SERVER`. |
| `data integrity` | `"required"` | Native network checksums, with the same values as `encryption`. |

For a server that requires TLS:

```json
{"ssl": true, "ssl verify": true}
```

**Oracle wallets are not supported.** A go-ora wallet is a directory on the
worker. A connection that could name one could point at another
workspace's wallet on a shared worker, so the option is not accepted. Use
TCPS with a certificate signed by a CA the worker trusts, or native network
encryption.

## Python

Pass the connection ID as `conn_id`:

```python
from brokoli import Pipeline, sink_file, source_db

with Pipeline("Oracle export") as pipeline:
    orders = source_db(
        "Read orders",
        query="SELECT order_id, customer_id, amount, created_at FROM sales.orders",
        conn_id="erp-oracle",
    )
    sink_file(
        "Write orders",
        input=orders,
        path="exports/orders.csv",
        format="csv",
    )
```

## TypeScript

The TypeScript option is `connId`:

```typescript
import { Pipeline } from "@tnsor-labs/brokoli";

const pipeline = new Pipeline("Oracle export");
const orders = pipeline.sourceDb("Read orders", {
  query: "SELECT order_id, customer_id, amount, created_at FROM sales.orders",
  connId: "erp-oracle",
});
pipeline.sinkFile("Write orders", orders, {
  path: "exports/orders.csv",
  format: "csv",
});
```

The query is Oracle SQL, sent as written: `FETCH FIRST n ROWS ONLY` rather
than `LIMIT`, `FROM dual` for a query with no table.

## How values come back

Oracle stores every integer as `NUMBER`, and go-ora returns every `NUMBER`
as its decimal text. Brokoli decodes that text into the value it
represents, and never rounds:

| Oracle value | Arrives as | Example |
| --- | --- | --- |
| A whole `NUMBER` in the 64-bit range | 64-bit integer, exact | `9223372036854775807` |
| A `NUMBER` with at most 15 significant digits | double | `1.5`, `0.1` |
| A `NUMBER` with more digits than a double keeps | text, every digit | `12345678901234567890123` |
| `BINARY_DOUBLE` | double | `2.5` |
| `BINARY_FLOAT` | single-precision float | `1.25` |
| `VARCHAR2`, `CHAR`, `NVARCHAR2`, `CLOB` | text | |
| `DATE`, `TIMESTAMP`, `TIMESTAMP WITH TIME ZONE` | timestamp | |
| `NULL` | null | |

The 15-digit rule is what makes the double exact: any decimal with 15
significant digits survives the round trip through a double unchanged. A
16-digit value might not, so it stays text rather than change silently. To
get a number anyway, round it in the query (`ROUND(amount, 2)`) or cast it to
`BINARY_DOUBLE` and accept the rounding.

**Empty strings are nulls.** Oracle stores `''` as `NULL`, in
`VARCHAR2` and `CHAR` alike, so an empty value read from Oracle arrives as
null. Brokoli passes it through as it arrives, and does not guess which
nulls were empty strings. A transform comparing a column to `""` will not
match those rows. Test for null instead, or use `NVL(column, 'x')` in the
query. A test pins this.

An Oracle `DATE` has a time part. It arrives as a timestamp, midnight when
the time part is zero.

## Column names

Oracle folds unquoted names to upper case, so
`SELECT order_id FROM orders` produces a column named `ORDER_ID`. Downstream
nodes, transforms and file headers see that name. To keep lower case, quote
the alias: `SELECT order_id AS "order_id" FROM orders`.

## Large results

`source_db` reads through the same paths as every other database. Results
that fit the worker's memory budget are read whole. The streaming path reads
Oracle in batches and holds one batch at a time, with the same value
decoding. The integration tests read a 2,500-row result in 1,000-row batches
and check every value.

A `migrate` node can read from Oracle and write to another database, for
example Oracle into PostgreSQL. Destination columns are matched
by name, so alias the source columns to the destination's names. For a
lower-case PostgreSQL table, quote them, as in
`SELECT order_id AS "order_id" FROM sales.orders`. Otherwise the load
fails with `column "ORDER_ID" ... does not exist`.

## Writing to Oracle

```python
from brokoli import Pipeline, sink_db, source_db

with Pipeline("Orders to the ERP") as pipeline:
    orders = source_db(
        "Read orders",
        query="SELECT order_id, amount, created_at FROM orders",
        conn_id="shop-postgres",
    )
    sink_db(
        "Write orders",
        input=orders,
        table="sales.orders",
        mode="upsert",
        key_columns=["order_id"],
        create_table=True,
        conn_id="erp-oracle",
    )
```

```typescript
import { Pipeline } from "@tnsor-labs/brokoli";

const pipeline = new Pipeline("Orders to the ERP");
const orders = pipeline.sourceDb("Read orders", {
  query: "SELECT order_id, amount, created_at FROM orders",
  connId: "shop-postgres",
});
pipeline.sinkDb("Write orders", orders, {
  table: "sales.orders",
  mode: "upsert",
  keyColumns: ["order_id"],
  createTable: true,
  connId: "erp-oracle",
});
```

Rows are sent with array binding: one `INSERT` carries the values of 2,000
rows. Everything a node writes is one transaction.

| Mode | What it does |
| --- | --- |
| `append` | Adds the rows. |
| `overwrite` | Runs `DELETE FROM`, then adds the rows, in one transaction. A load that fails leaves the old rows. `truncate` is ignored, because `TRUNCATE` commits at once in Oracle. |
| `upsert` | Loads the rows into a private temporary table, then runs one `MERGE` on `key_columns`: a row with the key is updated in the columns that the rows have, and others are inserted. Of the rows with one key the last one wins, or what `dedup_policy` says: `latest`, `first` or `fail`. The table needs no unique key for this. |

An upsert needs Oracle 18c or later, for the private temporary table, and a user
with the `CREATE TABLE` privilege. The table is visible to that session alone
and is gone with the transaction.

### Names

`orders` means `ORDERS`, as it does in a query. If the table has a name or a
column spelled exactly as you write it, that one is taken first, so a table
created as `"orders"` with quotes can be written to as well. The same goes for
column names: rows from PostgreSQL with a column `order_id` fill `ORDER_ID`.
Put the owner before a dot: `sales.orders`.

A column that the table does not have fails the run before anything is written.

### Creating the table

`create_table` makes the table when it is not there, with names in upper case,
so `SELECT * FROM orders` finds it. A name with a space or another character
that needs quotes keeps its spelling. The columns get the types that the source
declares where it can tell, and types that fit the values otherwise:

| Value | Column |
| --- | --- |
| Whole number | `NUMBER(5)`, `NUMBER(10)` or `NUMBER(19)` |
| Decimal | `NUMBER(p,s)`, or `NUMBER` without a declared precision |
| Double, float | `BINARY_DOUBLE`, `BINARY_FLOAT` |
| Boolean | `NUMBER(1)`: 1 or 0 |
| Text | `VARCHAR2(n CHAR)` for a declared length up to 4,000, `VARCHAR2(4000)` without one, `CLOB` for a longer one |
| Date, timestamp, timestamp with a zone | `DATE`, `TIMESTAMP(6)`, `TIMESTAMP(6) WITH TIME ZONE` |
| Bytes | `RAW(n)` up to 2,000, else `BLOB` |
| JSON | `CLOB` |

A time of day and a decimal with more than 38 digits have no such column.
Create the table yourself and choose how to store them. Do the same for text
without a declared length that is longer than 4,000 bytes: `VARCHAR2(4000)`
refuses it, and a `CLOB` column takes it.

With `upsert`, the key columns become the primary key. Creating a table commits
in Oracle, so a load that then fails leaves the new, empty table behind.

A `migrate` node with `create_table` also adds the columns that the source has
gained, unless its `drift_policy` says otherwise.

### Values

- Numbers arrive exactly, doubles included. A `NUMBER(p,s)` rounds to its scale,
  as it does for any statement. A plain `NUMBER` keeps 38 digits, and a value
  with more of them is refused rather than cut.
- **An empty text is stored as `NULL`**, and so are zero bytes. Oracle does not
  tell them apart. An empty key never matches, so an upsert inserts that row each
  time, or fails on the primary key.
- A `DATE` or `TIMESTAMP` column gets the time in UTC. A column with a time zone
  keeps the zone of the value. A text in one of the usual forms, such as
  `2024-01-02 03:04:05`, is read as a date.
- A value that the column cannot hold fails the run. Nothing is written then.

### What is refused

| What | Instead |
| --- | --- |
| A value over 4,000 bytes for a `CLOB` column, or 2,000 for a `BLOB`, in an `upsert` | A private temporary table has no such columns. Append, or overwrite the table |
| `migrate` with `cdc`, or `delete_policy` `soft_delete` | Overwrite the table to drop the rows that the source no longer has |
| `sink_db` after a `sql_generate` node | Give the sink the rows and a table |

A managed sync that sets bad rows aside cannot do that in Oracle: a bad row
fails the run, and nothing is written.

## Reading through the native driver (experimental)

On a worker that can run native drivers, an Oracle connection can be pinned
to the `orkidea` driver build. Its `source_db` reads then go through that
driver instead of go-ora: decimals arrive exactly as decimal strings, and a
`NUMBER` without a declared precision arrives as its exact decimal text. The
connection's other nodes, and every write, are unchanged. The driver is
experimental, and some settings described above are not available with it.
See [Oracle connections](native-drivers.md#oracle-connections) for the
differences and the settings it accepts.

## Testing the connection

**Test connection** opens the same driver, with the same URI, that a run
uses, and pings the server. That covers the listener, the service name, TLS,
and the credentials. A failure is reported without detail in the UI. The
reason goes to the server log, with the password removed.

## Security

- **Credentials** are stored like every other connection's and can be
  secret references. They are URL-escaped into the URI, never interpolated
  into SQL.
- **Errors.** go-ora quotes the whole connection string when it cannot
  parse it, for example `parse "oracle://user:secret@bad host:1521/x"`. The
  password is removed, in both its escaped and plain forms, from every open
  and ping error before it reaches a run log or the server log.
- **Driver options** are an allowlist. Wallets are excluded, because they
  would let a connection name a directory on the worker.
- **Least privilege.** A pipeline that reads needs `CREATE SESSION` and
  `SELECT` on what it reads. One that writes needs `SELECT` and `INSERT` on the
  table, `UPDATE` for an upsert, `DELETE` for an overwrite, and `CREATE TABLE`
  for an upsert and for `create_table`, which also needs a quota on the
  tablespace.

## Testing against Oracle Database Free

The tests run against Oracle Database Free, using the
[gvenzl/oracle-free](https://github.com/gvenzl/oci-oracle-free) image pinned
by digest in `docker-compose.test.yml`. The image is about 2 GB, so the
service sits behind a compose profile and a plain `up -d` does not pull it:

```sh
docker compose -f docker-compose.test.yml up -d --wait oracle
export BROKOLI_TEST_ORACLE_URL='oracle://brokoli:p%40ss%2Fw%3Ard%231@127.0.0.1:25544/FREEPDB1'
go test ./engine -run '^TestOracle' -v
go test ./api -run '^TestOracleConnectionTest' -v
```

The application user's password is `p@ss/w:rd#1` on purpose, to prove that
URL syntax in a credential survives the trip to the driver. CI runs the same
tests in the `Test (Oracle / oracle-free)` job.

Against the server, the tests cover:

- the value decoding in the table above, on both the whole-result and the
  streaming path, including a multi-batch stream;
- the column probe;
- a saved connection read through a real run, keeping a 64-bit value exact;
- **Test connection** with the right and a wrong password;
- writes: difficult values for every column type, 5,000 random doubles, a failed
  overwrite, upserts with each `dedup_policy`, names with and without quotes,
  and created tables. The one from PostgreSQL types also needs
  `BROKOLI_TEST_POSTGRES_URL`.

Without a server, they cover:

- that the driver is compiled in;
- that connection errors carry no password;
- the decoding rules;
- that a write mode that does not exist is refused, and that no write goes
  around the array writer.
