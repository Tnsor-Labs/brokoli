package engine

import (
	"context"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// nodeInputs is what the active edges into a node bring it. The rows of an
// edge arrive in one of three forms: in memory (data, all, byNode), as a
// blob to read a batch at a time (ref), or as a query on the database that
// still holds them (table). A join of stored inputs has them in join.
type nodeInputs struct {
	// edges is how every edge of the pipeline was resolved when the node
	// started, by the edge's index.
	edges []edgeResolution
	// active is how many edges bring this node something.
	active int

	// data is the first input in memory. A node that is not a source never
	// sees nil here: without rows in memory it is an empty dataset.
	data *common.DataSet
	// schema has the column types of data, ref or table, where known (#363).
	schema     columnSchema
	all        []*common.DataSet
	allSchemas []columnSchema
	// byNode is all by upstream node, for a mapped node, which names the
	// inputs it maps over (#31).
	byNode map[string]*common.DataSet

	ref       *artifact.DatasetRef
	table     *TableRef
	tableFrom string
	join      []joinSide

	// streamed says that the node runs a batch at a time, from ref or as
	// the producer of its own rows (ADR-019).
	streamed bool
}

// resolveInputs collects the outputs of the nodes before this one. Whether
// the node can stream is decided first, since an input that is streamed must
// not be read into memory here.
func (r *Runner) resolveInputs(node models.Node, outputs *nodeOutputs, edgeStates []edgeResolution) (*nodeInputs, error) {
	in := &nodeInputs{edges: edgeStates, byNode: make(map[string]*common.DataSet)}
	var upstreams []string
	for i, edge := range r.pipe.Edges {
		if edge.To == node.ID && edgeStates[i] == edgeActive {
			upstreams = append(upstreams, edge.From)
		}
	}
	in.active = len(upstreams)
	mayStream := r.streamEligible(node, outputs) && in.active <= 1

	in.join = r.joinSides(node, outputs, edgeStates)
	if in.join == nil {
		for _, from := range upstreams {
			if err := r.takeInput(in, node, from, outputs, mayStream); err != nil {
				return nil, fmt.Errorf("resolve input from node %s: %w", from, err)
			}
		}
		if in.table == nil {
			r.noteGeneratorInput(node, in.all, in.ref)
		}
	}

	in.streamed = mayStream && in.canStream(node.Type)
	if in.data == nil && !isSource(node.Type) {
		in.data = &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
	}
	return in, nil
}

// takeInput adds the output of one upstream node, in the form that costs
// least for this node.
func (r *Runner) takeInput(in *nodeInputs, node models.Node, from string, outputs *nodeOutputs, mayStream bool) error {
	schema := outputs.Schema(from)
	table, isTable := outputs.GetTable(from)
	if isTable && !usesInput(node.Type) {
		return nil
	}
	// Nothing combines a table reference with another input, so a node with
	// several reads the rows below.
	if isTable && in.active == 1 {
		in.table, in.tableFrom, in.schema = table, from, schema
		return nil
	}
	if mayStream {
		if ref, stored := outputs.GetRef(from); stored {
			in.ref, in.schema = ref, schema
			return nil
		}
	}

	ds, ok, err := outputs.Get(from)
	if isTable {
		ds, err = r.materializeTableRef(r.ctx, node.ID, table, false, 0)
		ok = true
	}
	if err != nil {
		// An output that was spilled and cannot be read back. Going on would
		// hand this node an empty input (Tnsor-Labs/brokoli#8).
		return err
	}
	if !ok {
		return nil
	}
	if in.data == nil {
		in.data, in.schema = ds, schema
	}
	in.all = append(in.all, ds)
	in.allSchemas = append(in.allSchemas, schema)
	in.byNode[from] = ds
	return nil
}

// withRows is the input of a node that cannot use its table reference: the rows
// behind it, which refused says the database cannot compute.
func (in *nodeInputs) withRows(ctx context.Context, r *Runner, node models.Node, refused bool, outputs *nodeOutputs, attempt int) (*nodeInputs, error) {
	read := *in
	if r.streamEligible(node, outputs) {
		ref, err := r.streamTableRef(ctx, node.ID, in.table, refused, outputs, attempt)
		read.ref = ref
		read.streamed = read.canStream(node.Type)
		return &read, err
	}
	ds, err := r.materializeTableRef(ctx, node.ID, in.table, refused, attempt)
	read.data, read.all, read.allSchemas = ds, []*common.DataSet{ds}, []columnSchema{in.schema}
	read.byNode = map[string]*common.DataSet{in.tableFrom: ds}
	return &read, err
}

// canStream reports whether a node that may stream has something to stream
// from. An input in memory already fits, and the batch path is faster. A
// code node also streams without any input, since its output may be large, and
// a task always does: its input goes to a file from wherever it is.
func (in *nodeInputs) canStream(t models.NodeType) bool {
	switch t {
	case models.NodeTypeTransform, models.NodeTypeFilter, models.NodeTypeProject, models.NodeTypeAggregate, models.NodeTypeQualityCheck, models.NodeTypeContractGate,
		models.NodeTypeSinkFile, models.NodeTypeSinkAPI, models.NodeTypeSinkDB:
		return in.ref != nil
	case models.NodeTypeCode:
		return in.ref != nil || in.active == 0
	case models.NodeTypeSourceDB:
		return in.active == 0
	default:
		return true
	}
}

// forTask is the input of a task, or nil if no step feeds it: the parameter
// of the task then has its default. A step without rows does feed it.
func (in *nodeInputs) forTask(outputs *nodeOutputs) *taskInput {
	if in.active == 0 && len(in.all) == 0 {
		return nil
	}
	if in.ref != nil {
		return inputInStore(outputs, in.ref)
	}
	return inputInMemory(in.data)
}

func isSource(t models.NodeType) bool {
	return t == models.NodeTypeSourceFile || t == models.NodeTypeSourceAPI || t == models.NodeTypeSourceDB
}

// usesInput reports whether a node does anything with the rows an edge
// brings it. For the others the edge only says what runs first.
func usesInput(t models.NodeType) bool {
	switch t {
	case models.NodeTypeMigrate, models.NodeTypeDBT, models.NodeTypeCall:
		return false
	default:
		return !isSource(t)
	}
}
