package engine

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// taskInput is the rows that a task gets, wherever they are: in memory, stored
// by this server, or stored for the worker that runs the task. Nil is no
// input.
type taskInput struct {
	columns []string
	// count is how many rows there are. A worker that fetches them only knows
	// that they are too many for its work order.
	count int64
	// rows reads them from the first one. A row is only good until the next.
	rows func(ctx context.Context) iter.Seq2[common.DataRow, error]
	// stored is where the content is, if a store has it as a dataset, and open
	// opens it.
	stored *artifact.DatasetRef
	open   func(ctx context.Context) (io.ReadCloser, error)
}

// onInput is what a task gets that has only the default input port.
func onInput(in *taskInput) map[string]*taskInput {
	return map[string]*taskInput{defaultInputPort: in}
}

func inputInMemory(ds *common.DataSet) *taskInput {
	if ds == nil {
		return nil
	}
	return &taskInput{columns: ds.Columns, count: int64(len(ds.Rows)), rows: func(context.Context) iter.Seq2[common.DataRow, error] {
		return func(yield func(common.DataRow, error) bool) {
			for _, row := range ds.Rows {
				if !yield(row, nil) {
					return
				}
			}
		}
	}}
}

func inputInStore(outputs *nodeOutputs, ref *artifact.DatasetRef) *taskInput {
	if ref == nil {
		return nil
	}
	open := func(ctx context.Context) (io.ReadCloser, error) {
		return outputs.blobs.Open(ctx, &ref.ArtifactRef)
	}
	return &taskInput{columns: ref.Columns, count: ref.RowCount, stored: ref, open: open, rows: func(ctx context.Context) iter.Seq2[common.DataRow, error] {
		return func(yield func(common.DataRow, error) bool) {
			batches, closer, err := outputs.OpenBatches(ref)
			if err != nil {
				yield(nil, err)
				return
			}
			defer closer.Close()
			reuseRows(batches)
			for {
				batch, err := batches.Next()
				if err == io.EOF {
					return
				}
				if err = cmp.Or(ctx.Err(), err); err != nil {
					yield(nil, err)
					return
				}
				for _, row := range batch.Rows {
					if !yield(row, nil) {
						return
					}
				}
			}
		}
	}}
}

// collect returns the rows, for a caller that needs them all.
func (in *taskInput) collect(ctx context.Context) (*common.DataSet, error) {
	ds := &common.DataSet{Columns: in.columns}
	for row, err := range in.rows(ctx) {
		if err != nil {
			return nil, fmt.Errorf("read task input: %w", err)
		}
		ds.Rows = append(ds.Rows, maps.Clone(row))
	}
	return ds, nil
}

// encode writes the rows as NDJSON, which every harness reads, once contract
// has accepted them. A cell of bytes has the form a task's contract gives it,
// {"$bptd":"bytes",...} (ADR-032 section 4), and a NaN or an infinity is its
// text, as in every other place. encodeNDJSON would mark an empty dataset in a
// way that no harness knows.
func (in *taskInput) encode(ctx context.Context, w io.Writer, contract *rowContract) error {
	buf := bufio.NewWriterSize(w, encodeBufferSize)
	encoder := rowJSON{spell: func(b common.Binary) any { return b.Tagged() }}
	var line []byte
	var n int64
	for row, err := range in.rows(ctx) {
		if err != nil {
			return fmt.Errorf("read task input: %w", err)
		}
		if err := contract.check(n, row); err != nil {
			return err
		}
		if line, err = encoder.append(line[:0], in.columns, row); err != nil {
			return fmt.Errorf("write task input: row %d: %w", n, err)
		}
		if _, err := buf.Write(append(line, '\n')); err != nil {
			return fmt.Errorf("write task input: %w", err)
		}
		n++
	}
	if err := buf.Flush(); err != nil {
		return fmt.Errorf("write task input: %w", err)
	}
	return nil
}

// inputDatasetFilename is the file with a task's input. The worker writes it
// into the attempt's folder, not where the task writes its output.
const inputDatasetFilename = "input.ndjson"

// stage writes the input into dir and returns the path of the file, or "" if
// there is no input. The rows are checked against the port they go to on the
// way, so an error means that the task must not start and names the port.
//
// Without rows the file is empty: the task has to get an input without rows,
// and not be called as if no step came before it.
//
// The codec is the one that outputs are read in (ADR-033 section 8's
// baseline): what one task writes, another reads. A cell that a row lacks stays
// absent.
func (in *taskInput) stage(ctx context.Context, dir string, contract func() *rowContract) (string, error) {
	if in == nil {
		return "", nil
	}
	path := filepath.Join(dir, inputDatasetFilename)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- dir is this attempt's own folder, and O_EXCL refuses a file that is there
	if err != nil {
		return "", fmt.Errorf("write task input: %w", err)
	}
	if err = errors.Join(in.encode(ctx, f, contract()), f.Close()); err != nil {
		return "", err
	}
	return path, nil
}

// say writes a line about the attempt to the log of the run.
func (a *taskAttempt) say(line string) {
	if line != "" && a.handlers.OnLog != nil {
		a.handlers.OnLog(taskharness.Log{Level: "info", Message: line})
	}
}

// stageInputs writes the input of each port into a folder of its own in dir.
// A port that the task does not declare gets nothing: it would be an argument
// that the task's author did not ask for.
func (a *taskAttempt) stageInputs(ctx context.Context, as, dir string) ([]taskharness.InputFile, error) {
	var files []taskharness.InputFile
	for _, name := range slices.Sorted(maps.Keys(a.inputs)) {
		in := a.inputs[name]
		port, declared := portValueFromInterface(a.nodeInterface, "inputs", name)
		if in == nil || !declared {
			continue
		}
		own, err := os.MkdirTemp(dir, "input-")
		if err != nil {
			return nil, fmt.Errorf("write task input: %w", err)
		}
		var contract *rowContract
		file, err := in.stageAs(ctx, as, own, func() *rowContract {
			contract = newRowContract(port, in.count, taskinterface.DirectionInput, name, ErrTaskInputContractViolation)
			return contract
		})
		if err != nil {
			return nil, err
		}
		a.say(contract.coverage())
		file.Port = name
		files = append(files, file)
	}
	return files, nil
}
