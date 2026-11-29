package engine

import (
	"errors"
	"strings"
)

// Redshift takes the Postgres write path (it is Postgres-wire compatible and
// pkg/dbdialect rewrites redshift:// to postgres://), but that path cannot
// actually write to Redshift: it bulk-loads with COPY ... FROM STDIN and
// upserts with INSERT ... ON CONFLICT, and Redshift supports neither -- its
// COPY loads from S3 and similar sources, not STDIN, and it has no ON CONFLICT.
// So every write to Redshift is refused by name, the same as Snowflake, Oracle
// and Databricks, until an S3-staged COPY path exists (#1031).
var errRedshiftWrite = errors.New(
	"Redshift connections are read-only in this build: source_db can read from Redshift, " +
		"but sink_db and migrate cannot write to it yet. The shared Postgres write path uses " +
		"COPY FROM STDIN for bulk loads and INSERT ... ON CONFLICT for upserts, and Redshift " +
		"supports neither (its COPY loads from S3, not STDIN, and it has no ON CONFLICT); " +
		"an S3-staged COPY path is needed first")

// refuseRedshiftWrite refuses a write whose target is a Redshift connection,
// identified by the redshift:// scheme the resolved URI still carries at this
// point (the rewrite to postgres:// happens later, when the driver opens it).
func refuseRedshiftWrite(uri string) error {
	if strings.HasPrefix(uri, "redshift://") {
		return errRedshiftWrite
	}
	return nil
}
