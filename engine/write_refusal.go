package engine

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// WriteRefusal is the error for a write core refuses because of the database
// it targets. Database is the backend's name as its URI scheme spells it, so a
// caller can tell refusals apart without reading the message.
type WriteRefusal struct {
	Database string
	Reason   error
}

func (r *WriteRefusal) Error() string { return r.Reason.Error() }

func (r *WriteRefusal) Unwrap() error { return r.Reason }

var errOracleWrite = errors.New("Oracle connections are read-only in this build: " +
	"source_db and migrate sources can read from Oracle, but sink_db and migrate cannot write to it yet")

var errBigQueryUpsert = errors.New("BigQuery does not support upsert in this build: a merge bills a scan of the whole " +
	"table on every write. Append or overwrite instead")

var errClickHouseUpsert = errors.New(
	"ClickHouse has no upsert: there is no synchronous merge to map mode: upsert onto -- " +
		"ReplacingMergeTree deduplicates eventually, at merge time, which is a different promise. " +
		"Append instead, into a ReplacingMergeTree table you create, if eventual dedup is what you want")

// RefuseUnearnedWrite refuses a write shape its backend has not earned
// (ADR-027, ADR-024's rule that a capability is claimed only with proof
// behind it).
//
// ClickHouse earned append in phase 2 -- the native-batch writer with the
// equivalence corpus behind it. Overwrite waits for phase 3, where its
// weaker semantics (TRUNCATE with no transaction to roll back into) are
// documented and observed by tests rather than discovered. Upsert is
// refused for good: ClickHouse has no synchronous merge, and mapping
// mode: upsert onto ReplacingMergeTree would deduplicate eventually --
// readers seeing duplicates until an unscheduled merge -- which is not
// what upsert means on the other backends, so the equivalence test such a
// claim would need can never pass. ReplacingMergeTree remains available to
// users who want eventual dedup and know it, by creating the table
// themselves and appending.
//
// Snowflake has earned no write at all yet, and every mode is refused by
// name (errSnowflakeWrite says why).
//
// Oracle has earned reads only, so every write to it is refused by name,
// whatever the mode. The shared statement writer would produce SQL Oracle
// rejects or misreads: multi-row VALUES (only 23ai accepts it), TEXT and
// BOOLEAN columns (only 23ai has BOOLEAN), and unquoted-versus-quoted case
// folding that sends a quoted lowercase name to a different table than the
// one an Oracle user sees. Overwrite would be worse than refused: TRUNCATE
// commits in Oracle, so a failed load would leave the table emptied.
//
// BigQuery loads replace or append. Upsert would be a MERGE, which bills a
// scan of the whole target table on every write (ADR-042).
//
// This is the only statement of the rule. The run calls it before writing,
// ValidatePipeline surfaces its refusals early (earlyWriteRefusal), and it is
// exported so an SDK that mirrors the rule can check its copy against this one.
// A refusal is a *WriteRefusal. A ClickHouse or BigQuery mode that does not
// exist is an ordinary error: the mode is wrong, not the database.
func RefuseUnearnedWrite(uri, mode string) error {
	if err := refuseDatabricksWrite(uri); err != nil {
		return &WriteRefusal{Database: "databricks", Reason: err}
	}
	if err := refuseRedshiftWrite(uri); err != nil {
		return &WriteRefusal{Database: "redshift", Reason: err}
	}
	if isBigQueryURI(uri) {
		return refuseMode("BigQuery", mode, &WriteRefusal{Database: "bigquery", Reason: errBigQueryUpsert})
	}
	switch dialectForURI(uri) {
	case "snowflake":
		return &WriteRefusal{Database: "snowflake", Reason: errSnowflakeWrite}
	case "oracle":
		return &WriteRefusal{Database: "oracle", Reason: errOracleWrite}
	case "clickhouse":
		return refuseMode("ClickHouse", mode, &WriteRefusal{Database: "clickhouse", Reason: errClickHouseUpsert})
	default:
		return nil
	}
}

// refuseMode is the rule of a database that can append and replace, and
// refuses upsert.
func refuseMode(database, mode string, upsert *WriteRefusal) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", ModeAppend, ModeOverwrite, "replace":
		return nil
	case ModeUpsert:
		return upsert
	default:
		return fmt.Errorf("%s write mode %q is not supported", database, mode)
	}
}

// earlyWriteRefusal is the part of RefuseUnearnedWrite that validation reports
// before a run (ADR-027 phase 3). Only a URI written in the node is checkable
// here; a conn_id resolves at run time, where the run applies the whole rule.
//
// A sink_db reports every refusal. A migrate reports only Snowflake and
// Redshift, and leaves the others to the run.
func earlyWriteRefusal(node models.Node) error {
	uriKey := "uri"
	if node.Type == models.NodeTypeMigrate {
		uriKey = "dest_uri"
	}
	var refusal *WriteRefusal
	if !errors.As(RefuseUnearnedWrite(getStr(node.Config, uriKey), getStr(node.Config, "mode")), &refusal) {
		return nil
	}
	if node.Type == models.NodeTypeMigrate && refusal.Database != "snowflake" && refusal.Database != "redshift" {
		return nil
	}
	return refusal
}

// errSnowflakeWrite refuses every sink_db and migrate write to Snowflake
// (RefuseUnearnedWrite). None has been run against a real Snowflake
// account: the generated statements quote identifiers, which Snowflake
// treats as case-sensitive, so a column "id" would not match the ID an
// unquoted CREATE TABLE made; overwrite's TRUNCATE commits on its own
// outside the write's transaction; and neither the type spellings nor the
// timestamp literals have been checked. Query only, until a live test
// proves each mode.
var errSnowflakeWrite = errors.New("Snowflake connections are query-only in this build: writes (append, overwrite, upsert, create_table) are not supported yet")

// refuseDatabricksWrite refuses every write to Databricks, by name (ADR-024:
// a capability is claimed only with proof behind it). The driver has no
// transactions -- BeginTx answers "not implemented" -- so the statement path
// every other backend's overwrite and create-then-insert rely on for "a failed
// write leaves nothing behind" does not exist, and no Databricks write
// vocabulary has an equivalence corpus behind it. Reads, batch and streamed,
// are supported.
func refuseDatabricksWrite(uri string) error {
	if dialectForURI(uri) != "databricks" {
		return nil
	}
	return errors.New("Databricks connections are read-only in this build: writes (append, overwrite, " +
		"upsert, create table, SQL statements) are not supported, because the Databricks SQL driver " +
		"has no transactions to make a failed write leave nothing behind. Read from Databricks with " +
		"source_db, and write elsewhere")
}
