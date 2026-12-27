# Frequently asked questions

## What is Brokoli?

Brokoli is a self-hosted data pipeline orchestration tool. It is designed for teams that want to run and manage their own pipelines rather than handing that control to a hosted service.

## Where do I start?

Start with the [README](../README.md) for installation and first steps, then use the guides in this `docs` directory for specific topics such as connections, secret stores and file delivery.

## Where should secrets be stored?

Do not commit secrets to pipeline definitions or to this repository. Brokoli documents secret references and external secret stores, so start with [secret-references.md](secret-references.md) and [secret-stores.md](secret-stores.md) and follow the guide for your provider.

## How do I connect to a data source or destination?

Check whether a guide already exists in this directory for your system, for example BigQuery, Databricks, Oracle, Snowflake or S3 file delivery. Those guides cover the connection details that differ between systems.

## A pipeline run failed. What should I check first?

1. Read the first error in the run output, not only the final summary.
2. Confirm that the source and destination are reachable from the host running Brokoli.
3. Check that the credentials and secret references used by the pipeline are still valid.
4. Re-run with the smallest input that reproduces the problem.
5. If it still fails, open an issue with the Brokoli version, the relevant configuration with secrets removed, and the full error output.

## How do I report a bug or request a feature?

Search the existing issues first. If nothing matches, open a new issue describing what you expected, what happened, and the steps to reproduce it. Please remove credentials, connection strings and private data before posting logs.

## Can I contribute?

Yes. Read [CONTRIBUTING.md](../CONTRIBUTING.md), keep each pull request focused on one change, and explain how you tested it.
