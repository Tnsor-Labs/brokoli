package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/fetchers"
)

// runSourceAPI fetches under ctx, the attempt's context, when the fetcher
// can be bounded by one: a timed-out or cancelled attempt abandons its
// request and fetches no further page. It used a background context.
func (r *Runner) runSourceAPI(ctx context.Context, node models.Node) (*common.DataSet, error) {
	// One item of a mapped node: its values are bound into a copy of the
	// config (map_api.go), and it never fetches through remote pagination
	// instances, whose keys belong to the whole node.
	item, mapped := mapItemFrom(ctx)
	if mapped {
		bound, err := bindAPIItem(node.Config, item)
		if err != nil {
			return nil, err
		}
		node.Config = bound
	} else if path := firstItemReferencePath(node.Config, ""); path != "" {
		return nil, fmt.Errorf("${item...} in '%s': item references are only available in a node with a 'map' block", path)
	}
	source, _ := node.Config["url"].(string)
	sourceType, _ := node.Config["source_type"].(string)
	if source == "" {
		return nil, fmt.Errorf("source_api node requires 'url' config")
	}
	if sourceType == "" {
		sourceType = "rest"
	}

	fetcher, err := fetchers.GetFetcher(sourceType)
	if err != nil {
		// Validation catches this up front; if a run still reaches here, name
		// the supported types rather than failing with a bare "unsupported".
		return nil, fmt.Errorf("source_api source_type %q is not supported; supported source types: %s",
			sourceType, strings.Join(fetchers.SupportedSourceTypes(), ", "))
	}
	r.attachArtifactSink(fetcher)

	paginationCfg, hasPagination := node.Config["pagination"].(map[string]any)
	execCfg, _ := node.Config["execution"].(map[string]any)

	// Say it rather than ignore a setting that has no effect.
	if idle := idleConcurrency(node.Config); idle != "" {
		if strictExecution(node.Config) {
			return nil, fmt.Errorf("strict execution profile sets %s", idle)
		}
		r.log(node.ID, models.LogLevelWarning, "source_api execution sets %s: ignoring it", idle)
	}

	// retry_scope="page" (the only value documented for pagination — RFC
	// §14.4) describes what fetchPaginated's page-level retry loop already
	// does by default, so it needs no behavior change here — just
	// acknowledgment rather than silent disregard. Anything else is
	// unrecognized for this node type; warn instead of pretending it did
	// something.
	if v, ok := execCfg["retry_scope"].(string); ok && v != "" && v != "page" {
		if strictExecution(node.Config) {
			return nil, fmt.Errorf("strict execution profile does not recognize source_api execution.retry_scope=%q", v)
		}
		r.log(node.ID, models.LogLevelWarning, "source_api execution.retry_scope=%q is not a recognized value for source_api pagination (only \"page\" applies here) — ignoring", v)
	}

	// Page jobs are found by node ID, which every item of a group shares, so
	// inside a group the pages are fetched here.
	if !mapped && itemScope(ctx) == "" {
		if ds, handled, remoteErr := r.runSourceAPIRemotePages(node, source, sourceType, paginationCfg, execCfg); handled {
			if remoteErr != nil {
				return nil, fmt.Errorf("fetch %s: %w", source, remoteErr)
			}
			r.log(node.ID, models.LogLevelInfo, "Fetched %d rows from %s through remote pagination instances", len(ds.Rows), source)
			return ds, nil
		}
	}

	ds, err := r.fetchSourceAPI(ctx, node, fetcher, source, hasPagination, execCfg)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", source, err)
	}
	r.log(node.ID, models.LogLevelInfo, "Fetched %d rows from %s", len(ds.Rows), source)
	return ds, nil
}

// fetchSourceAPI performs the actual fetch for a source_api node, adding
// mid-pagination checkpoint save/resume when the node sets
// execution().checkpoint_every and the fetcher implements
// fetchers.CheckpointingFetcher (issue #41 M2). Falls back to a plain
// fetcher.Fetch — identical to this codebase's behavior before M2 —
// whenever checkpointing isn't applicable: no checkpoint_every set, no
// pagination config, no checkpoint store configured, or a fetcher type that
// doesn't support it. That fallback keeps checkpointing strictly opt-in and
// zero-overhead for every pipeline that doesn't set checkpoint_every.
func (r *Runner) fetchSourceAPI(ctx context.Context, node models.Node, fetcher fetchers.Fetcher, source string, hasPagination bool, execCfg map[string]any) (*common.DataSet, error) {
	checkpointEvery, hasCheckpointEvery := execConfigInt(execCfg, "checkpoint_every")
	cf, supportsCheckpointing := fetcher.(fetchers.CheckpointingFetcher)

	if !hasCheckpointEvery || checkpointEvery <= 0 || !hasPagination || !supportsCheckpointing || r.checkpointStore == nil {
		if hasCheckpointEvery && checkpointEvery > 0 {
			if strictExecution(node.Config) {
				return nil, fmt.Errorf("strict execution profile cannot apply checkpoint_every=%v: pagination, checkpoint support, and a checkpoint store are all required", execCfg["checkpoint_every"])
			}
			switch {
			case !hasPagination:
				r.log(node.ID, models.LogLevelWarning, "source_api execution.checkpoint_every=%v has no effect without a pagination config — ignoring", execCfg["checkpoint_every"])
			case !supportsCheckpointing:
				r.log(node.ID, models.LogLevelWarning, "source_api execution.checkpoint_every=%v is not supported by source_type %q — ignoring", execCfg["checkpoint_every"], node.Config["source_type"])
			case r.checkpointStore == nil:
				r.log(node.ID, models.LogLevelWarning, "source_api execution.checkpoint_every=%v set but no checkpoint store is configured — ignoring", execCfg["checkpoint_every"])
			}
		}
		if bounded, ok := fetcher.(fetchers.ContextFetcher); ok {
			return bounded.FetchContext(ctx, source, node.Config)
		}
		return fetcher.Fetch(source, node.Config)
	}

	// Look for a checkpoint under this run first (a node-level retry within
	// the same run), falling back to the original run's checkpoint on a
	// resume — mirroring restoreSkippedNodeOutput's resumedFromRunID
	// lineage lookup for durable artifacts.
	var resume *fetchers.PaginationCheckpoint
	var resumeRecords []map[string]any
	sourceRunID := r.run.ID

	if cp, ds, loadErr := r.checkpointStore.LoadCheckpoint(r.run.ID, node.ID); loadErr == nil {
		resume, resumeRecords = cp, dataSetToRecords(ds)
	} else if !errors.Is(loadErr, ErrCheckpointNotFound) {
		r.log(node.ID, models.LogLevelWarning, "Failed to load pagination checkpoint for node %s (starting fresh): %v", node.Name, loadErr)
	}
	if resume == nil && r.resumedFromRunID != "" {
		if cp, ds, loadErr := r.checkpointStore.LoadCheckpoint(r.resumedFromRunID, node.ID); loadErr == nil {
			resume, resumeRecords = cp, dataSetToRecords(ds)
			sourceRunID = r.resumedFromRunID
		} else if !errors.Is(loadErr, ErrCheckpointNotFound) {
			r.log(node.ID, models.LogLevelWarning, "Failed to load pagination checkpoint for node %s from original run %s (starting fresh): %v", node.Name, r.resumedFromRunID, loadErr)
		}
	}
	if resume != nil {
		r.log(node.ID, models.LogLevelInfo, "Resuming pagination for node %s from checkpoint: %d pages already fetched (run %s)", node.Name, resume.PagesFetched, sourceRunID)
	}

	// Saves target sourceRunID, not always r.run.ID: for a same-run retry
	// that's identical (sourceRunID == r.run.ID), but for a cross-run
	// resume it means checkpoint saves keep appending to the *original*
	// run's existing records file instead of starting a fresh one under
	// the new run's key — no need to copy resumeRecords forward first
	// (issue #52).
	onCheckpoint := func(cp fetchers.PaginationCheckpoint, newRecords []map[string]any) error {
		if err := r.checkpointStore.SaveCheckpoint(sourceRunID, node.ID, cp, newRecords); err != nil {
			r.log(node.ID, models.LogLevelWarning, "Failed to persist pagination checkpoint for node %s (a retry will restart this fetch from the beginning instead of resuming): %v", node.Name, err)
			return err
		}
		return nil
	}

	var ds *common.DataSet
	var err error
	if bounded, ok := fetcher.(fetchers.CheckpointingContextFetcher); ok {
		ds, err = bounded.FetchPaginatedResumableContext(ctx, source, node.Config, resume, resumeRecords, onCheckpoint)
	} else {
		ds, err = cf.FetchPaginatedResumable(source, node.Config, resume, resumeRecords, onCheckpoint)
	}
	if err != nil {
		return nil, err
	}

	// The fetch succeeded — the checkpoint is now superseded by the node's
	// normal durable artifact (written by executeNode after this returns).
	// Clear it so a later run doesn't see stale interim state.
	if delErr := r.checkpointStore.DeleteCheckpoint(sourceRunID, node.ID); delErr != nil {
		r.log(node.ID, models.LogLevelWarning, "Failed to clear pagination checkpoint for node %s after successful fetch: %v", node.Name, delErr)
	}
	return ds, nil
}

// execConfigInt reads an integer-valued execution() policy field out of a
// node's execution config, which arrives from JSON as float64 (or
// json.Number, depending on decode path) rather than int.
func execConfigInt(execCfg map[string]any, key string) (int, bool) {
	switch v := execCfg[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return int(f), err == nil
	}
	return 0, false
}

// runArtifactSink stores bytes in one run's namespace, so a fetcher can hold
// a response by reference without being handed the whole store or the
// ability to reach another run's data.
type runArtifactSink struct {
	store artifact.Store
	runID string
}

func (s *runArtifactSink) PutArtifact(ctx context.Context, r io.Reader, mediaType string) (*artifact.ArtifactRef, error) {
	return s.store.Put(ctx, s.runID, r, artifact.PutOptions{MediaType: mediaType})
}

// attachArtifactSink gives a fetcher somewhere to store response="artifact"
// bodies, when this runner has both a blob store and a run to scope them to.
//
// Silent when either is missing: a dry run has no run ID, and an
// ArtifactStore that is not a BlobStoreProvider has nowhere to put bytes.
// The fetcher then keeps its previous behaviour of inlining the body, which
// is the correct result when there is nowhere to store it — see
// RESTFetcher.artifactResult.
func (r *Runner) attachArtifactSink(fetcher fetchers.Fetcher) {
	aware, ok := fetcher.(fetchers.ArtifactAwareFetcher)
	if !ok {
		return
	}
	provider, ok := r.artifactStore.(BlobStoreProvider)
	if !ok || r.run == nil || r.run.ID == "" {
		return
	}
	blobs := provider.Blobs()
	if blobs == nil {
		return
	}
	aware.SetArtifactSink(&runArtifactSink{store: blobs, runID: r.run.ID})
}

// dataSetToRecords converts a DataSet's rows back into the plain
// []map[string]any shape PaginationCheckpoint's accumulated
// records are carried as. nil-safe: a nil ds (no records checkpointed yet)
// yields a nil slice, not a panic.
func dataSetToRecords(ds *common.DataSet) []map[string]any {
	if ds == nil {
		return nil
	}
	records := make([]map[string]any, len(ds.Rows))
	for i, row := range ds.Rows {
		records[i] = map[string]any(row)
	}
	return records
}
