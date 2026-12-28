# Frequently asked questions

## What is Brokoli?

Brokoli is an open-source, self-hosted ETL and ELT platform. You define pipelines as YAML or Python, run them on your own infrastructure and keep control of your data and credentials. There is no hosted account to create before you can try it.

## Where do I start?

Install with the script in the [README](../README.md), run `brokoli serve` and open http://localhost:8080. The examples in the `examples` directory and the documentation at https://docs-brokoli.orkestri.site are the next step.

## Do I need a database server?

No. Brokoli uses a local SQLite file by default, so a first run needs no database server. Use `--db` to choose a different database file path.

## Which port does Brokoli use?

Port 8080 by default, for both the UI and the API. If that port is taken, start with `brokoli serve --port 9090` and open the address it prints.

## Do I need Python?

Not to run Brokoli itself. Python is only needed if you author pipelines with the Python SDK, which compiles to the same YAML the platform runs.

## Where should secrets be stored?

Do not commit secrets to pipeline definitions or to this repository. Use `${ENV_VAR}` placeholders in the YAML and let the runtime interpolate them, or use a secret store. Start with [secret-references.md](secret-references.md) and [secret-stores.md](secret-stores.md) and follow the guide for your provider.

## How do I connect to a data source or destination?

Check whether a guide already exists in this directory for your system, for example [BigQuery](bigquery.md), [Databricks](databricks.md), [Oracle](oracle.md), [Snowflake](snowflake.md) or [S3 file delivery](s3-file-delivery.md). Those guides cover the connection details that differ between systems.

## How do I report a bug or request a feature?

Search the existing issues first. If nothing matches, open a new issue describing what you expected, what happened and the steps to reproduce it, with the Brokoli version from `brokoli --version`. Please remove credentials, connection strings and private data before posting.
