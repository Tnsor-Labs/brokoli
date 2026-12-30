package engine

import (
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// keepOutput hands a node's output to the nodes after it, and stores the
// preview the run page shows and the artifact a resume reads.
func (a *nodeAttempt) keepOutput(result nodeExecutionResult, in *nodeInputs, outputs *nodeOutputs) error {
	if result.ports == nil {
		shown, err := a.keepPort(defaultOutputPort, result, in, outputs)
		if err != nil || shown == nil {
			return err
		}
		return a.show(*shown)
	}
	var all []store.NodePreview
	for _, port := range outputPortsOf(a.node.Node) {
		shown, err := a.keepPort(port, result.ports[port], in, outputs)
		if err != nil {
			return err
		}
		if shown != nil {
			shown.Output = port
			all = append(all, *shown)
		}
	}
	if len(all) == 0 {
		return nil
	}
	first := all[0]
	first.More = all[1:]
	return a.show(first)
}

// keepPort keeps one output of a node, and returns what to show of it, which
// is nil when the engine never held its rows.
func (a *nodeAttempt) keepPort(port string, result nodeExecutionResult, in *nodeInputs, outputs *nodeOutputs) (*store.NodePreview, error) {
	r, id := a.r, outputKey(a.node.ID, port)
	var shown *store.NodePreview
	if !r.dryRun {
		// Rows that stayed in their database have no preview and no
		// artifact: the engine never held them (ADR-023).
		if result.outputTable != nil {
			outputs.PutTable(id, result.outputTable)
		}
		if result.outputSchema != nil {
			outputs.PutSchema(id, result.outputSchema)
		}
		if result.outputRef != nil {
			outputs.PutRef(id, result.outputRef)
			first, err := previewFromRef(outputs, result.outputRef, store.NodePreviewRowLimit)
			if err != nil {
				return nil, a.previewError(err)
			}
			shown = previewOf(first, result.outputRef.RowCount)
			r.saveOutputArtifact(a.node.Node, port, nil, outputs)
		}
	}

	output := result.output
	if output == nil {
		return shown, nil
	}
	if r.dryRun && r.dryRunMaxRows > 0 && len(output.Rows) > r.dryRunMaxRows {
		output.Rows = output.Rows[:r.dryRunMaxRows]
	}
	if err := outputs.PutPreferring(id, output, r.singleStoredInputFormat(a.node.Node, outputs, in.edges)); err != nil {
		r.log(a.node.ID, models.LogLevelWarning, "Could not spill output, keeping it in memory: %v", err)
	}
	if !r.dryRun {
		r.saveOutputArtifact(a.node.Node, port, output, outputs)
	}
	return previewOf(output, int64(len(output.Rows))), nil
}

// previewOf is the preview of an output that has total rows, of which first
// holds at least those that a preview keeps.
func previewOf(first *common.DataSet, total int64) *store.NodePreview {
	return &store.NodePreview{
		Columns: first.Columns, Rows: first.Rows,
		Truncated: total > int64(store.NodePreviewRowLimit), TotalRows: &total,
	}
}

// show stores the first rows of a node's outputs for the run page, or hands
// them to the preview that asked for this run.
func (a *nodeAttempt) show(p store.NodePreview) error {
	if !a.r.dryRun {
		if err := a.r.store.SaveNodePreview(a.r.run.ID, a.node.ID, p); err != nil {
			return a.previewError(err)
		}
		return nil
	}
	rows := make([]map[string]any, len(p.Rows)) // of a node with one output: no task runs here
	for i, row := range p.Rows {
		rows[i] = map[string]any(common.FloatsAsText(row).(common.DataRow))
	}
	a.r.recordDryRun(&DryRunNodeResult{NodeID: a.node.ID, Name: a.node.Name, Status: "success", Columns: p.Columns, Rows: rows})
	return nil
}

func (a *nodeAttempt) previewError(err error) error {
	return fmt.Errorf("persist node preview for %s (attempt %d): %w", a.node.Name, a.number, err)
}

// saveOutputArtifact stores the output a resume needs. The preview is not
// enough for that: it has 50 rows. A failure is logged and does not fail the
// node, since a resume that misses the artifact says so and stops.
func (r *Runner) saveOutputArtifact(node models.Node, port string, ds *common.DataSet, outputs *nodeOutputs) {
	if r.artifactStore == nil || nonResumableNodeTypes[node.Type] {
		return
	}
	if err := r.writeOutputArtifact(node.ID, port, ds, outputs); err != nil {
		r.log(node.ID, models.LogLevelWarning, "Failed to persist durable artifact for node %s (a future resume needing its output will fail loudly): %v", node.Name, err)
	}
}

// writeOutputArtifact records what outputs holds for a node as its durable
// output. ds is the same rows in memory, or nil when they are only stored.
//
// Where the store keeps its artifacts as blobs, a stored output is recorded
// by reference, and the rows are not encoded and written a second time.
func (r *Runner) writeOutputArtifact(nodeID, port string, ds *common.DataSet, outputs *nodeOutputs) error {
	refs, takesRefs := r.artifactStore.(RefArtifactWriter)
	if ref, stored := outputs.GetRef(outputKey(nodeID, port)); stored && takesRefs && (ds == nil || keepsArtifactsAsBlobs(r.artifactStore)) {
		return refs.WriteArtifactRef(r.run.ID, nodeID, artifactKey(port), ref)
	}
	if ds == nil {
		// The store takes rows only, so they are read back, for this write.
		var err error
		if ds, _, err = outputs.Get(outputKey(nodeID, port)); err != nil {
			return err
		}
	}
	return r.artifactStore.WriteArtifact(r.run.ID, nodeID, artifactKey(port), ds)
}
