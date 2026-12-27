# Troubleshooting

This page covers the problems people most often hit when installing Brokoli, connecting it to a database or running a pipeline. For the full feature list and commands, see the [README](../README.md).

## The `brokoli` command is not found

Install from the repository, then check that the Go bin directory is on your `PATH`:

```bash
go install github.com/Tnsor-Labs/brokoli@latest
brokoli --help
```

If you built from a checkout instead, run the binary from that checkout and note the commit. Confirm that `go version` works in the same terminal.

## A connection test fails

- Check the host, port and database name first. A connection that works from another client on the same machine rules out most network problems.
- For PostgreSQL and MySQL, confirm that the user can connect from your address and that the database accepts connections from outside its container or VPC.
- For Snowflake, BigQuery and Databricks, check the account, warehouse, project and region values as well as the credentials.
- Never paste passwords, connection strings with credentials, private keys or warehouse tokens into an issue. Replace them with placeholders and keep the structure.

## A pipeline run fails part way through

Note which node failed and whether earlier nodes completed. Try the smallest pipeline that still shows the problem, ideally one source and one destination, then add nodes back until it fails again. Include the pipeline shape, the node types and the exact error, with credentials and private table contents removed.

## Data lands in the wrong shape

Check the mapping and transformation nodes before blaming the destination. Note the source column types, the destination column types and one example row with private values replaced. If a quality check rejected the data, include the check name and the reason it printed.

## The embedded UI does not load

Brokoli ships as one binary with the UI embedded, so there is no separate frontend to start. Confirm that the binary is running, note the address it printed and try that address in a fresh browser window. Include your browser name and version and any browser console error, with private details removed.

## Still stuck

Open an issue with your operating system, Go version, Brokoli version or commit, the database type, what you expected, what happened instead and the steps that reproduce it. For security problems, follow [SECURITY.md](../SECURITY.md). To contribute, read [CONTRIBUTING.md](../CONTRIBUTING.md).
