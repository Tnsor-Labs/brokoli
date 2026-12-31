package engine

import (
	"maps"
	"slices"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Recording what a node execution consumed and produced (ADR-039 part 4).
//
// The lineage graph answers "how is this pipeline wired". This answers
// "what did this run actually do", which is the question behind every
// report of a wrong number, and the two can differ: a pipeline is edited,
// and yesterday's run is not what is on screen today.
//
// Best effort, for the same reason attribution is: the run is the product
// and provenance is a report about it. Failing a run because a provenance
// row could not be written would trade an outage for a reporting gap.
//
// Best effort is not the same as unremarked. A write that does not land
// is recorded on the run itself (noteLineageGap, lineage_gap.go), so the
// absence of a provenance row is distinguishable from a run that never
// tried.
//
// Nothing is recorded for a dry run, which by definition did not consume
// or produce anything.

// recordNodeProvenance writes one node's execution record.
//
// Called after a successful execution, where the output is known. A
// failed node is deliberately not recorded: its output either does not
// exist or is the partial result of an attempt nothing downstream
// consumed, and a record of it would be an attestation of bytes that
// never became anybody's input. A dbt step is the exception, for the
// relations that it built before it failed (runDBT): those are
// in the database for anybody to read.
func (r *Runner) recordNodeProvenance(node models.Node, outputs *nodeOutputs, edgeStates []edgeResolution, result nodeExecutionResult) {
	if !r.recordsProvenance() {
		return
	}
	record := &models.NodeProvenance{NodeID: node.ID, Inputs: r.inputFacts(node, outputs, edgeStates), Relations: result.relations}
	if result.ports == nil {
		record.Output = outputFact(result, outputs, node.ID)
	}
	for _, port := range slices.Sorted(maps.Keys(result.ports)) {
		if fact := outputFact(result.ports[port], outputs, outputKey(node.ID, port)); fact != nil {
			fact.Port = port
			record.Outputs = append(record.Outputs, *fact)
		}
	}
	r.saveProvenance(record)
}

// outputFact describes what a node returned and outputs keeps under key.
func outputFact(result nodeExecutionResult, outputs *nodeOutputs, key string) *models.DatasetFact {
	// A node that returned rows in memory has no ref of its own; if the
	// engine spilled them, the stored ref is in outputs, and its digest is
	// the one the consumer of this dataset will record.
	ref := result.outputRef
	if ref == nil {
		ref, _ = outputs.GetRef(key)
	}
	return datasetFact("", result.output, ref)
}

func (r *Runner) recordsProvenance() bool {
	return !r.dryRun && r.run != nil && r.run.ID != ""
}

// saveProvenance stores a record of a node of this run.
func (r *Runner) saveProvenance(record *models.NodeProvenance) {
	provStore, ok := r.store.(interface {
		SaveNodeProvenance(*models.NodeProvenance) error
	})
	if !ok || !r.recordsProvenance() {
		return
	}
	record.RunID, record.RecordedAt = r.run.ID, time.Now().UTC()
	if err := provStore.SaveNodeProvenance(record); err != nil {
		// Was a log.Printf, which went to the process log and was never
		// associated with the run -- unreachable from the run even with
		// debug logging on.
		r.noteLineageGap(lineageProvenance, record.NodeID, err)
	}
}

// inputFacts describes every upstream dataset this execution consumed.
//
// Only ACTIVE edges. A branch that a condition node routed away from
// contributed nothing, and recording it with a zero row count would read
// as "it ran and produced nothing" -- a different and false statement.
func (r *Runner) inputFacts(node models.Node, outputs *nodeOutputs, edgeStates []edgeResolution) []models.DatasetFact {
	var facts []models.DatasetFact
	seen := map[string]bool{}
	add := func(edge models.Edge, fact models.DatasetFact) {
		fact.Port = r.namedPort(edge)
		facts = append(facts, fact)
	}
	for edgeIndex, edge := range r.pipe.Edges {
		if edge.To != node.ID || edgeIndex >= len(edgeStates) || edgeStates[edgeIndex] != edgeActive {
			continue
		}
		if seen[sourceKey(edge)] {
			// Two edges from the same upstream output are one dataset
			// consumed once, not two inputs.
			continue
		}
		seen[sourceKey(edge)] = true

		if ref, ok := outputs.GetRef(sourceKey(edge)); ok && ref != nil {
			add(edge, *datasetFact(edge.From, nil, ref))
			continue
		}
		// Held in memory: the row count and columns are known, the bytes
		// were never stored so there is nothing to digest.
		ds, _, err := outputs.Get(sourceKey(edge))
		if err != nil || ds == nil {
			// An upstream whose output cannot be read now is recorded by
			// name with nothing else, rather than omitted. That it was an
			// input is a fact; what it held is not one this can state.
			add(edge, models.DatasetFact{Node: edge.From})
			continue
		}
		add(edge, *datasetFact(edge.From, ds, nil))
	}
	return facts
}

// namedPort is the output that e reads, or "" when the step has only the one
// that every step has.
func (r *Runner) namedPort(e models.Edge) string {
	i := slices.IndexFunc(r.pipe.Nodes, func(n models.Node) bool { return n.ID == e.From })
	if i < 0 || namedOutputs(r.pipe.Nodes[i]) == nil {
		return ""
	}
	port, _ := edgePorts(e)
	return port
}

// datasetFact describes one dataset, from whichever form is present.
//
// Returns nil when there is no dataset at all, which is the honest record
// for a sink or a notify: they produce no dataset, and an empty fact
// would say they produced an empty one.
func datasetFact(nodeID string, ds *common.DataSet, ref *artifact.DatasetRef) *models.DatasetFact {
	switch {
	case ref != nil:
		return &models.DatasetFact{
			Node: nodeID, Digest: ref.Checksum, Format: ref.Format,
			RowCount: ref.RowCount, Columns: ref.Columns,
		}
	case ds != nil:
		return &models.DatasetFact{
			Node: nodeID, RowCount: int64(len(ds.Rows)), Columns: ds.Columns,
		}
	default:
		return nil
	}
}

// ProvenanceStore is the slice of store.Store this needs, named so a
// caller can see what provenance depends on without reading the runner.
type ProvenanceStore interface {
	SaveNodeProvenance(p *models.NodeProvenance) error
	GetRunProvenance(runID string) ([]models.NodeProvenance, error)
}

var _ ProvenanceStore = (store.Store)(nil)
