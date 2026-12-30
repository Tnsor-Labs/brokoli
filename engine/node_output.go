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
		return a.keepPort(defaultOutputPort, true, result, in, outputs)
	}
	for i, port := range outputPortsOf(a.node.Node) {
		// The page has room for the preview of one output.
		if err := a.keepPort(port, i == 0, result.ports[port], in, outputs); err != nil {
			return err
		}
	}
	return nil
}

func (a *nodeAttempt) keepPort(port string, shown bool, result nodeExecutionResult, in *nodeInputs, outputs *nodeOutputs) error {
	r, id := a.r, outputKey(a.node.ID, port)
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
			if shown {
				preview, err := previewFromRef(outputs, result.outputRef, store.NodePreviewRowLimit)
				if err != nil {
					return a.previewError(err)
				}
				if err := a.savePreview(preview, result.outputRef.RowCount); err != nil {
					return err
				}
			}
			r.saveOutputArtifact(a.node.Node, port, nil, outputs)
		}
	}

	output := result.output
	if output == nil {
		return nil
	}
	if r.dryRun && r.dryRunMaxRows > 0 && len(output.Rows) > r.dryRunMaxRows {
		output.Rows = output.Rows[:r.dryRunMaxRows]
	}
	if err := outputs.PutPreferring(id, output, r.singleStoredInputFormat(a.node.Node, outputs, in.edges)); err != nil {
		r.log(a.node.ID, models.LogLevelWarning, "Could not spill output, keeping it in memory: %v", err)
	}
	if r.dryRun {
		if !shown {
			return nil
		}
		rows := make([]map[string]any, len(output.Rows))
		for i, row := range output.Rows {
			rows[i] = map[string]any(common.FloatsAsText(row).(common.DataRow))
		}
		r.recordDryRun(&DryRunNodeResult{NodeID: a.node.ID, Name: a.node.Name, Status: "success", Columns: output.Columns, Rows: rows})
		return nil
	}
	if shown {
		if err := a.savePreview(output, int64(len(output.Rows))); err != nil {
			return err
		}
	}
	r.saveOutputArtifact(a.node.Node, port, output, outputs)
	return nil
}

// savePreview stores the first rows of an output for the run page. total is
// how many rows the output has, which a preview of a stored one cannot tell.
func (a *nodeAttempt) savePreview(first *common.DataSet, total int64) error {
	err := a.r.store.SaveNodePreview(a.r.run.ID, a.node.ID, store.NodePreview{
		Columns: first.Columns, Rows: first.Rows,
		Truncated: total > int64(store.NodePreviewRowLimit), TotalRows: &total,
	})
	if err != nil {
		return a.previewError(err)
	}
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
