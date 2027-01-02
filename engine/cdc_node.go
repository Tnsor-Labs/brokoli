package engine

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
)

// runCDCMigrate runs a migrate node in log-based CDC mode: the near-real-time
// capture tier. The first run sets up the source's change log, takes a full
// snapshot, and records the log position the snapshot sits at; every later run
// drains the changes since that position and applies them, advancing the
// position only after a successful apply.
//
// It reuses the ordinary migrate path for the snapshot (a normal full load) and
// the node_watermarks store for the position (an LSN here instead of a column
// value), so CDC is a new source mode, not a parallel runtime.
func (r *Runner) runCDCMigrate(ctx context.Context, node models.Node, sourceURI, destURI, destTable string, keyColumns []string, softDelete bool, attempt int) (*common.DataSet, error) {
	if dialectForURI(sourceURI) != "postgres" {
		return nil, fmt.Errorf("migrate: log-based CDC currently supports a Postgres source only")
	}
	if len(keyColumns) == 0 {
		return nil, fmt.Errorf("migrate: CDC needs key_columns to apply changes by key")
	}
	destDialect := getStr(node.Config, "dialect")
	if destDialect == "" {
		destDialect = dialectForURI(destURI)
	}
	mark := r.copyMark(ctx, node, destURI, destDialect)
	if mark == nil {
		return nil, fmt.Errorf("migrate: CDC needs a run with a watermark store to keep its log position")
	}
	pipelineID := r.run.PipelineID
	sourceTable := getStr(node.Config, "source_table")
	if sourceTable == "" {
		return nil, fmt.Errorf("migrate: CDC needs source_table to know what to capture")
	}
	last, anew, err := mark.read()
	if err != nil {
		return nil, fmt.Errorf("migrate: read CDC position: %w", err)
	}
	source, err := captureSource(ctx, sourceURI, pipelineID, node.ID, sourceTable)
	if err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if anew == "" {
		// The stored position means nothing without the slot that kept the
		// log from it, so the table is copied again.
		kept, err := source.slotPosition(ctx)
		if err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
		if kept == "" {
			r.log(node.ID, models.LogLevelWarning, "cdc: the source no longer has replication slot %q, so the changes since the last run are lost; copying the table again. Rows deleted at the source since then stay in %s", source.slotName, destTable)
			anew = "the source no longer has its replication slot"
		}
	}

	// First run: set up capture, take the start position BEFORE the snapshot so
	// no change during the snapshot is missed, snapshot the table in full, then
	// record the position. Draining from it next run replays the snapshot's
	// window too, which the idempotent upsert absorbs.
	if anew != "" {
		startPos, err := source.EnsureSetup(ctx, []string{sourceTable})
		if err != nil {
			return nil, humanizeOr(err, dbErrorHints{Role: "source", Table: sourceTable},
				"migrate: set up change capture (needs wal_level=logical and a role with REPLICATION)")
		}
		r.log(node.ID, models.LogLevelInfo, "cdc: %s, so the table is copied in full and its changes are captured from %s", anew, startPos)

		res, err := r.runMigrateSingle(ctx, cdcSnapshotNode(node), attempt)
		if err != nil {
			return nil, err
		}
		if serr := mark.advance(startPos); serr != nil {
			return nil, fmt.Errorf("migrate: record CDC start position: %w", serr)
		}
		return res, nil
	}

	// Steady state: drain changes since the stored position and apply them.
	var (
		dest     *changeWriter // opened by the first change
		applyErr error
	)
	newPos, err := source.Drain(ctx, last, cdcMaxBatch(node), func(events []ChangeEvent) error {
		if dest == nil {
			a := changeApplier{uri: destURI, dialect: destDialect, table: destTable, keyColumns: keyColumns, softDelete: softDelete}
			if a.columns, applyErr = r.fitTableToChanges(ctx, node, sourceURI, a); applyErr != nil {
				return applyErr
			}
			if dest, applyErr = a.begin(ctx); applyErr != nil {
				return applyErr
			}
		}
		applyErr = dest.write(ctx, events)
		return applyErr
	})
	if dest != nil {
		defer dest.close()
	}
	if applyErr != nil {
		return nil, fmt.Errorf("migrate: %w", applyErr)
	}
	if err != nil {
		return nil, humanizeOr(err, dbErrorHints{Role: "source", Table: sourceTable}, "migrate: read the change log")
	}
	if dest != nil {
		if err := dest.commit(); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	if newPos != last {
		if serr := mark.advance(newPos); serr != nil {
			return nil, fmt.Errorf("migrate: advance CDC position: %w", serr)
		}
	}
	if dest == nil {
		r.log(node.ID, models.LogLevelInfo, "cdc: no new changes; position %s", newPos)
		return migrateSummary(0, destTable, 1), nil
	}
	if dest.truncates > 0 {
		r.log(node.ID, models.LogLevelWarning, "cdc: %s was truncated at the source, so the rows %s had were removed", sourceTable, destTable)
	}
	r.log(node.ID, models.LogLevelInfo, "cdc: applied %d change(s) to %s (%d row(s) written, %d removed); position %s", dest.changes, destTable, dest.upserts, dest.deletes, newPos)
	return migrateSummary(dest.changes, destTable, 1), nil
}

// fitTableToChanges gives the destination the columns that the source has
// gained, as the drift policy says, and returns what it has then. It runs
// before the first change is written, when the end of the drain is known. So a
// column in a change that is still not there is one the source has dropped, or
// one that the node does not copy.
//
// Nil means that the change is written as it is: the node does not manage its
// table, or one of the two cannot be read.
func (r *Runner) fitTableToChanges(ctx context.Context, node models.Node, sourceURI string, a changeApplier) (map[string]bool, error) {
	if !boolConfig(node.Config["create_table"]) {
		return nil, nil
	}
	types, columns, ok := sourceColumnTypes(ctx, sourceURI, getStr(node.Config, "source_query"))
	if !ok {
		return nil, nil
	}
	d := getDialect(a.dialect)
	if _, err := r.reconcileDestSchema(ctx, node, a.uri, d, a.table, columns, types, nil, ModeUpsert, a.keyColumns); err != nil {
		return nil, err
	}
	_, has, ok := destTableColumns(ctx, a.uri, d, a.table)
	if !ok {
		return nil, nil
	}
	return lowerColumnSet(has), nil
}

// cdcSnapshotNode is the node used for a CDC first-run snapshot: the same node
// with CDC turned off and a plain upsert load, so the initial copy goes through
// the ordinary migrate path (create table, typed DDL, bulk write).
func cdcSnapshotNode(node models.Node) models.Node {
	cfg := cloneConfig(node.Config)
	delete(cfg, "cdc")
	delete(cfg, "incremental")
	cfg["mode"] = string(ModeUpsert)
	snap := node
	snap.Config = cfg
	return snap
}

// cdcMaxBatch is how many changes one run applies before it stops at the end
// of a transaction, so a long-idle capture catches up over several runs.
// Configurable; default 10000.
func cdcMaxBatch(node models.Node) int {
	if v, ok := node.Config["cdc_max_batch"].(float64); ok && v > 0 {
		return int(v)
	}
	return 10000
}

// captureSource is the change log reader of one node. A capture made by
// v0.29.0 or earlier keeps its cut names while they are its own: the
// publication under them covers this node's table.
func captureSource(ctx context.Context, sourceURI, pipelineID, nodeID, sourceTable string) (*pgCDCSource, error) {
	names, cut := cdcNamesFor(pipelineID, nodeID), cutCDCNamesFor(pipelineID, nodeID)
	if cut != names {
		old := newPGCDCSource(sourceURI, cut)
		if own, err := old.publishes(ctx, sourceTable); err != nil || own {
			return old, err
		}
	}
	return newPGCDCSource(sourceURI, names), nil
}

// releaseTimeout bounds how long a change to a pipeline waits for its source
// databases.
const releaseTimeout = 15 * time.Second

// ReleaseCaptures drops what the CDC nodes of before keep on their source
// databases and after no longer uses: a node that is gone, no longer reads the
// change log, or reads another table or database. after is nil for a deleted
// pipeline. A replication slot nobody reads makes its database keep WAL until
// the disk is full.
//
// The pipeline has already been changed, so a source that cannot be reached is
// not an error of the change. It is logged with the statement to run by hand.
func (cr *ConnectionResolver) ReleaseCaptures(ctx context.Context, before, after *models.Pipeline) {
	if before == nil {
		return
	}
	// The change is stored, so a client that hangs up does not undo it.
	ctx = context.WithoutCancel(ctx)
	kept := map[string]string{}
	if after != nil {
		for _, n := range after.Nodes {
			if capturesChanges(n) {
				kept[n.ID] = captureTarget(n)
			}
		}
	}
	for _, n := range before.Nodes {
		if !capturesChanges(n) || kept[n.ID] == captureTarget(n) {
			continue
		}
		if err := cr.releaseCapture(ctx, before, n); err != nil {
			log.Printf("[cdc] pipeline %q node %q: its replication slot may still be on the source, keeping WAL there; drop it with SELECT pg_drop_replication_slot('%s'): %v",
				before.ID, n.ID, cdcNamesFor(before.ID, n.ID).slot, err)
		}
	}
}

func (cr *ConnectionResolver) releaseCapture(ctx context.Context, pipe *models.Pipeline, node models.Node) error {
	// First, so a capture started again under this node copies the table
	// instead of resuming at a position the new slot never had.
	if err := cr.store.DeleteNodeWatermark(pipe.ID, node.ID); err != nil {
		return fmt.Errorf("forget the position: %w", err)
	}
	uri := getStr(node.Config, "source_uri")
	if connID := getStr(node.Config, "source_conn_id"); connID != "" {
		resolved, err := cr.ResolveScoped(map[string]any{"conn_id": connID}, models.NodeTypeSourceDB,
			secrets.Scope{WorkspaceID: pipe.WorkspaceID, NodeID: node.ID})
		if err != nil {
			return fmt.Errorf("source: %w", err)
		}
		uri = getStr(resolved, "uri")
	}
	if dialectForURI(uri) != "postgres" {
		return nil // CDC reads Postgres only, so this node never captured
	}
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	source, err := captureSource(ctx, uri, pipe.ID, node.ID, getStr(node.Config, "source_table"))
	if err != nil {
		return err
	}
	return source.Drop(ctx)
}

func capturesChanges(n models.Node) bool {
	return n.Type == models.NodeTypeMigrate && boolConfig(n.Config["cdc"])
}

// captureTarget is what a CDC node reads.
func captureTarget(n models.Node) string {
	return strings.Join([]string{getStr(n.Config, "source_conn_id"), getStr(n.Config, "source_uri"), getStr(n.Config, "source_table")}, "\x00")
}
