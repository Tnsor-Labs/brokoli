package engine

import (
	"context"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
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
	ws, ok := r.store.(nodeWatermarkStore)
	if !ok || r.run == nil {
		return nil, fmt.Errorf("migrate: CDC needs a run with a watermark store to keep its log position")
	}
	pipelineID := r.run.PipelineID
	sourceTable := getStr(node.Config, "source_table")
	if sourceTable == "" {
		return nil, fmt.Errorf("migrate: CDC needs source_table to know what to capture")
	}
	destDialect := getStr(node.Config, "dialect")
	if destDialect == "" {
		destDialect = dialectForURI(destURI)
	}

	slot := cdcSlotName(pipelineID, node.ID)
	pub := cdcPublicationName(pipelineID, node.ID)
	source := NewPostgresCDCSource(sourceURI, slot, pub)

	last, has, err := ws.GetNodeWatermark(pipelineID, node.ID)
	if err != nil {
		return nil, fmt.Errorf("migrate: read CDC position: %w", err)
	}

	// First run: set up capture, take the start position BEFORE the snapshot so
	// no change during the snapshot is missed, snapshot the table in full, then
	// record the position. Draining from it next run replays the snapshot's
	// window too, which the idempotent upsert absorbs.
	if !has {
		startPos, created, err := source.EnsureSetup(ctx, []string{sourceTable})
		if err != nil {
			return nil, humanizeOr(err, dbErrorHints{Role: "source", Table: sourceTable},
				"migrate: set up change capture (needs wal_level=logical and a role with REPLICATION)")
		}
		if !created || startPos == "" {
			if startPos, err = source.CurrentPosition(ctx); err != nil {
				return nil, fmt.Errorf("migrate: read current log position: %w", err)
			}
		}
		r.log(node.ID, models.LogLevelInfo, "cdc: first run, taking a full snapshot and starting capture at %s", startPos)

		res, err := r.runMigrateSingle(ctx, cdcSnapshotNode(node), attempt)
		if err != nil {
			return nil, err
		}
		if serr := ws.SetNodeWatermark(pipelineID, node.ID, startPos); serr != nil {
			return nil, fmt.Errorf("migrate: record CDC start position: %w", serr)
		}
		return res, nil
	}

	// Steady state: drain changes since the stored position and apply them.
	events, newPos, err := source.Drain(ctx, last, cdcMaxBatch(node))
	if err != nil {
		return nil, humanizeOr(err, dbErrorHints{Role: "source", Table: sourceTable}, "migrate: read the change log")
	}
	up, del, err := applyChangeEvents(ctx, destURI, destDialect, destTable, keyColumns, events, softDelete)
	if err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if newPos != last {
		if serr := ws.SetNodeWatermark(pipelineID, node.ID, newPos); serr != nil {
			return nil, fmt.Errorf("migrate: advance CDC position: %w", serr)
		}
	}
	if len(events) > 0 {
		r.log(node.ID, models.LogLevelInfo, "cdc: applied %d change(s) to %s (%d upsert(s), %d delete(s)); position %s", len(events), destTable, up, del, newPos)
	} else {
		r.log(node.ID, models.LogLevelInfo, "cdc: no new changes; position %s", newPos)
	}
	return migrateSummary(len(events), destTable, 1), nil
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

// cdcMaxBatch caps how many changes one run applies, so a long-idle capture
// catches up over several runs instead of one unbounded apply. Configurable;
// default 10000.
func cdcMaxBatch(node models.Node) int {
	if v, ok := node.Config["cdc_max_batch"].(float64); ok && v > 0 {
		return int(v)
	}
	return 10000
}

// DropCDCSlotPostgres drops the replication slot and publication a CDC node owns.
// It is called when a capture is retired (a sync deleted), so an abandoned slot
// cannot pin WAL and fill the source's disk. Best-effort and idempotent.
func DropCDCSlotPostgres(ctx context.Context, sourceURI, pipelineID, nodeID string) error {
	if dialectForURI(sourceURI) != "postgres" {
		return nil
	}
	src := NewPostgresCDCSource(sourceURI, cdcSlotName(pipelineID, nodeID), cdcPublicationName(pipelineID, nodeID))
	return src.DropSlot(ctx)
}
