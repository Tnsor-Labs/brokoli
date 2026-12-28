package engine

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
)

// WriteCSV writes the rows that are left, without a header, and returns how
// many there were. They are what streamCSV writes for the rows of Next, but no
// row is built on the way.
func (b *ArrowBatchReader) WriteCSV(w *bufio.Writer, columns []string) (int64, error) {
	at := map[string]int{} // of two columns with one name, a row has the last
	for i, field := range b.rdr.Schema().Fields() {
		at[field.Name] = i
	}
	var rows int64
	var line []byte
	cells := make([]arrow.Array, len(columns)) // nil for a column that is not there
	for b.rdr.Next() {
		rec := b.rdr.RecordBatch()
		for n, name := range columns {
			if i, ok := at[name]; ok {
				cells[n] = rec.Column(i)
			}
		}
		for i := range int(rec.NumRows()) {
			line = line[:0]
			for n, cell := range cells {
				if n > 0 {
					line = append(line, ',')
				}
				if cell == nil {
					continue
				}
				var err error
				if line, err = appendArrowCSV(line, cell, i); err != nil {
					return 0, fmt.Errorf("arrow batch decode: column %q: %w", columns[n], err)
				}
			}
			if _, err := w.Write(endCSVLine(line, 0, len(cells))); err != nil {
				return 0, err
			}
		}
		rows += rec.NumRows()
	}
	if err := arrowStreamEnd(b.rdr, b.src); err != nil {
		return 0, fmt.Errorf("arrow batch decode: %w", err)
	}
	return rows, nil
}

// appendArrowCSV appends the field for what arrowValue returns for the cell.
// The types that most columns have need no value of type any in between.
func appendArrowCSV(line []byte, col arrow.Array, i int) ([]byte, error) {
	if col.IsNull(i) {
		return line, nil
	}
	switch c := col.(type) {
	case *array.String:
		return appendCSVText(line, c.Value(i)), nil
	case *array.Int64:
		return strconv.AppendInt(line, c.Value(i), 10), nil
	case *array.Float64:
		return appendCSVFloat(line, c.Value(i)), nil
	case *array.Boolean:
		return strconv.AppendBool(line, c.Value(i)), nil
	}
	v, err := arrowValue(col, i)
	if err != nil {
		return line, err
	}
	return appendCSVValue(line, v), nil
}

// appendCSVValue appends the field for a value of a row.
func appendCSVValue(line []byte, v any) []byte {
	switch v := v.(type) {
	case nil:
		return line
	case string:
		return appendCSVText(line, v)
	case int64:
		return strconv.AppendInt(line, v, 10)
	case float64:
		return appendCSVFloat(line, v)
	case bool:
		return strconv.AppendBool(line, v)
	}
	return appendCSVText(line, valueText(v))
}

// appendCSVFloat writes a whole number without a point, and never an exponent.
func appendCSVFloat(line []byte, f float64) []byte {
	if n, whole := numericValue(f).(int64); whole {
		return strconv.AppendInt(line, n, 10)
	}
	return strconv.AppendFloat(line, f, 'f', -1, 64)
}

// appendCSVText quotes s where encoding/csv does.
func appendCSVText(line []byte, s string) []byte {
	if s == "" {
		return line
	}
	first, _ := utf8.DecodeRuneInString(s)
	if s != `\.` && !unicode.IsSpace(first) && !strings.ContainsAny(s, "\",\r\n") {
		return append(line, s...)
	}
	line = append(line, '"')
	for before, after, found := strings.Cut(s, `"`); ; before, after, found = strings.Cut(after, `"`) {
		line = append(line, before...)
		if !found {
			return append(line, '"')
		}
		line = append(line, `""`...)
	}
}

// marshalCSV is the whole file for ds.
func marshalCSV(ds *common.DataSet) []byte {
	file := appendCSVHeader(nil, ds.Columns)
	for _, row := range ds.Rows {
		file = appendCSVRow(file, row, ds.Columns)
	}
	return file
}

func appendCSVHeader(line []byte, columns []string) []byte {
	start := len(line)
	for i, column := range columns {
		if i > 0 {
			line = append(line, ',')
		}
		line = appendCSVText(line, column)
	}
	return endCSVLine(line, start, len(columns))
}

// appendCSVRow appends a row as a line.
func appendCSVRow(line []byte, row common.DataRow, columns []string) []byte {
	start := len(line)
	for i, column := range columns {
		if i > 0 {
			line = append(line, ',')
		}
		line = appendCSVValue(line, row[column])
	}
	return endCSVLine(line, start, len(columns))
}

// endCSVLine ends the line that begins at start. An empty field that is alone
// on its line is quoted: a reader skips a blank line, and the row with it.
func endCSVLine(line []byte, start, fields int) []byte {
	if fields == 1 && len(line) == start {
		line = append(line, `""`...)
	}
	return append(line, '\n')
}
