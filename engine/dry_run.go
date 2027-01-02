package engine

import (
	"context"
	"errors"

	"github.com/Tnsor-Labs/brokoli/models"
)

// DryRun executes a pipeline with only the first N rows and returns node previews.
// Does not persist a real run — useful for editor preview.
func (e *Engine) DryRun(p *models.Pipeline, maxRows int) (map[string]*DryRunNodeResult, error) {
	// A preview (preview.go): it leaves no run behind and writes nothing
	// outside Brokoli. It used to execute the pipeline as a run, sinks
	// and hooks included, so previewing a pipeline overwrote its outputs
	// with the preview's rows.
	pv, err := e.PreviewPipeline(context.Background(), p, maxRows)
	if err != nil {
		return nil, err
	}
	results := make(map[string]*DryRunNodeResult, len(pv.Nodes))
	for _, n := range pv.Nodes {
		results[n.NodeID] = &DryRunNodeResult{NodeID: n.NodeID, Name: n.Name, Status: n.Status,
			Columns: n.Columns, Rows: n.Rows, Error: n.Error, Reason: n.Reason}
	}
	// Return partial previews alongside the execution error.
	if pv.Error != "" {
		return results, errors.New(pv.Error)
	}
	return results, nil
}

// DryRunNodeResult contains the preview data for one node.
type DryRunNodeResult struct {
	NodeID  string           `json:"node_id"`
	Name    string           `json:"name"`
	Status  string           `json:"status"`
	Columns []string         `json:"columns"`
	Rows    []map[string]any `json:"rows"`
	Error   string           `json:"error,omitempty"`
	// Reason says why the preview did not run the node (status "held" or
	// "not_run").
	Reason string `json:"reason,omitempty"`
}

// recordDryRun keeps a node's preview result.
func (r *Runner) recordDryRun(res *DryRunNodeResult) {
	r.dryRunMu.Lock()
	defer r.dryRunMu.Unlock()
	if r.dryRunResults == nil {
		r.dryRunResults = make(map[string]*DryRunNodeResult)
	}
	r.dryRunResults[res.NodeID] = res
}
