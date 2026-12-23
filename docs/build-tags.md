# Build tags

A standard `brokoli` binary has every database and file-store driver in it. Build tags
leave drivers out, for a deployment that wants a smaller binary or fewer dependencies to
review. Without a tag nothing changes.

```bash
bash build-ui.sh
CGO_ENABLED=0 go build -tags minicore_disabled,no_oracle,no_databricks \
  -ldflags "-s -w" -o brokoli .
```

| Tag | Leaves out | Binary size |
| --- | --- | --- |
| none | nothing | 92.0 MB |
| `no_oracle` | Oracle | 77.3 MB |
| `no_databricks` | Databricks | 86.4 MB |
| `no_bigquery` | BigQuery | 86.5 MB |
| `no_clickhouse` | ClickHouse | 86.9 MB |
| `no_snowflake` | Snowflake | 89.2 MB |
| `no_mssql` | SQL Server | 90.6 MB |
| `no_gcs` | Google Cloud Storage files | 91.1 MB |
| `no_azblob` | Azure Blob Storage files | 91.9 MB |
| `no_drivers` | all of the above | 51.9 MB |

Sizes are for linux/amd64 with `-ldflags "-s -w"` and no UI. Drivers share libraries, so
two tags together can save more than the sum of each: BigQuery and Cloud Storage share
Google's client, and Snowflake and Azure Blob share Azure's.

PostgreSQL, MySQL, SQLite, S3 and SFTP are in every build. The server uses the first and
the third for its own database, and S3 for its blob store.

`minicore_disabled` is a tag of the Snowflake driver. It leaves out a native library that
the driver would write to disk and load. Release builds use it, and so should yours.

## Running without a driver

A connection whose driver was left out can still be created, listed and edited. Testing it,
or running a node that uses it, fails with:

```
connection type "oracle" is not supported by this build: its driver was left out by a build tag.
```

`no_drivers` suits a process that runs no nodes, such as one that only schedules. A server
that answers the API needs the drivers even when workers run the nodes, because it tests
connections and previews nodes itself.

Code that embeds the engine can use the same tags. `engine.DryRunBigQuery` does not exist
under `no_bigquery`, because its result is a type of the client library.
