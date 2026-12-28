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

- Check the host, port and database name first. A connection that works from another client on the same machine rules out most network problems.
- For PostgreSQL and MySQL, confirm that the user can connect from your address and that the database accepts connections from outside its container or VPC.
- For Snowflake, BigQuery and Databricks, check the account, warehouse, project and region values as well as the credentials.
- Never paste passwords, connection strings with credentials, private keys or warehouse tokens into an issue. Replace them with placeholders and keep the structure.

## A pipeline run fails part way through

Use the pipeline validate, dry-run and preview commands with sample data to narrow the problem down before a full run. Note which node failed and whether earlier nodes completed, and check the logs and per-node run stats for the failing node. Try the smallest pipeline that still shows the problem, then add nodes back until it fails again. Include the pipeline shape, the node types and the exact error, with credentials and private table contents removed.

## Data lands in the wrong shape

Check the mapping and transformation nodes before blaming the destination. Note the source column types, the destination column types and one example row with private values replaced. If a quality check rejected the data, include the check name and the reason it reported.
