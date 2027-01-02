package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

type nodeExecutionResult struct {
	output    *common.DataSet
	condition *bool
	// outputRef is the ADR-019 Milestone 1 alternative to output: the
	// node's result already in the blob store, never materialized. At
	// most one of output/outputRef is set; every consumer of output in
	// executeNode's success path has a ref-aware branch.
	outputRef *artifact.DatasetRef
	// ports has a result for each output of a task that names its outputs, and
	// then output, outputRef and outputTable are not set.
	ports map[string]nodeExecutionResult
	// outputTable is ADR-023's TableRef: the node's rows are still in their
	// database and were never read out. At most one of output/outputRef/
	// outputTable is set.
	outputTable *TableRef
	// pushedRowCount is the row count the server reported for a segment that
	// executed in the database, which is the only count source such a
	// segment has.
	pushedRowCount int64
	// pushedAbsorbed names the nodes whose work a pushed-down segment
	// already performed, so each can be credited with the segment's count.
	pushedAbsorbed []string
	// inputRead is the input of a node that was offered a table reference
	// and could not use it, once its rows had been read.
	inputRead *nodeInputs
	// relations are the tables and views that a dbt step built.
	relations []models.BuiltRelation
	// outputSchema is what this node could say about its output columns'
	// real types (#363). Nil is the normal answer -- most nodes cannot
	// say, and a consumer that gets nothing infers, as it always did.
	outputSchema columnSchema
}

// onlyOutput returns the result of a task where there is room for one.
func (res nodeExecutionResult) onlyOutput() (*common.DataSet, error) {
	if res.ports != nil {
		return nil, fmt.Errorf("the task returned the outputs %s, and only a single result can be used here",
			strings.Join(slices.Sorted(maps.Keys(res.ports)), ", "))
	}
	return res.output, nil
}

// nodeRowCount is what a completed node reports as its row count.
//
// Order matters. A terminal node — every sink — produces no dataset, so
// deriving the count from the output alone reported 0 rows for the one
// node an operator most wants a number from: "how many rows did we
// actually load?", answered by the run summary as zero, for every sink,
// always. What a sink consumed is what it wrote, so the input is the
// fallback.
//
// inputRef is checked before input because a streamed node has both: the
// reference it actually read, and the empty placeholder executeNode
// substitutes so non-source handlers never see a nil input. Checking
// input first matched that placeholder and reported 0 rows for every
// streamed sink.
func nodeRowCount(output *common.DataSet, outputRef *artifact.DatasetRef, input *common.DataSet, inputRef *artifact.DatasetRef) int {
	switch {
	case output != nil:
		// A migrate node's output is a one-row SUMMARY, not the rows it
		// moved: reporting len(Rows)=1 told the monitor a sync of 5,000 rows
		// moved one. The summary carries the true count in migrated_rows.
		if n, ok := migratedRowsFromSummary(output); ok {
			return n
		}
		return len(output.Rows)
	case outputRef != nil:
		return int(outputRef.RowCount)
	case inputRef != nil:
		return int(inputRef.RowCount)
	case input != nil:
		return len(input.Rows)
	}
	return 0
}

func outputExecutionResult(output *common.DataSet, err error) (nodeExecutionResult, error) {
	return nodeExecutionResult{output: output}, err
}
