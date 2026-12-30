# Troubleshooting

This page covers common problems when installing Brokoli, starting the server or running a pipeline. For the full feature list and commands, see the [README](../README.md).

## The `brokoli` command is not found

Install with the script from the README, then check that the install directory is on your `PATH`:

```bash
curl -fsSL https://raw.githubusercontent.com/Tnsor-Labs/brokoli/main/install.sh | sh
brokoli --version
```

If you built from a checkout instead, run the binary from that checkout and note the commit when you ask for help.

## The server does not start or the page does not load

Start the server and open the address it prints:

```bash
brokoli serve
```

By default the UI and API are at http://localhost:8080. If port 8080 is already in use, choose another port with `--port`, for example `brokoli serve --port 9090`, and open that address instead. If the database file cannot be opened, check the path given with `--db` and that the directory is writable. The default database is a local SQLite file, so no database server is needed for a first run.

## A connection test fails

- Check the host, port and database name first. The Brokoli server, or its container, must be able to reach the database, so check that the database accepts connections from that machine, not only from your own computer.
- For PostgreSQL and MySQL, confirm that the user can connect from the server address and that the database accepts connections from outside its container or VPC.
- For Snowflake, BigQuery and Databricks, check the account, warehouse, project and region values against the guide for that system in this directory.
- Never paste passwords, connection strings with credentials, private keys or warehouse tokens into an issue. Remove them from logs and screenshots too.

## A pipeline run fails part way through

Start with the first error in the run output, not the final summary. The run page in the web UI shows which node failed and its log. After fixing the cause, resume the run from the run page instead of starting again, so finished nodes are not run twice. To check a YAML pipeline before running it, use `brokoli test my_pipeline.yaml`. Dry run and preview are in the editor in the web UI. Note which step failed, whether the same pipeline worked before, and what changed in the source data, destination or credentials since the last successful run.

## Data lands in the wrong shape

Check the mapping and transformation nodes before blaming the destination. Note the source column types, the destination column types and one example row with private values removed. A small sample often shows whether the problem is a type conversion, a null value or a renamed field.

**Rows are missing after a step with two steps before it.** Most steps read the rows of one step, the first whose edge leads to them. Only a
union and a join read more. When a step does not get the rows of another one, its log says so:

```
This step reads one input, the rows of "orders". It does not get the 1200 rows of "refunds": a union or a join before it would combine them
```

## Still stuck?

Search existing issues first. If you open a new issue, include your operating system, the Brokoli version from `brokoli --version`, the command you ran, the smallest pipeline that shows the problem and the full error message. Remove credentials, tokens and private data before sharing.
