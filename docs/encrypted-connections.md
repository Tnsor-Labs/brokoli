# Encrypted database connections

Whether the traffic between Brokoli and a database is encrypted depends on the
driver and on the options of the connection. Some drivers do not encrypt unless
they are told to, and one of them falls back to open traffic without a word.

## What each type does

| Type | Without an option | To encrypt | To check the certificate too |
|---|---|---|---|
| PostgreSQL, Redshift | Encrypts if the server offers it, and goes on without if not | `sslmode`: `require` | `sslmode`: `verify-full`, with `sslrootcert` for your own CA |
| MySQL | Open | `tls`: `skip-verify` | `tls`: `true` |
| SQL Server | The sign-in is encrypted, the rest only if the server insists | `encrypt`: `true` and `TrustServerCertificate`: `true` | `encrypt`: `true` and `TrustServerCertificate`: `false` |
| ClickHouse | Open | `secure`: `true`, usually on port 9440 | The same: it always checks |
| Oracle | What the server asks for | `ssl`: `true`, usually on port 2484, or `encryption`: `REQUIRED` | `ssl verify`: `true` |
| Snowflake, Databricks, BigQuery | Encrypted and checked | | |

Encryption without a check of the certificate keeps out whoever reads along, but
not someone who takes the place of the server. Across the internet, check the
certificate.

## Set it on a connection

In the interface, fill in the option in the form of the connection. With the
Python SDK:

```python
import os
from brokoli import Client

client = Client("https://brokoli.example.com", api_key=os.environ["BROKOLI_API_KEY"])
client.save_connection(
    "warehouse", "postgres",
    host="db.example.com", port=5432, schema="analytics",
    login="etl", password=os.environ["WAREHOUSE_PASSWORD"],
    extra={"sslmode": "require"},
)
result = client.test_connection("warehouse")
print(result["success"], result.get("encrypted"))  # True True
```

With the TypeScript SDK:

```typescript
import { Client } from "@tnsor-labs/brokoli";

const client = new Client("https://brokoli.example.com", { apiKey: process.env.BROKOLI_API_KEY });
await client.saveConnection("warehouse", {
  type: "postgres",
  host: "db.example.com",
  port: 5432,
  schema: "analytics",
  login: "etl",
  password: process.env.WAREHOUSE_PASSWORD!,
  extra: { sslmode: "require" },
});
console.log(await client.testConnection("warehouse"));
```

`save_connection` replaces the connection. Give all of its settings, not only the
option.

## See whether it is encrypted

**Test connection** says so when the traffic is open:

> Connected successfully (pgx). The traffic to this server is not encrypted: what
> is read and written can be seen on the way. Set the option "sslmode" to
> "require" to encrypt it.

It looks at the connection it has just made, so it is also right about a server
that fell back. In the answer of the API it is `encrypted`, `true` or `false`.
It is missing where neither the driver nor the server can tell: for Oracle, and
for SQL Server if the user may not see the state of the server
(`VIEW SERVER STATE`). There is no message for a database on the same machine.

Behind a pooler such as PgBouncer, it is about the way to the pooler. What the
pooler does after that is its own setting.

## Make it the default

```bash
BROKOLI_CONNECTIONS_TLS_BY_DEFAULT=true
```

Every connection to PostgreSQL, Redshift, MySQL, SQL Server and ClickHouse that
does not say otherwise is then encrypted, as in the column "To encrypt" above. A
connection that has the option keeps its own, also when it turns encryption off.

Set it on the server and on every worker, since each opens its own connections.

Before you turn it on, test your connections. One to a server without TLS works
today and fails afterwards, until you set its option to `disable` (PostgreSQL,
Redshift, SQL Server) or `false` (MySQL, ClickHouse). The message of a failed test
says that this may be the reason.

It does not reach an address that is written into a step instead of a
connection, nor what your own scripts open. It is also not for the database that
Brokoli stores its own data in, which has `BROKOLI_DB_SSLMODE` and is encrypted by
default.
