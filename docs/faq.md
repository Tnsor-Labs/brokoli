# Frequently asked questions

## What is Brokoli?

Brokoli is an open-source, self-hosted ETL and ELT platform. You define pipelines in the visual editor, as YAML or as Python, run them on your own infrastructure and keep control of your data and credentials. There is also a hosted service, Brokoli Cloud, next to the server that anybody can run.

## Where do I start?

Install with the script in the [README](../README.md), run `brokoli serve` and open http://localhost:8080. The examples in the `examples` directory and the documentation at https://docs-brokoli.orkestri.site are the next step.

## Do I need a database server?

No. Brokoli uses a local SQLite file by default, so a first run needs no database server. PostgreSQL is used only when you give a `postgres://` DSN. `--db` takes a SQLite file path or a `postgres://` DSN.

## Which port does Brokoli use?

Port 8080 by default, for both the UI and the API. If that port is taken, start with `brokoli serve --port 9090` and open the address it prints.

## Do I need Python?

Not to run Brokoli itself. Python is only needed if you author pipelines with the Python SDK, which compiles to the same YAML the platform runs, or if a pipeline has a Python code step.

## Where should secrets be stored?

Do not commit secrets to pipeline definitions or to this repository. A password belongs in a connection on the server, named with `conn_id`. Other secrets go into a variable of type secret, written as `${var.api_key}`. There is no `${ENV_VAR}` placeholder, so such a text would be left as it is and the server would use it as the password. Connection passwords are encrypted at rest, and `env://NAME` reads an environment variable of the server. Start with [secret-references.md](secret-references.md) and [secret-stores.md](secret-stores.md) and follow the guide for your provider.

## How do I connect to a data source or destination?

Check whether a guide already exists in this directory for your system, for example [BigQuery](bigquery.md), [Snowflake](snowflake.md) or [Databricks](databricks.md). If there is no guide, open an issue with the system name and the kind of data you want to move, without sharing credentials.

## How do I report a bug or request a feature?

Search the existing issues first. If nothing matches, open a new issue describing what you expected, what happened, and the smallest pipeline or command that shows it. Remove credentials, tokens and private data from logs and screenshots before sharing.
