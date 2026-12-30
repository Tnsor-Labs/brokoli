package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/ipc"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// A task gets its rows as a list, or as one Arrow table when its node says
// input_as: "table". That is how a task reads its input and not what the input
// is, so it is in the node's config and not in the task's interface (ADR-033
// section 8). The rows, and what the interface says of them, are the same.
const (
	inputAsKey   = "input_as"
	inputAsRows  = "rows"
	inputAsTable = "table"
)

// tableDatasetFilename is inputDatasetFilename for a table.
const tableDatasetFilename = "input.arrow"

// taskInputAs is what the config of a task node says of its input.
func taskInputAs(config map[string]any) (string, error) {
	switch as := config[inputAsKey]; as {
	case nil, "", inputAsRows:
		return inputAsRows, nil
	case inputAsTable:
		return inputAsTable, nil
	default:
		return "", fmt.Errorf("%s is %v, and has to be %q or %q", inputAsKey, as, inputAsRows, inputAsTable)
	}
}

// takesTable reports whether one of nodes, or of the nodes of a group, takes a
// table.
func takesTable(nodes []models.Node) bool {
	return slices.ContainsFunc(nodes, func(n models.Node) bool {
		return n.Config[inputAsKey] == inputAsTable || takesTable(n.Nodes)
	})
}

// requireTables is an error for a payload whose harness has no Arrow.
func requireTables(payload *taskbundlev2.Payload) error {
	if payload.Runtime != taskbundlev2.RuntimePython {
		return fmt.Errorf("%s is %q, which only a Python task can have, and this one runs on %s",
			inputAsKey, inputAsTable, payload.Runtime)
	}
	return nil
}

// stageAs is stage, or stageTable for a task that takes a table.
func (in *taskInput) stageAs(ctx context.Context, as, dir, name string, port taskinterface.PortValue) (taskharness.InputFile, error) {
	if as == inputAsTable && in != nil {
		return in.stageTable(ctx, dir, name, port)
	}
	path, err := in.stage(ctx, dir, name, port)
	if err != nil || path == "" {
		return taskharness.InputFile{}, err
	}
	return taskharness.InputFile{Port: name, Path: path, Codec: CodecNDJSON, As: inputAsRows}, nil
}

// stageTable is stage for a task that takes a table. Rows that no Arrow type
// holds, such as lists, are NDJSON, and the harness makes the table.
func (in *taskInput) stageTable(ctx context.Context, dir, name string, port taskinterface.PortValue) (taskharness.InputFile, error) {
	path := filepath.Join(dir, tableDatasetFilename)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- dir is this attempt's own folder, and O_EXCL refuses a file that is there
	if err != nil {
		return taskharness.InputFile{}, fmt.Errorf("write task input: %w", err)
	}
	format, err := in.writeTable(ctx, f, func() *rowContract {
		return newRowContract(port, in.count, taskinterface.DirectionInput, name, ErrTaskInputContractViolation)
	})
	if err = errors.Join(err, f.Close()); err != nil {
		return taskharness.InputFile{}, err
	}
	if format != "" {
		return taskharness.InputFile{Port: name, Path: path, Codec: CodecArrowIPC, As: inputAsTable}, nil
	}
	// Its own file: the first one is left as it is, with some of the rows.
	path, err = in.stage(ctx, dir, name, port)
	if err != nil {
		return taskharness.InputFile{}, err
	}
	return taskharness.InputFile{Port: name, Path: path, Codec: CodecNDJSON, As: inputAsTable}, nil
}

// writeTable writes the rows to f as Arrow streams, one after the other: a new
// one starts where a column has wider values than before. It returns the format
// of the file as an artifact.DatasetRef names it, or "" when some rows have no
// Arrow type, and what is in f is then of no use.
//
// An input without rows is a table without rows, since the task has to get one.
func (in *taskInput) writeTable(ctx context.Context, f *os.File, contract func() *rowContract) (string, error) {
	done, err := in.copyArrow(ctx, f, contract())
	if err != nil {
		return "", err
	}
	if done {
		return artifact.FormatArrowIPC, nil
	}
	if err := startAgain(f); err != nil {
		return "", err
	}
	return in.encodeArrow(ctx, f, contract())
}

func startAgain(f *os.File) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("write task input: %w", err)
	}
	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("write task input: %w", err)
	}
	return nil
}

// copyArrow copies an input that is stored as one Arrow stream. It reports
// false if it is not, or has a column that the rows of a task have as another
// type: a time of a database is a text there, and must not depend on where the
// rows were.
func (in *taskInput) copyArrow(ctx context.Context, w io.Writer, contract *rowContract) (bool, error) {
	if in.stored == nil || in.stored.Format != artifact.FormatArrowIPC {
		return false, nil
	}
	blob, err := in.open(ctx)
	if err != nil {
		return false, fmt.Errorf("read task input: %w", err)
	}
	defer blob.Close()
	// Whatever the reader takes is written, up to the last byte of the blob,
	// where the store has checked all of it.
	copied := io.TeeReader(blob, w)
	batches, err := NewArrowBatchReader(copied, in.stored.Columns)
	if err != nil {
		return false, fmt.Errorf("read task input: %w", err)
	}
	defer batches.Release()
	if !plainColumns(batches.rdr.Schema()) {
		return false, nil
	}
	if contract == nil {
		if _, err := io.Copy(io.Discard, contextReader{ctx, copied}); err != nil {
			return false, fmt.Errorf("copy task input: %w", err)
		}
		return true, nil
	}
	batches.ReuseRows()
	for n := int64(0); ; {
		batch, err := batches.Next()
		if err == io.EOF {
			return true, nil
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return false, fmt.Errorf("read task input: %w", err)
		}
		for _, row := range batch.Rows {
			if err := contract.check(n, row); err != nil {
				return false, err
			}
			n++
		}
	}
}

// plainColumns reports whether every column has a type that differs from the
// one of a row's values at most in its width.
func plainColumns(schema *arrow.Schema) bool {
	for _, field := range schema.Fields() {
		switch field.Type.ID() {
		case arrow.BOOL, arrow.INT8, arrow.INT16, arrow.INT32, arrow.INT64,
			arrow.UINT8, arrow.UINT16, arrow.UINT32, arrow.FLOAT32, arrow.FLOAT64,
			arrow.STRING, arrow.LARGE_STRING, arrow.BINARY, arrow.LARGE_BINARY:
		default:
			return false
		}
	}
	return true
}

// contextReader ends a long copy when its context does.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// encodeArrow writes the rows as Arrow once contract has accepted them. It
// returns what writeTable does.
func (in *taskInput) encodeArrow(ctx context.Context, w io.Writer, contract *rowContract) (string, error) {
	out := newDatasetStreamWriter(w, streamCodecAuto)
	batch := &common.DataSet{Columns: in.columns, Rows: make([]common.DataRow, 0, streamBatchRows)}
	flush := func() error {
		if !out.decided {
			if _, err := out.Decide(batch); err != nil {
				return err
			}
		}
		if out.ndjson != nil {
			return nil
		}
		err := out.WriteBatch(batch)
		batch.Rows = batch.Rows[:0]
		return err
	}
	var n int64
	for row, err := range in.rows(ctx) {
		if err != nil {
			return "", fmt.Errorf("read task input: %w", err)
		}
		if err := contract.check(n, row); err != nil {
			return "", err
		}
		n++
		batch.Rows = append(batch.Rows, maps.Clone(row))
		if len(batch.Rows) == streamBatchRows {
			if err := flush(); err != nil {
				return "", fmt.Errorf("write task input: %w", err)
			}
			if out.ndjson != nil {
				return "", nil
			}
		}
	}
	if n == 0 {
		return artifact.FormatArrowIPC, writeEmptyTable(w, in.columns)
	}
	if err := flush(); err != nil {
		return "", fmt.Errorf("write task input: %w", err)
	}
	if _, err := out.Close(); err != nil {
		return "", fmt.Errorf("write task input: %w", err)
	}
	if out.ndjson != nil {
		return "", nil
	}
	return out.Format(), nil
}

func writeEmptyTable(w io.Writer, columns []string) error {
	schema := arrowSchemaOf(columns, make([]arrow.DataType, len(columns)))
	if err := ipc.NewWriter(w, ipc.WithSchema(schema)).Close(); err != nil {
		return fmt.Errorf("write task input: %w", err)
	}
	return nil
}
