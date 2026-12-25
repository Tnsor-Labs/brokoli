# BigQuery

BigQuery connections use a secret-free URI:

```text
bigquery://project/dataset?location=EU&billing_project=billing-project
```

`billing_project` is optional. When set, jobs are billed to and draw quota
from that project instead of the one that holds the data. It must be a Google
Cloud project ID, and the identity the connection uses needs
`serviceusage.services.use` on it. It takes precedence over a quota project
named inside a service-account key.

Set the connection `schema` to `project.dataset`. Put a service-account JSON
document in the encrypted `extra` value or behind `ExtraRef`. The document must
have `"type": "service_account"`; credentials are never placed in the URI or
pipeline configuration. Without a key, the worker uses its machine identity.
The ambient identity can be denied with `BROKOLI_SECRET_STORE_AMBIENT=deny`.

For workload identity federation, use an `extra` object with no secret
credentials:

```json
{
  "auth_method": "oidc",
  "provider": "//iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/brokoli/providers/runs",
  "service_account": "loader@acme-analytics.iam.gserviceaccount.com",
  "token_audience": "optional-custom-audience"
}
```

`provider` is required. `service_account` and `token_audience` are optional.
The worker's configured OIDC token source supplies the short-lived token; an
OIDC connection fails if the deployment has no token source. **Test
connection** uses the same token source, for the connection's workspace and ID.

The token names the connection by its immutable ID, not its name, so renaming
a connection does not change what the customer's trust configuration matches.

A token source that reads tokens from disk (`BROKOLI_OIDC_TOKEN_FILES`, such
as a Kubernetes projected service-account token) is the machine's own
identity, not the workspace's. Where `BROKOLI_SECRET_STORE_AMBIENT=deny`, it
is refused like any machine identity; a server that runs pipelines for several
workspaces needs a token source that issues a token per workspace. See
[workload identity](workload-identity.md).

`auth_method` is either `oidc` or absent (a service-account key, or the
machine's identity). Any other value is refused by name.

Source queries are standard GoogleSQL query jobs. Every query has a default
`maximum_bytes_billed` of 10 GiB; set `maximum_bytes_billed` in `extra` to
override it. Column discovery uses a free dry run. Query and load jobs carry
Brokoli labels for attribution, and outbound requests use the worker's network
policy.

A source reads the result in batches, so its size is not limited by the
worker's memory. Values arrive as they do from the other databases:

| BigQuery type | Value |
| --- | --- |
| `NUMERIC`, `BIGNUMERIC` | a whole number, a number of up to 15 digits, or else text with every digit |
| `DATE`, `DATETIME`, `TIMESTAMP` | a timestamp in UTC |
| `TIME`, `INTERVAL` | text |
| `ARRAY`, `STRUCT`, `RANGE` | a list, an object, an object with `start` and `end` |

Sink writes are load jobs:

- `append` uses `WRITE_APPEND`.
- `overwrite` uses `WRITE_TRUNCATE_DATA` and preserves the existing table schema.
  A result without rows has nothing to load, so the table is emptied with
  `TRUNCATE TABLE`, which keeps the schema too.
- A table that does not exist is created.
- `upsert` and unknown modes are refused. When the node names a `uri`, saving
  the pipeline already reports the upsert.

The local emulator is opt-in. Start it with `docker compose -f
docker-compose.test.yml up -d bigquery`, set
`BROKOLI_BIGQUERY_ENDPOINT=http://localhost:25538` and
`BROKOLI_OUTBOUND_ALLOW_LOOPBACK=true`, then run the BigQuery integration test.
The emulator cannot prove `WRITE_TRUNCATE_DATA`, `maximum_bytes_billed`, or
atomic failure behavior; those require an opt-in live Google Cloud test.

The Storage Read and Write APIs, SQL pushdown, and BigQuery upsert are not
supported in this phase. A load holds its input in memory.
