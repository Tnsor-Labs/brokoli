package engine

import "github.com/Tnsor-Labs/brokoli/models"

// The assets a pipeline reads and writes, named the same way the lineage
// graph names them.
//
// This exists so a lineage consumer outside the engine -- an
// OpenLineage-compatible catalogue, for instance -- can be told which
// datasets a run touched. The graph endpoint already computes exactly
// this and then keeps it to itself.
//
// Deliberately the same assets as in the lineage graph. Two functions
// that each decide what "the asset behind this node" means would drift,
// and the first symptom would be a catalogue and a lineage page naming
// the same table differently, which is worse than either being wrong
// alone.

// PipelineAsset is one external dataset a pipeline reads or writes.
type PipelineAsset struct {
	// ID is the stable asset identifier the lineage graph uses, of the
	// form "file:/path" or "table:db.table".
	ID string
	// Type is "file", "table" or "api".
	Type string
	// Name is the display name: a filename, a table name, a URL.
	Name string
}

// PipelineAssets lists what a pipeline reads and what it writes.
//
// Derived from the pipeline definition, so it describes what the
// pipeline is declared to touch. A run that fails partway still declares
// the same assets; whether they were actually written is a separate
// question this does not answer.
func PipelineAssets(p *models.Pipeline) (inputs, outputs []PipelineAsset) {
	if p == nil {
		return nil, nil
	}
	lp := resolveForLineage(p)
	for _, n := range p.Nodes {
		node, input, _ := lp.asset(lp.resolved[n.ID])
		if node.ID == "" {
			// Not an asset, or one that the node does not name: a
			// source_file with no path. Skipped rather than emitted as an
			// empty identity, which would merge every unnamed asset in the
			// catalogue into one.
			continue
		}
		asset := PipelineAsset{ID: node.ID, Type: node.Type, Name: node.Name}
		if input {
			inputs = append(inputs, asset)
		} else {
			outputs = append(outputs, asset)
		}
	}
	return dedupeAssets(inputs), dedupeAssets(outputs)
}

// dedupeAssets removes repeats, keeping order.
//
// A pipeline may read the same file from two nodes, and a catalogue that
// receives it twice records two reads of one dataset.
func dedupeAssets(assets []PipelineAsset) []PipelineAsset {
	if len(assets) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(assets))
	out := assets[:0]
	for _, a := range assets {
		if seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		out = append(out, a)
	}
	return out
}
