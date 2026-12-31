package engine

import (
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// nameColumns gives columns to a result that has no rows, and so could not name
// them: a list says nothing about the rows that it lacks. They are the fields of
// the row that the step's output port declares, or otherwise if it declares none.
//
// Without them a file has no header, and a step that names a column fails on the
// one day that there is nothing to do.
func nameColumns(ds *common.DataSet, nodeInterface map[string]any, port string, otherwise []string) {
	if ds == nil || len(ds.Rows) > 0 || len(ds.Columns) > 0 {
		return
	}
	if declared, ok := portValueFromInterface(nodeInterface, "outputs", port); ok && declared.Row != nil {
		for _, field := range declared.Row.Fields {
			ds.Columns = append(ds.Columns, field.Name)
		}
	}
	if len(ds.Columns) == 0 {
		ds.Columns = append(ds.Columns, otherwise...)
	}
}

// onlyInputColumns are the columns of a task's rows when it has one input. A task
// that keeps none of them is most often a filter, and a code node's script gives
// back the same columns then.
func (a *taskAttempt) onlyInputColumns() []string {
	if len(a.inputs) != 1 {
		return nil
	}
	for _, in := range a.inputs {
		if in != nil {
			return in.columns
		}
	}
	return nil
}
