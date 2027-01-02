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
			"description": "Column-oriented analytical database. Read, append and overwrite supported; upsert has no ClickHouse equivalent",
			"fields":      []string{"host", "port", "schema", "login", "password"},
			"hints":       map[string]string{"port": "9000 (native protocol)", "schema": "database name"}},
		{"type": "snowflake", "label": "Snowflake", "category": "database", "icon": "connSnowflake",
			"description": "Cloud data warehouse with separated storage and compute. Query only: source_db reads; sink_db and migrate refuse to write to it",
			"fields":      []string{"host", "port", "schema", "login", "password", "extra"},
			"hints":       map[string]string{"host": "account.snowflakecomputing.com", "schema": "database/schema", "extra": `{"warehouse": "COMPUTE_WH", "role": "ANALYST"} — authenticator, if set, must be "snowflake"`}},
		{"type": "redshift", "label": "Amazon Redshift", "category": "database", "icon": "connRedshift",
			"description": "AWS's managed petabyte-scale data warehouse",
			"fields":      []string{"host", "port", "schema", "login", "password"},
			"hints":       map[string]string{"host": "cluster.region.redshift.amazonaws.com", "port": "5439"}},
		{"type": "bigquery", "label": "Google BigQuery", "category": "database", "icon": "connBigquery",
			"description": "Serverless data warehouse on Google Cloud. Reads and atomic load-job writes supported",
			"fields":      []string{"schema", "extra"},
			"hints":       map[string]string{"schema": "project_id.dataset", "extra": `Service account JSON, location and optional billing project`}},
		{"type": "databricks", "label": "Databricks", "category": "database", "icon": "connDatabricks",
			"description": "Lakehouse SQL warehouse. Read only: source_db queries, batch and streamed; writes are refused by name",
			"fields":      []string{"host", "port", "schema", "password", "extra"},
			"hints":       map[string]string{"host": "workspace.cloud.databricks.com (hostname only)", "password": "Personal access token (dapi...)", "schema": "Warehouse HTTP path: /sql/1.0/warehouses/<id>"}},
		{"type": "oracle", "label": "Oracle", "category": "database", "icon": "connOracle",
			"description": "Enterprise relational database for mission-critical workloads. Reads, and writes in every mode: append, overwrite, upsert",
			"fields":      []string{"host", "port", "schema", "login", "password", "extra"},
			"hints":       map[string]string{"port": "1521", "schema": "service name", "extra": `{"ssl": true, "ssl verify": true}`}},
		{"type": "mssql", "label": "SQL Server", "category": "database", "icon": "connMssql",
			"description": "Microsoft's enterprise relational database with authenticated read and write support",
			"fields":      []string{"host", "port", "schema", "login", "password"}},
		{"type": "sqlite", "label": "SQLite", "category": "database", "icon": "connSqlite",
			"description": "Zero-configuration embedded database in a single file",
			"fields":      []string{"host"}},
		{"type": "flightsql", "label": "Flight SQL", "category": "database", "icon": "connGeneric",
			"description": "Apache Arrow Flight SQL endpoint. Sources execute through the isolated native worker",
			"fields":      []string{"host", "port", "login", "password"}},
		// Cloud Storage
		{"type": "s3", "label": "Amazon S3", "category": "storage", "icon": "connS3",
			"description": "AWS object storage — buckets of files at any scale",
			"fields":      []string{"extra"},
			"hints":       map[string]string{"extra": `{"bucket": "my-bucket", "region": "us-east-1", "access_key": "...", "secret_key": "..."}`}},
		{"type": "gcs", "label": "Google Cloud Storage", "category": "storage", "icon": "connGcs",
			"description": "Google Cloud object storage — file nodes read and write objects in a bucket",
			"fields":      []string{"extra"},
			"hints":       map[string]string{"extra": `{"bucket": "my-bucket", "credentials": "<service-account JSON key>"} — or "auth_method": "oidc" with "provider" (and optional "service_account") instead of a key; with neither, the worker's own identity where allowed`}},
		{"type": "azure_blob", "label": "Azure Blob Storage", "category": "storage", "icon": "connAzureBlob",
			"description": "Object storage on Microsoft Azure — file nodes read and write blobs in a container",
			"fields":      []string{"extra"},
			"hints":       map[string]string{"extra": `{"container": "my-container", "account": "storageaccount", "key": "..."} — or "sas_token" instead of "key"; optional "endpoint" for a sovereign cloud, private endpoint or Azurite`}},
		// APIs & Other
		{"type": "http", "label": "HTTP / REST API", "category": "api", "icon": "connHttp",
			"description": "Any HTTP endpoint — REST APIs, webhooks, exports",
			"fields":      []string{"host", "port", "login", "password", "extra"}},
		{"type": "sftp", "label": "SFTP / SSH", "category": "api", "icon": "connSftp",
			"description": "File delivery and pickup over SSH: source_file and sink_file read and write through it",
			"fields":      []string{"host", "port", "schema", "host_key", "login", "password", "extra"},
			"hints": map[string]string{
				"host_key": "SHA256:...",
				"schema":   "/upload (empty: the login directory)",
				// #nosec G101 -- a placeholder shown in the form, not a key
				"extra": `{"private_key": "-----BEGIN OPENSSH PRIVATE KEY-----...", "passphrase": "..."}`,
			}},
		{"type": "generic", "label": "Generic", "category": "other", "icon": "connGeneric",
			"description": "Any other system — bring your own settings",
			"fields":      []string{"host", "port", "login", "password", "extra"}},
	}
	writeJSON(w, http.StatusOK, types)
}
