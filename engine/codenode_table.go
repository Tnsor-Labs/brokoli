package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// codeInput is the file with a script's rows. The zero value is no input.
type codeInput struct {
	path    string
	columns []string // of an NDJSON file, in order
	arrow   bool     // the file is Arrow streams and not NDJSON
	as      string   // inputAsTable for a script that takes a table, from any file
}

func (in *codeInput) remove() {
	if in.path != "" {
		_ = os.Remove(in.path)
	}
}

// moveInto moves the file to where the script can read it.
func (in *codeInput) moveInto(dir *userCodeDir) error {
	if in.path == "" {
		return nil
	}
	name := "in.ndjson"
	if in.arrow {
		name = "in.arrow"
	}
	path, err := dir.moveIn(in.path, name)
	if err != nil {
		return fmt.Errorf("stage code input: %w", err)
	}
	in.path = path
	return nil
}

// codeInputAs is taskInputAs for a code node.
func codeInputAs(config map[string]any) (string, error) {
	as, err := taskInputAs(config)
	if as != inputAsTable {
		return as, err
	}
	if language, _ := codeLanguage(config); language != "python" {
		return "", fmt.Errorf("%s is %q, which only a Python script can have", inputAsKey, inputAsTable)
	}
	if _, bundled := config["task_bundle"]; bundled {
		return "", fmt.Errorf("%s is %q, which a task_bundle cannot have: it has no pyarrow, since only the standard library can be imported in it",
			inputAsKey, inputAsTable)
	}
	return as, nil
}

// stageCodeInput writes the rows for a script of this config into a new file:
// as a table if it takes one, and otherwise with ndjson.
func stageCodeInput(ctx context.Context, config map[string]any, in *taskInput, ndjson func() (string, error)) (codeInput, error) {
	as, err := codeInputAs(config)
	if err != nil {
		return codeInput{}, err
	}
	staged := codeInput{as: as}
	if in == nil {
		return staged, nil
	}
	if as == inputAsTable {
		f, err := os.CreateTemp("", "brokoli_in_*.arrow")
		if err != nil {
			return codeInput{}, fmt.Errorf("stage code input: %w", err)
		}
		staged.path = f.Name()
		format, err := in.writeTable(ctx, f, func() *rowContract { return nil })
		if err = errors.Join(err, f.Close()); err != nil {
			staged.remove()
			return codeInput{}, fmt.Errorf("stage code input: %w", err)
		}
		if format != "" {
			staged.arrow = true
			return staged, nil
		}
		staged.remove()
	}
	staged.columns = in.columns
	staged.path, err = ndjson()
	return staged, err
}

// stageRowsFile writes the rows into a new temp file, which the caller removes.
func stageRowsFile(ds *common.DataSet) (string, error) {
	f, err := os.CreateTemp("", "brokoli_in_*.ndjson")
	if err != nil {
		return "", fmt.Errorf("stage code input: %w", err)
	}
	if err := errors.Join(f.Close(), WriteNDJSON(f.Name(), ds)); err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("stage code input: %w", err)
	}
	return f.Name(), nil
}

// executeCodeNodeOnTable is ExecuteCodeNodeProgress for a script that takes its
// rows as a table, which is a file for any number of rows.
func executeCodeNodeOnTable(ctx context.Context, script string, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int, progress func(int, string)) (*common.DataSet, string, error) {
	staged, err := stageCodeInput(ctx, nodeConfig, inputInMemory(input), func() (string, error) { return stageRowsFile(input) })
	if err != nil {
		return nil, "", err
	}
	defer staged.remove()
	res, err := executeCodeNodeStreamed(ctx, script, nil, staged, nodeConfig, runParams, taskParams, timeoutSec, progress)
	if err != nil {
		return nil, "", err
	}
	ds, err := res.dataset()
	return ds, res.stderr, err
}

// store puts the output file into outputs without holding it.
func (res *codeStreamResult) store(outputs *nodeOutputs) (*artifact.DatasetRef, error) {
	if !res.table {
		return storeNDJSONFileAsRef(outputs, res.outputPath, res.columns)
	}
	f, err := os.Open(filepath.Clean(res.outputPath))
	if err != nil {
		return nil, fmt.Errorf("read code output: %w", err)
	}
	defer f.Close()
	ref, err := storeTable(outputs, f, nil)
	if err != nil {
		return nil, fmt.Errorf("read code output: %w", err)
	}
	return ref, nil
}

// head reads the first n rows of the output file.
func (res *codeStreamResult) head(n int) (*common.DataSet, error) {
	if !res.table {
		return readNDJSONHead(res.outputPath, n)
	}
	f, err := os.Open(filepath.Clean(res.outputPath))
	if err != nil {
		return nil, fmt.Errorf("read code output: %w", err)
	}
	defer f.Close()
	batches, err := NewArrowBatchReader(f, nil)
	if err != nil {
		return nil, fmt.Errorf("read code output: %w", err)
	}
	defer batches.Release()
	ds := &common.DataSet{Columns: batches.Columns(), Rows: []common.DataRow{}}
	for len(ds.Rows) < n {
		batch, err := batches.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read code output: %w", err)
		}
		ds.Rows = append(ds.Rows, batch.Rows[:min(len(batch.Rows), n-len(ds.Rows))]...)
	}
	return ds, nil
}
