package api

import (
	"net/http"
)

// ConnectionTypes returns available connection type metadata.
//
// description and icon are presentation metadata for the connection
// catalog: description is the one-line card copy, icon names an entry in
// the UI's icon set (ui/src/lib/icons.ts). Additive — clients that only
// know type/label/fields keep working; the UI falls back to a monogram
// tile when an icon name is missing from its set.
func ConnectionTypes(w http.ResponseWriter, r *http.Request) {
	types := []map[string]any{
		// Databases
		{"type": "postgres", "label": "PostgreSQL", "category": "database", "icon": "connPostgres",
			"description": "Open-source relational database with strong standards compliance",
			"fields":      []string{"host", "port", "schema", "login", "password"}},
		{"type": "mysql", "label": "MySQL", "category": "database", "icon": "connMysql",
			"description": "The most widely used open-source relational database",
			"fields":      []string{"host", "port", "schema", "login", "password"}},
		{"type": "clickhouse", "label": "ClickHouse", "category": "database", "icon": "connGeneric",
			"description": "Column-oriented analytical database. Steps read, append and overwrite, but cannot upsert",
			"fields":      []string{"host", "port", "schema", "login", "password"},
			"hints":       map[string]string{"port": "9000 (native protocol)", "schema": "database name"}},
		{"type": "snowflake", "label": "Snowflake", "category": "database", "icon": "connSnowflake",
			"description": "Cloud data warehouse. Steps can read from it, not write to it",
			"fields":      []string{"host", "port", "schema", "login", "password", "extra"},
			"hints":       map[string]string{"host": "account.snowflakecomputing.com", "schema": "database/schema", "extra": `{"warehouse": "COMPUTE_WH", "role": "ANALYST"} — authenticator, if set, must be "snowflake"`}},
		{"type": "redshift", "label": "Amazon Redshift", "category": "database", "icon": "connRedshift",
			"description": "AWS's managed petabyte-scale data warehouse",
			"fields":      []string{"host", "port", "schema", "login", "password"},
			"hints":       map[string]string{"host": "cluster.region.redshift.amazonaws.com", "port": "5439"}},
		{"type": "bigquery", "label": "Google BigQuery", "category": "database", "icon": "connBigquery",
			"description": "Serverless data warehouse of Google Cloud. Steps read and write",
			"fields":      []string{"schema", "extra"},
			"hints":       map[string]string{"schema": "project_id.dataset", "extra": `Service account JSON, location and optional billing project`}},
		{"type": "databricks", "label": "Databricks", "category": "database", "icon": "connDatabricks",
			"description": "SQL warehouse of a lakehouse. Steps can read from it, not write to it",
			"fields":      []string{"host", "port", "schema", "password", "extra"},
			"hints":       map[string]string{"host": "workspace.cloud.databricks.com (hostname only)", "password": "Personal access token (dapi...)", "schema": "Warehouse HTTP path: /sql/1.0/warehouses/<id>"}},
		{"type": "oracle", "label": "Oracle", "category": "database", "icon": "connOracle",
			"description": "Relational database of Oracle. Steps read, append, overwrite and upsert",
			"fields":      []string{"host", "port", "schema", "login", "password", "extra"},
			"hints":       map[string]string{"port": "1521", "schema": "service name", "extra": `{"ssl": true, "ssl verify": true}`}},
		{"type": "mssql", "label": "SQL Server", "category": "database", "icon": "connMssql",
			"description": "Relational database of Microsoft. Steps read and write",
			"fields":      []string{"host", "port", "schema", "login", "password"}},
		{"type": "sqlite", "label": "SQLite", "category": "database", "icon": "connSqlite",
			"description": "Zero-configuration embedded database in a single file",
			"fields":      []string{"host"}},
		{"type": "flightsql", "label": "Flight SQL", "category": "database", "icon": "connGeneric",
			"description": "Any server that speaks Apache Arrow Flight SQL. Steps read from it through an installed driver",
			"fields":      []string{"host", "port", "login", "password"}},
		// Cloud Storage
		{"type": "s3", "label": "Amazon S3", "category": "storage", "icon": "connS3",
			"description": "Object storage of AWS, and services that speak the same protocol",
			"fields":      []string{"extra"},
			"hints":       map[string]string{"extra": `{"bucket": "my-bucket", "region": "us-east-1", "access_key": "...", "secret_key": "..."}`}},
		{"type": "gcs", "label": "Google Cloud Storage", "category": "storage", "icon": "connGcs",
			"description": "Object storage of Google Cloud. Steps read and write files in a bucket",
			"fields":      []string{"extra"},
			"hints":       map[string]string{"extra": `{"bucket": "my-bucket", "credentials": "<service-account JSON key>"} — or "auth_method": "oidc" with "provider" (and optional "service_account") instead of a key; with neither, the worker's own identity where allowed`}},
		{"type": "azure_blob", "label": "Azure Blob Storage", "category": "storage", "icon": "connAzureBlob",
			"description": "Object storage of Microsoft Azure. Steps read and write files in a container",
			"fields":      []string{"extra"},
			"hints":       map[string]string{"extra": `{"container": "my-container", "account": "storageaccount", "key": "..."} — or "sas_token" instead of "key"; optional "endpoint" for a sovereign cloud, private endpoint or Azurite`}},
		// APIs & Other
		{"type": "http", "label": "HTTP / REST API", "category": "api", "icon": "connHttp",
			"description": "Any address that answers over HTTP: APIs, webhooks, exports",
			"fields":      []string{"host", "port", "login", "password", "extra"}},
		{"type": "sftp", "label": "SFTP / SSH", "category": "api", "icon": "connSftp",
			"description": "Files on a server, over SSH. Steps read and write them",
			"fields":      []string{"host", "port", "schema", "host_key", "login", "password", "extra"},
			"hints": map[string]string{
				"host_key": "SHA256:...",
				"schema":   "/upload (empty: the login directory)",
				// #nosec G101 -- a placeholder shown in the form, not a key
				"extra": `{"private_key": "-----BEGIN OPENSSH PRIVATE KEY-----...", "passphrase": "..."}`,
			}},
		{"type": "generic", "label": "Generic", "category": "other", "icon": "connGeneric",
			"description": "Any other system, with your own settings",
			"fields":      []string{"host", "port", "login", "password", "extra"}},
	}
	writeJSON(w, http.StatusOK, types)
}
