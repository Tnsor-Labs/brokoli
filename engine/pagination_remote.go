package engine

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/fetchers"
	"github.com/Tnsor-Labs/brokoli/store"
)

const (
	remotePaginationDefaultRetries = 2
	remotePaginationMaxPages       = 100000
)

// runSourceAPIRemotePages reads a source with offset or numbered pages through
// the workers. It reports false when the pages are to be read here instead: the
// request for a page then depends on the one before, or the source is
// configured to keep track of its pages (a checkpoint, a request rate).
func (r *Runner) runSourceAPIRemotePages(node models.Node, source, sourceType string, paginationCfg, execCfg map[string]any) (*common.DataSet, bool, error) {
	if r.instanceJobQueue == nil || r.dryRun || sourceType != "rest" {
		return nil, false, nil
	}
	if checkpointEvery, ok := execConfigInt(execCfg, "checkpoint_every"); ok && checkpointEvery > 0 {
		return nil, false, nil
	}
	if response, _ := node.Config["response"].(string); response == "artifact" {
		return nil, false, nil
	}
	if _, ok := execCfg["requests_per_second"]; ok {
		return nil, false, nil
	}

	strategy, _ := paginationCfg["strategy"].(string)
	if strategy != "offset" && strategy != "numbered" {
		return nil, false, nil
	}
	if strategy == "offset" && intOptRemote(paginationCfg, "page_size", 0) <= 0 {
		return nil, false, nil
	}
	tellsCount := fetchers.TellsPageCount(paginationCfg)

	maxConcurrency := max(intOptRemote(execCfg, "max_concurrency", 1), 1)
	maxRecords := intOptRemote(paginationCfg, "max_records", 0)
	pageRetries := intOptRemote(execCfg, "page_max_retries", -1)
	if pageRetries < 0 {
		pageRetries = intOptRemote(node.Config, "max_retries", remotePaginationDefaultRetries)
	}
	if pageRetries < 0 {
		pageRetries = 0
	}
	backoff := stringOptRemote(execCfg, "page_retry_backoff", stringOptRemote(node.Config, "retry_backoff", "exponential"))
	timeoutSec := intOptRemote(node.Config, "timeout", 30)
	if timeoutSec <= 0 {
		timeoutSec = 30
	}

	// A page sent to another machine carries the connection by reference
	// (#753). node.Config here is the resolved one, with the password and
	// auth headers written in; the page gets the config from before that,
	// and no URL, since the URL comes from the connection too. The worker
	// resolves the connection itself.
	workConfig, workSource := node.Config, source
	if unresolved, ok := r.referenceConfigs.Load(node.ID); ok {
		if cfg, _ := unresolved.(map[string]any); cfg != nil {
			if connID, _ := cfg["conn_id"].(string); connID != "" {
				workConfig, workSource = cfg, ""
			}
		}
	}

	allRows := make([]common.DataRow, 0)
	var columns []string
	pagesFetched := 0
	count := fetchers.UnknownPageCount
	for pagesFetched < remotePaginationMaxPages {
		batch := min(count.Batch(maxConcurrency, pagesFetched), remotePaginationMaxPages-pagesFetched)
		specs := make([]remotePageSpec, batch)
		for i := range specs {
			pageNumber := pagesFetched + i
			specs[i] = buildRemotePageSpec(strategy, paginationCfg, pageNumber)
		}

		results := make([]remotePageResult, batch)
		var wg sync.WaitGroup
		for i := range specs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i] = r.dispatchSourceAPIPage(node, workSource, sourceType, specs[i], workConfig, timeoutSec, pageRetries, backoff)
			}(i)
		}
		wg.Wait()

		for i, result := range results {
			if result.err != nil {
				return nil, true, fmt.Errorf("pagination page %s: %w", specs[i].instanceKey, result.err)
			}
			if result.data == nil {
				return nil, true, fmt.Errorf("pagination page %s returned no dataset", specs[i].instanceKey)
			}
			var told bool
			if count, told = takePageCount(result.data); tellsCount && !told {
				r.log(node.ID, models.LogLevelWarning, "A worker of an older version cannot tell how many pages there are: reading them here")
				return nil, false, nil
			}
			columns = mergeColumns(columns, result.data.Columns)
			allRows = append(allRows, result.data.Rows...)
			pagesFetched++
			if maxRecords > 0 && len(allRows) >= maxRecords {
				allRows = allRows[:maxRecords]
				return &common.DataSet{Columns: columns, Rows: allRows}, true, nil
			}
			if len(result.data.Rows) == 0 || count.Reached(pagesFetched) {
				return &common.DataSet{Columns: columns, Rows: allRows}, true, nil
			}
		}
	}
	return nil, true, fmt.Errorf("pagination exceeded maximum of %d pages", remotePaginationMaxPages)
}

type remotePageSpec struct {
	instanceKey string
	params      map[string]string
	number      int // see InstanceWorkOrder.PageNumber
}

type remotePageResult struct {
	data *common.DataSet
	err  error
}

func buildRemotePageSpec(strategy string, cfg map[string]any, index int) remotePageSpec {
	if strategy == "offset" {
		pageSize := intOptRemote(cfg, "page_size", 1)
		offset := index * pageSize
		return remotePageSpec{
			instanceKey: fmt.Sprintf("page-%d", index),
			number:      index + 1,
			params: map[string]string{
				stringOptRemote(cfg, "offset_param", "offset"): strconv.Itoa(offset),
				stringOptRemote(cfg, "limit_param", "limit"):   strconv.Itoa(pageSize),
			},
		}
	}
	page := intOptRemote(cfg, "start", 1) + index
	return remotePageSpec{
		instanceKey: fmt.Sprintf("page-%d", page),
		number:      index + 1,
		params: map[string]string{
			stringOptRemote(cfg, "page_param", "page"): strconv.Itoa(page),
		},
	}
}

func (r *Runner) dispatchSourceAPIPage(node models.Node, source, sourceType string, spec remotePageSpec, config map[string]any, timeoutSec, maxRetries int, backoff string) remotePageResult {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		attemptStore, fencingGeneration, err := r.claimRemoteInstanceAttempt(node.ID, spec.instanceKey, attempt)
		if err != nil {
			return remotePageResult{err: err}
		}
		workOrder := &extensions.InstanceWorkOrder{
			NodeType:       string(models.NodeTypeSourceAPI),
			Config:         config,
			SourceURL:      source,
			SourceType:     sourceType,
			PageParams:     spec.params,
			PageNumber:     spec.number,
			TimeoutSeconds: timeoutSec,
			WorkspaceID:    r.workspaceID(),
		}
		data, dispatchErr := r.dispatchInstanceWorkOrderRemotely(node.ID, attempt, spec.instanceKey, fencingGeneration, workOrder, timeoutSec, nil)
		if dispatchErr == nil {
			return remotePageResult{data: data}
		}
		lastErr = dispatchErr
		if failErr := attemptStore.FailAttempt(r.run.ID, node.ID, spec.instanceKey, attempt, fencingGeneration, r.redact(dispatchErr.Error())); failErr != nil {
			lastErr = fmt.Errorf("%v; settle failed: %w", dispatchErr, failErr)
		}
		if attempt < maxRetries {
			// A cancel ends the retries. The run is reported cancelled
			// without waiting for this goroutine, and with time.Sleep it
			// went on claiming, dispatching and failing attempts against
			// the cancelled run until the schedule ran out.
			wait := time.NewTimer(jitterRemotePageRetry(remotePageRetryDelay(backoff, attempt)))
			select {
			case <-wait.C:
			case <-r.ctx.Done():
				wait.Stop()
				return remotePageResult{err: fmt.Errorf("page retry stopped: %w (last error: %v)", r.ctx.Err(), lastErr)}
			}
		}
	}
	return remotePageResult{err: lastErr}
}

func (r *Runner) claimRemoteInstanceAttempt(nodeID, instanceKey string, attempt int) (store.ExecutionAttemptStore, int64, error) {
	attemptStore, ok := r.store.(store.ExecutionAttemptStore)
	if !ok {
		return nil, 0, fmt.Errorf("pagination instance dispatch: store does not support execution attempts")
	}
	idempotencyKey := fmt.Sprintf("%s:%s:%s:%d", r.run.ID, nodeID, instanceKey, attempt)
	if err := r.store.WithTx(func(tx *sql.Tx) error {
		return attemptStore.CreateExecutionAttemptTx(tx, &models.ExecutionAttempt{
			RunID: r.run.ID, NodeID: nodeID, InstanceKey: instanceKey, Attempt: attempt,
			Status: models.AttemptStatusQueued, IdempotencyKey: idempotencyKey,
		})
	}); err != nil {
		return nil, 0, fmt.Errorf("persist pagination instance %s attempt %d: %w", instanceKey, attempt, err)
	}
	gen, claimed, err := attemptStore.ClaimAttempt(r.run.ID, nodeID, instanceKey, attempt, r.instanceID, store.DefaultLeaseDuration)
	if err != nil {
		return nil, 0, fmt.Errorf("claim pagination instance %s attempt %d: %w", instanceKey, attempt, err)
	}
	if !claimed {
		return nil, 0, fmt.Errorf("pagination instance %s attempt %d was already claimed", instanceKey, attempt)
	}
	if err := attemptStore.AckAttempt(r.run.ID, nodeID, instanceKey, attempt, r.instanceID, gen); err != nil {
		return nil, 0, fmt.Errorf("ack pagination instance %s attempt %d: %w", instanceKey, attempt, err)
	}
	return attemptStore, gen, nil
}

// remotePageRetryDelay is the backoff before retry attempt (0-indexed) of
// a page dispatched to a worker: "fixed", "linear", "none" or, by default,
// "exponential" (capped at 32s).
func remotePageRetryDelay(backoff string, attempt int) time.Duration {
	if strings.EqualFold(backoff, "linear") {
		return time.Duration(attempt+1) * time.Second
	}
	if strings.EqualFold(backoff, "none") {
		return 0
	}
	if strings.EqualFold(backoff, "fixed") {
		return time.Second
	}
	seconds := 1 << min(attempt, 5)
	return time.Duration(seconds) * time.Second
}

// jitterRemotePageRetry puts the pause at a random point in the upper half
// of the backoff, as the in-process page retry does: pages dispatched
// together tend to fail together, and an identical pause sent them back
// to the server at the same instant.
func jitterRemotePageRetry(d time.Duration) time.Duration {
	return d/2 + rand.N(d/2+1) // #nosec G404 -- jitter spreads retries; nothing depends on it being unpredictable.
}

func intOptRemote(cfg map[string]any, key string, fallback int) int {
	switch value := cfg[key].(type) {
	case int:
		return value
	case float64:
		return int(value)
	}
	return fallback
}

func stringOptRemote(cfg map[string]any, key, fallback string) string {
	if value, ok := cfg[key].(string); ok && value != "" {
		return value
	}
	return fallback
}
