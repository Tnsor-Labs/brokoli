package engine

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// packedPort is the column of a packed dataset that says which output a row is
// of. The other columns are named "<output>.<column>", where the output is its
// place among outputPortsOf: the server and the worker have the same interface,
// and a name could have a dot of its own.
const packedPort = "output"

// packOutputs makes one dataset of what a task returned, because a worker has
// one result to give. It is stored once, under the claim of its attempt, so
// that the outputs arrive together or not at all, and every worker sends them
// without knowing that they are several.
func packOutputs(node models.Node, res nodeExecutionResult) (*common.DataSet, error) {
	if res.ports == nil {
		return res.output, nil
	}
	packed := &common.DataSet{Columns: []string{packedPort}}
	for i, port := range outputPortsOf(node) {
		ds := res.ports[port].output
		if ds == nil {
			return nil, fmt.Errorf("the output %q has no rows that a worker can send", port)
		}
		place := strconv.Itoa(i)
		names := make([]string, len(ds.Columns))
		for c, column := range ds.Columns {
			names[c] = place + "." + column
		}
		packed.Columns = append(packed.Columns, names...)
		packed.Rows = slices.Grow(packed.Rows, len(ds.Rows))
		for _, row := range ds.Rows {
			sent := make(common.DataRow, len(ds.Columns)+1)
			sent[packedPort] = place
			for c, column := range ds.Columns {
				if value, ok := row[column]; ok {
					sent[names[c]] = value
				}
			}
			packed.Rows = append(packed.Rows, sent)
		}
	}
	return packed, nil
}

// unpackOutputs is what packOutputs was given for the node. Every other step
// has one output, which is ds.
func unpackOutputs(node models.Node, ds *common.DataSet) (nodeExecutionResult, error) {
	if namedOutputs(node) == nil {
		return nodeExecutionResult{output: ds}, nil
	}
	type output struct {
		data  *common.DataSet
		names []string // of its columns in ds
	}
	ports := outputPortsOf(node)
	outputs := make(map[string]*output, len(ports)) // by place
	for i := range ports {
		outputs[strconv.Itoa(i)] = &output{data: &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}}
	}
	for _, name := range ds.Columns {
		if name == packedPort {
			continue
		}
		place, column, _ := strings.Cut(name, ".")
		o := outputs[place]
		if o == nil {
			return nodeExecutionResult{}, fmt.Errorf("the worker sent the column %q, which is of no output of task %s", name, node.Name)
		}
		o.names, o.data.Columns = append(o.names, name), append(o.data.Columns, column)
	}
	for _, row := range ds.Rows {
		place, _ := row[packedPort].(string)
		o := outputs[place]
		if o == nil {
			return nodeExecutionResult{}, fmt.Errorf("the worker sent a row that is of no output of task %s", node.Name)
		}
		own := make(common.DataRow, len(o.names))
		for c, name := range o.names {
			if value, ok := row[name]; ok {
				own[o.data.Columns[c]] = value
			}
		}
		o.data.Rows = append(o.data.Rows, own)
	}
	res := nodeExecutionResult{ports: make(map[string]nodeExecutionResult, len(ports))}
	for i, port := range ports {
		res.ports[port] = nodeExecutionResult{output: outputs[strconv.Itoa(i)].data}
	}
	return res, nil
}
