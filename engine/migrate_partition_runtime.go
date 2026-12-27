package engine

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// runMigrate and the functions it calls read and write under ctx, the
// attempt's context, so a timed-out or cancelled attempt stops migrating.
// They used the run's context, which a timeout never reaches: a write
// blocked on a lock outlived its attempt and the retry migrated the rows
// again.
func (r *Runner) runMigrate(ctx context.Context, node models.Node, attempt int) (*common.DataSet, error) {
	raw, partitioned := node.Config["partition"]
	if !partitioned || raw == nil {
		return r.runMigrateSingle(ctx, node, attempt)
	}
	partition, ranges, err := parseMigratePartitionConfig(raw)
	if err != nil {
		return nil, err
	}
	if problems := migratePartitionErrors(node.Config); len(problems) > 0 {
		return nil, fmt.Errorf("partitioned migrate: %s", problems[0])
	}
	sourceURI, err := r.migrateURI(node, "source", models.NodeTypeSourceDB)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	sourceQuery := getStr(node.Config, "source_query")
	if sourceQuery == "" || sourceURI == "" {
		return nil, fmt.Errorf("partitioned migrate requires a source connection (source_conn_id or source_uri) and source_query")
	}
	if r.instanceJobQueue != nil {
		if _, ok := r.store.(store.ExecutionAttemptStore); !ok {
			return nil, fmt.Errorf("partitioned migrate remote dispatch requires execution-attempt storage")
		}
		if getStr(node.Config, "source_conn_id") == "" || getStr(node.Config, "dest_conn_id") == "" {
			return nil, fmt.Errorf("partitioned migrate remote dispatch requires source_conn_id and dest_conn_id; direct URIs are not sent to workers")
		}
	}

	results := make([]*common.DataSet, len(ranges))
	errs := make(chan error, len(ranges))
	sem := make(chan struct{}, partition.MaxParallel)
	var wg sync.WaitGroup
	for i := range ranges {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			}
			defer func() { <-sem }()
			result, err := r.runMigratePartition(ctx, node, attempt, partition, ranges[i], sourceURI, sourceQuery)
			if err != nil {
				errs <- fmt.Errorf("partition %d: %w", i, err)
				return
			}
			results[i] = result
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return nil, err
		}
	}

	total := 0
	for _, result := range results {
		total += migrateResultRows(result)
	}
	destTable, _ := node.Config["dest_table"].(string)
	r.log(node.ID, models.LogLevelInfo, "Partitioned migration complete: %d rows migrated to %s in %d partitions", total, destTable, len(ranges))
	return migrateSummary(total, destTable, len(ranges)), nil
}

func (r *Runner) runMigratePartition(ctx context.Context, node models.Node, attempt int, partition migratePartitionConfig, bounds migratePartitionRange, sourceURI, sourceQuery string) (*common.DataSet, error) {
	key := fmt.Sprintf("range:%d", bounds.Index)
	if result, ok := r.reusedExpansionInstance(node.ID, key); ok {
		return result, nil
	}
	// The values of the parameters, by reference, as a worker needs them.
	values := map[string]string{}
	bound, args, err := r.bindNodeSQLRecording(ctx, sourceURI, sourceQuery, values)
	if err != nil {
		return nil, fmt.Errorf("source query: %w", err)
	}
	partitionQuery, args, err := migratePartitionQuery(bound, args, sourceURI, partition, bounds)
	if err != nil {
		return nil, err
	}
	partitionNode := node
	partitionNode.Config = cloneConfig(node.Config)
	partitionNode.Config["source_query"] = partitionQuery
	partitionNode.Config["_partition_args"] = args
	partitionNode.Config["partition"] = nil
	partitionNode.Config["create_table"] = false
	partitionNode.Config["_partition_disjoint"] = true

	instStore, _ := r.store.(store.ExpansionInstanceStore)
	started := time.Now().UTC()
	instance := &models.ExpansionInstance{
		ID: common.NewID(), RunID: r.run.ID, NodeID: node.ID, NodeAttempt: attempt,
		InstanceIndex: bounds.Index, InstanceKey: key, Status: models.RunStatusRunning, StartedAt: &started,
	}
	if instStore != nil && !r.dryRun {
		if err := instStore.CreateExpansionInstance(instance); err != nil {
			return nil, fmt.Errorf("persist partition: %w", err)
		}
	}

	var attempts store.ExecutionAttemptStore
	var fencing int64
	if as, ok := r.store.(store.ExecutionAttemptStore); ok && !r.dryRun {
		attempts = as
		if err := r.store.WithTx(func(tx *sql.Tx) error {
			return attempts.CreateExecutionAttemptTx(tx, &models.ExecutionAttempt{
				RunID: r.run.ID, NodeID: node.ID, InstanceKey: key, Attempt: attempt,
				Status: models.AttemptStatusQueued, IdempotencyKey: fmt.Sprintf("%s:%s:%s:%d", r.run.ID, node.ID, key, attempt),
			})
		}); err != nil {
			return nil, fmt.Errorf("persist partition attempt: %w", err)
		}
		var claimed bool
		fencing, claimed, err = attempts.ClaimAttempt(r.run.ID, node.ID, key, attempt, r.instanceID, store.DefaultLeaseDuration)
		if err != nil || !claimed {
			if err == nil {
				err = fmt.Errorf("partition attempt already claimed or terminal")
			}
			return nil, err
		}
		if err := attempts.AckAttempt(r.run.ID, node.ID, key, attempt, r.instanceID, fencing); err != nil {
			return nil, err
		}
	}

	var result *common.DataSet
	if attempts != nil && r.instanceJobQueue != nil {
		work := &extensions.InstanceWorkOrder{
			NodeType: string(models.NodeTypeMigrate), RunID: r.run.ID, WorkspaceID: r.workspaceID(),
			Migrate: &extensions.MigrateWorkOrder{
				SourceConnID: getStr(node.Config, "source_conn_id"), DestConnID: getStr(node.Config, "dest_conn_id"),
				Query: sourceQuery, QueryValues: values, DestTable: getStr(node.Config, "dest_table"),
				Dialect: getStr(node.Config, "dialect"), Mode: getStr(node.Config, "mode"), KeyColumns: configStringSlice(node.Config["key_columns"]),
				DedupPolicy: getStr(node.Config, "dedup_policy"), RouteRejects: rejectRoutingEnabled(node),
				ChunkSize: intConfig(node.Config["chunk_size"]), Partition: node.Config["partition"].(map[string]any), PartitionIndex: bounds.Index,
			}, TimeoutSeconds: migrateTimeout(node),
		}
		result, err = r.dispatchInstanceWorkOrderRemotely(node.ID, attempt, key, fencing, work, migrateTimeout(node), nil)
	} else {
		result, err = r.runMigrateSingle(ctx, partitionNode, attempt)
	}
	if err != nil {
		masked := r.redact(err.Error())
		if instStore != nil && !r.dryRun {
			instance.Status = models.RunStatusFailed
			instance.DurationMs = time.Since(started).Milliseconds()
			instance.Error = masked
			_ = instStore.UpdateExpansionInstance(instance)
		}
		if attempts != nil {
			_ = attempts.FailAttempt(r.run.ID, node.ID, key, attempt, fencing, masked)
		}
		return nil, err
	}
	rowCount := migrateResultRows(result)
	if instStore != nil && !r.dryRun {
		instance.Status = models.RunStatusSuccess
		instance.DurationMs = time.Since(started).Milliseconds()
		instance.RowCount = rowCount
		_ = instStore.UpdateExpansionInstance(instance)
	}
	if attempts != nil {
		_ = attempts.CompleteAttempt(r.run.ID, node.ID, key, attempt, fencing)
	}
	r.rememberExpansionInstance(node.ID, key, result)
	return result, nil
}

func migrateResultRows(result *common.DataSet) int {
	if result == nil || len(result.Rows) == 0 {
		return 0
	}
	switch value := result.Rows[0]["migrated_rows"].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

func migrateTimeout(node models.Node) int {
	if value := intConfig(node.Config["timeout"]); value > 0 {
		return value
	}
	return 30 * 60
}

func intConfig(raw any) int {
	value, ok := migratePartitionInt(raw)
	if !ok {
		return 0
	}
	return value
}

func boolConfig(raw any) bool {
	value, _ := raw.(bool)
	return value
}

func containsStringFold(values []string, wanted string) bool {
	for _, value := range values {
		if strings.EqualFold(value, wanted) {
			return true
		}
	}
	return false
}

func cloneConfig(input map[string]any) map[string]any {
	output := make(map[string]any, len(input)+1)
	maps.Copy(output, input)
	return output
}
