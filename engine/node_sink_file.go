package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// sinkFileFormat resolves a sink_file node's output format from its config
// or, failing that, its path extension. Shared with the streamed path so
// the two cannot disagree about what a ".csv" means.
func sinkFileFormat(node models.Node) string {
	if format, _ := node.Config["format"].(string); format != "" {
		return format
	}
	path := uncompressedPath(node)
	switch {
	case strings.HasSuffix(path, ".csv") || strings.HasSuffix(path, ".tsv"):
		return "csv"
	case strings.HasSuffix(path, ".sql"):
		return "sql"
	default:
		return "json"
	}
}

// sinkFileGzips reports whether a sink_file node compresses what it writes.
func sinkFileGzips(node models.Node) bool {
	return getStr(node.Config, "compress") == "gzip"
}

// uncompressedPath is the path of a sink_file node, without the ".gz" of a
// compressed one: what is left says what is inside.
func uncompressedPath(node models.Node) string {
	path := getStr(node.Config, "path")
	if sinkFileGzips(node) {
		path = strings.TrimSuffix(path, ".gz")
	}
	return path
}

// sinkFileErrors refuses a format, a compression or a size of the parts that
// sink_file does not have, which it would otherwise replace with another or
// ignore. A save checks what is already known (withoutReferences), a run the
// resolved values.
func sinkFileErrors(node models.Node) []string {
	var errs []string
	switch format := getStr(node.Config, "format"); format {
	case "", "csv", "json", "sql":
	default:
		errs = append(errs, fmt.Sprintf("Node %q: sink_file cannot write the format %q; use csv, json or sql", node.Name, format))
	}
	switch compress := node.Config["compress"]; compress {
	case nil, "", "gzip":
	default:
		errs = append(errs, fmt.Sprintf("Node %q: sink_file cannot compress with %v; use gzip, or leave compress out", node.Name, compress))
	}
	if _, err := uploadPartSize(node); err != nil {
		errs = append(errs, fmt.Sprintf("Node %q: sink_file: %v", node.Name, err))
	}
	return errs
}

// sinkFileSQLConfig reads the SQL options off a sink_file node.
//
// The keys are the ones sql_generate already uses -- table, dialect,
// create_table, batch_size -- rather than a second vocabulary for the
// same ideas. Both nodes render through GenerateSQL, so a pipeline
// author who has configured one already knows how to configure the
// other.
//
// An unset table falls back to the output file's stem, which is almost
// always what someone writing customers.sql meant. GenerateSQL's own
// default of "data" still applies when the stem is not a usable
// identifier, and runSinkFile logs whichever name was used so the
// choice is visible rather than guessed at.
func sinkFileSQLConfig(node models.Node) SQLGenConfig {
	cfg := SQLGenConfig{
		Dialect:     getStr(node.Config, "dialect"),
		Table:       getStr(node.Config, "table"),
		CreateTable: boolConfig(node.Config["create_table"]),
	}
	if bs, ok := node.Config["batch_size"].(float64); ok {
		cfg.BatchSize = int(bs)
	}
	if cfg.Table == "" {
		cfg.Table = tableNameFromPath(uncompressedPath(node))
	}
	return cfg
}

// tableNameFromPath turns an output path into a table name, or returns
// "" when it cannot produce a usable identifier and the generator's own
// default should stand.
//
// Deliberately conservative: letters, digits and underscores only, and
// never leading with a digit. Anything else would hand GenerateSQL a
// name its identifier validation rejects, turning a helpful default into
// a confusing failure.
func tableNameFromPath(path string) string {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if stem == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range stem {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		case r == '-' || r == ' ' || r == '.':
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" || (out[0] >= '0' && out[0] <= '9') {
		return ""
	}
	return out
}

func (r *Runner) runSinkFile(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("sink_file node requires input data")
	}

	path, _ := node.Config["path"].(string)
	if path == "" {
		return nil, fmt.Errorf("sink_file node requires 'path' config")
	}

	// A local path is refused before anything is encoded; a remote one is
	// a path on the server, which this machine's data directories do not
	// govern (ADR-040).
	if fileConnID(node) == "" {
		if err := validateFilePath(path); err != nil {
			return nil, fmt.Errorf("sink_file: %w", err)
		}
	}

	if errs := sinkFileErrors(node); len(errs) > 0 {
		return nil, errors.New(errs[0])
	}
	format := sinkFileFormat(node)

	var content []byte
	var err error

	switch format {
	case "csv":
		content = marshalCSV(input)
	case "sql":
		// A sql_generate node hands its rendered script down in a single
		// cell; write that through untouched.
		if len(input.Rows) > 0 {
			if sql, ok := input.Rows[0]["sql_output"].(string); ok {
				content = []byte(sql)
				break
			}
		}
		// Any other dataset is generated here. This used to fall through
		// to the JSON marshaller, so asking for SQL produced JSON in a
		// .sql file while the log below reported "sql" (#545).
		//
		// GenerateSQL is the same generator the sql_generate node uses,
		// on purpose. It resolves the dialect through pkg/dbdialect, so
		// quoting, boolean spelling, timestamp layout and the type map
		// come from the one table ADR-024 exists to keep singular. A
		// hand-rolled escaper here would be the third copy.
		var sqlText string
		sqlText, err = GenerateSQL(sinkFileSQLConfig(node), input)
		content = []byte(sqlText)
	default: // json
		rows := input.Rows
		if rows == nil {
			rows = []common.DataRow{} // a nil list is null in JSON
		}
		err = common.WriteJSON(rows, func(rows any) (err error) {
			content, err = json.MarshalIndent(rows, "", "  ")
			return err
		})
	}

	if err != nil {
		return nil, fmt.Errorf("marshal output as %s: %w", format, err)
	}

	out, err := r.writeFileOutput(ctx, node, path, func(w io.Writer) error {
		_, werr := w.Write(content)
		return werr
	})
	if err != nil {
		return nil, err
	}
	if out.skipped {
		return nil, nil
	}

	mb := float64(out.bytes) / 1024 / 1024
	if mb >= 1 {
		r.log(node.ID, models.LogLevelInfo, "Wrote %s to %s (%.1f MB, %d rows)", format, filepath.Base(path), mb, len(input.Rows))
	} else {
		r.log(node.ID, models.LogLevelInfo, "Wrote %s to %s (%.0f KB, %d rows)", format, filepath.Base(path), float64(out.bytes)/1024, len(input.Rows))
	}
	if format == "sql" {
		// Say which table and dialect the script was written for. Both
		// have defaults, and a default nobody can see is the thing that
		// turns "why does this not load" into an afternoon.
		cfg := sinkFileSQLConfig(node)
		table := cfg.Table
		if table == "" {
			table = "data" // GenerateSQL's own fallback
		}
		dialectName := cfg.Dialect
		if dialectName == "" {
			dialectName = "generic"
		}
		r.log(node.ID, models.LogLevelInfo, "  SQL for table %q, dialect %s, CREATE TABLE: %v",
			table, dialectName, cfg.CreateTable)
	}
	r.log(node.ID, models.LogLevelInfo, "  Full path: %s", out.where)
	if unsharedFileStorage() && !out.remote {
		host, _ := os.Hostname()
		r.log(node.ID, models.LogLevelWarning,
			"Written to this worker's own filesystem (%s); a later run on another worker will not see it. Set BROKOLI_DATA_DIRS_SHARED=1 once the data directories are on shared storage",
			host)
	}
	return nil, nil
}
