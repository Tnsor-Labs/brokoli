package engine

import (
	"context"
	"fmt"
	"io"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/loaders"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
)

// PutCSV stores a CSV file, and returns its first row next to the reference.
// The content is what PutStream stores for the rows of the file, but a row is
// never built: all that a CSV holds is text, so its fields go into columns of
// text as they are read. That includes a column without any value, whose type
// cannot be told from rows.
func (o *nodeOutputs) PutCSV(ctx context.Context, path string) (*artifact.DatasetRef, common.DataRow, error) {
	if !o.spillEnabled() {
		return nil, nil, fmt.Errorf("stream output: spilling is not enabled")
	}
	if streamCodecFromEnv() == streamCodecNDJSON {
		return o.putCSVRows(ctx, path)
	}
	var columns []string
	var rows int64
	var first common.DataRow
	blob, err := putBlob(ctx, o.blobs, o.namespace, artifact.MediaTypeArrowIPC, func(w io.Writer) (err error) {
		var out *textColumns
		columns, rows, err = loaders.StreamRecords(ctx, path, func(columns, record []string) error {
			if out == nil {
				out, first = newTextColumns(w, columns), csvRow(columns, record)
			}
			return out.append(record)
		})
		if err != nil {
			return err
		}
		if out == nil {
			out = newTextColumns(w, columns)
		}
		return out.enc.Close()
	})
	if err != nil {
		return nil, nil, err
	}
	return &artifact.DatasetRef{ArtifactRef: *blob, Format: artifact.FormatArrowIPC, Columns: columns, RowCount: rows}, first, nil
}

func (o *nodeOutputs) putCSVRows(ctx context.Context, path string) (*artifact.DatasetRef, common.DataRow, error) {
	var columns []string
	var first common.DataRow
	ref, err := o.PutStream(func(emit func(*common.DataSet) error) (err error) {
		columns, _, err = loaders.StreamBatches(ctx, path, 0, func(batch *common.DataSet) error {
			if first == nil {
				first = batch.Rows[0]
			}
			return emit(batch)
		})
		return err
	}, func() []string { return columns })
	return ref, first, err
}

func csvRow(columns, record []string) common.DataRow {
	row := make(common.DataRow, len(columns))
	for i, column := range columns {
		row[column] = nil
		if record[i] != "" {
			row[column] = record[i]
		}
	}
	return row
}

// textColumns writes records into an Arrow stream whose columns are all text.
type textColumns struct {
	enc      *arrowStreamEncoder
	builders []*array.StringBuilder
	from     []int // the field of a record that each column takes
}

func newTextColumns(w io.Writer, columns []string) *textColumns {
	fields := make([]arrow.Field, len(columns))
	last := map[string]int{} // of two columns with one name, a row has the last
	for i, name := range columns {
		fields[i] = arrow.Field{Name: name, Type: arrow.BinaryTypes.String, Nullable: true}
		last[name] = i
	}
	t := &textColumns{enc: newArrowStreamEncoder(w, arrow.NewSchema(fields, nil))}
	for i, name := range columns {
		t.builders = append(t.builders, t.enc.b.Field(i).(*array.StringBuilder))
		t.from = append(t.from, last[name])
	}
	return t
}

func (t *textColumns) append(record []string) error {
	for i, b := range t.builders {
		if text := record[t.from[i]]; text != "" {
			b.Append(text)
		} else {
			b.AppendNull()
		}
	}
	return t.enc.rowDone()
}
