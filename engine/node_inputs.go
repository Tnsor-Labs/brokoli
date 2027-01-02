package engine

import (
	"context"
	"fmt"
	"slices"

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
	// ports is the input of each port of a task whose edges name them. The
	// fields above are then empty.
	ports map[string]*taskInput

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
			upstreams = append(upstreams, sourceKey(edge))
		}
	}
	in.active = len(upstreams)
	if r.namesInputPorts(node) {
		return in, r.resolvePorts(in, node, outputs)
	}
	mayStream := r.streamEligible(node, outputs) && in.active <= 1

	in.join = r.joinSides(node, outputs, edgeStates)
	if in.join == nil {
		for _, from := range upstreams {
			if err := r.takeInput(in, node, from, outputs, mayStream); err != nil {
				return nil, fmt.Errorf("resolve input from node %s: %w", outputName(from), err)
			}
		}
		if in.table == nil {
			r.noteGeneratorInput(node, in.all, in.ref)
		}
		r.warnOfUnusedRows(node, in, upstreams)
	}

	in.streamed = mayStream && in.canStream(node.Type)
	if in.data == nil && !isSource(node.Type) {
		in.data = &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
	}
	return in, nil
}

// namesInputPorts reports whether node is a task with an edge that names the
// port it leads to.
func (r *Runner) namesInputPorts(node models.Node) bool {
	return node.Type == models.NodeTypeTask && slices.ContainsFunc(r.pipe.Edges, func(e models.Edge) bool {
		return e.To == node.ID && e.ToPort != ""
	})
}

// resolvePorts collects the input of each port of a task. Every one comes in
// the form that it would have as the only input.
func (r *Runner) resolvePorts(in *nodeInputs, node models.Node, outputs *nodeOutputs) error {
	in.data = &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
	in.streamed = r.streamEligible(node, outputs)
	in.ports = make(map[string]*taskInput)
	for i, edge := range r.pipe.Edges {
		if edge.To != node.ID || in.edges[i] != edgeActive {
			continue
		}
		_, port := edgePorts(edge)
		one := &nodeInputs{active: 1, byNode: make(map[string]*common.DataSet)}
		err := r.takeInput(one, node, sourceKey(edge), outputs, in.streamed)
		if err == nil && one.table != nil {
			one, err = one.withRows(r.ctx, r, node, false, outputs, 0)
		}
		if err != nil {
			return fmt.Errorf("resolve input %q from node %s: %w", port, edge.From, err)
		}
		in.ports[port] = one.rows(outputs)
	}
	for port, cardinality := range declaredPorts(node, "inputs") {
		if cardinality == "one" && in.ports[port] == nil {
			return fmt.Errorf("task %s (%s) requires its input %q, and the step before it was skipped", node.Name, node.ID, port)
		}
	}
	return nil
}

// warnOfUnusedRows says in the log of a step that reads one input which rows it
// does not get. More than one edge into such a step is no mistake by itself: the
// branches of a condition may meet there, and an edge may only say what runs
// first.
func (r *Runner) warnOfUnusedRows(node models.Node, in *nodeInputs, upstreams []string) {
	if _, mapped := node.Config["map"]; mapped || nodeHasExpansion(node) || !readsOneInput(node.Type) {
		return
	}
	used := ""
	for _, from := range upstreams {
		id, port := splitOutputKey(from)
		ds, step := in.byNode[from], r.nodeByID(id)
		if ds == nil || step == nil {
			continue
		}
		name := fmt.Sprintf("%q", step.Name)
		if port != defaultOutputPort {
			name += fmt.Sprintf(", output %q", port)
		}
		if used == "" {
			used = name
			continue
		}
		if len(ds.Rows) > 0 && givesRows(step.Type) {
			r.log(node.ID, models.LogLevelWarning, "This step reads one input, the rows of %s. It does not get the %d rows of %s: a union or a join before it would combine them",
				used, len(ds.Rows), name)
		}
	}
}

// takeInput adds the output of one upstream node, in the form that costs
// least for this node. from is its outputKey.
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

// forTask is the input of each port of a task. A port that no step feeds is
// not there or nil, and its parameter then has its default.
func (in *nodeInputs) forTask(outputs *nodeOutputs) map[string]*taskInput {
	if in.ports != nil {
		return in.ports
	}
	return onInput(in.rows(outputs))
}

// rows is what one input brings a task, or nil if there is none. A step
// without rows does bring one.
func (in *nodeInputs) rows(outputs *nodeOutputs) *taskInput {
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

// readsOneInput reports whether a node reads the rows of one step, the first
// that an edge leads from.
func readsOneInput(t models.NodeType) bool {
	switch t {
	case models.NodeTypeJoin, models.NodeTypeUnion, models.NodeTypeWait, models.NodeTypeNotify, models.NodeTypeBash:
		return false
	default:
		return usesInput(t)
	}
}

// givesRows reports whether a node is there for the rows it returns. What the
// others return only says what they did.
func givesRows(t models.NodeType) bool {
	switch t {
	case models.NodeTypeMigrate, models.NodeTypeDBT, models.NodeTypeCall, models.NodeTypeApplyPipelines,
		models.NodeTypeWait, models.NodeTypeNotify, models.NodeTypeBash:
		return false
	default:
		return true
	}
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

func (r *Runner) nodeByID(id string) *models.Node {
	for i := range r.pipe.Nodes {
		if r.pipe.Nodes[i].ID == id {
			return &r.pipe.Nodes[i]
		}
	}
	return nil
}
