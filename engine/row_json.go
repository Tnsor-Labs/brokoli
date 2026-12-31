package engine

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// rowJSON writes rows as JSON objects with their cells in the order of the
// columns. encoding/json has the keys of a map in the order of the alphabet, and
// a script sees them in the order that they are written in.
type rowJSON struct {
	spell func(common.Binary) any // the form of a cell of bytes
	bytes bool                    // there was a cell of bytes

	of      []string // the columns that the next two are for
	columns []string // each once
	keys    []string // their names as JSON, with the colon
}

func (w *rowJSON) prepare(columns []string) {
	if w.keys != nil && slices.Equal(w.of, columns) {
		return
	}
	w.of, w.columns, w.keys = columns, nil, make([]string, 0, len(columns))
	for _, column := range columns {
		if !slices.Contains(w.columns, column) {
			w.columns = append(w.columns, column)
			w.keys = append(w.keys, jsonKey(column))
		}
	}
}

func jsonKey(name string) string { return string(appendJSONText(nil, name)) + ":" }

// append appends a row. A cell that the row does not have stays absent, and one
// of no column comes after the others.
func (w *rowJSON) append(line []byte, columns []string, row common.DataRow) (_ []byte, err error) {
	w.prepare(columns)
	line = append(line, '{')
	cells := 0
	cell := func(key string, value any) error {
		if cells++; cells > 1 {
			line = append(line, ',')
		}
		line = append(line, key...)
		line, err = w.appendCell(line, value)
		return err
	}
	for i, column := range w.columns {
		if value, ok := row[column]; ok {
			if err := cell(w.keys[i], value); err != nil {
				return line, err
			}
		}
	}
	if cells < len(row) {
		for _, name := range slices.Sorted(maps.Keys(row)) {
			if !slices.Contains(w.columns, name) {
				if err := cell(jsonKey(name), row[name]); err != nil {
					return line, err
				}
			}
		}
	}
	return append(line, '}'), nil
}

// appendCell appends a value as encoding/json writes it, but a NaN or an
// infinity as its text.
func (w *rowJSON) appendCell(line []byte, value any) ([]byte, error) {
	switch v := value.(type) {
	case nil:
		return append(line, "null"...), nil
	case string:
		return appendJSONText(line, v), nil
	case bool:
		return strconv.AppendBool(line, v), nil
	case int64:
		return strconv.AppendInt(line, v, 10), nil
	case float64:
		return appendJSONFloat(line, v), nil
	case common.Binary:
		w.bytes = true
		value = w.spell(v)
	}
	text, err := common.MarshalJSON(value)
	return append(line, text...), err
}

// markBytes is the form of bytes that ReadNDJSON and the wrappers of the code
// node know.
func markBytes(b common.Binary) any { return b.Marked() }

// rowsJSON is the few rows of ds as a script gets them outside a file.
func rowsJSON(ds *common.DataSet) ([]json.RawMessage, error) {
	w := rowJSON{spell: markBytes}
	rows := make([]json.RawMessage, len(ds.Rows))
	for i, row := range ds.Rows {
		var err error
		if rows[i], err = w.append(nil, ds.Columns, row); err != nil {
			return nil, err
		}
	}
	return rows, nil
}
