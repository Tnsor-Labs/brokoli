package engine

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
)

// WriteNDJSON writes the rows that are left as lines of JSON. They are what
// encoding the rows of Next gives, with bytes marked and a NaN as text, but no
// row is built on the way.
func (b *ArrowBatchReader) WriteNDJSON(w io.Writer) error {
	out := bufio.NewWriterSize(w, encodeBufferSize)
	columns := ndjsonColumnsOf(b.rdr.Schema())
	var line []byte
	for b.rdr.Next() {
		rec := b.rdr.RecordBatch()
		for i := range int(rec.NumRows()) {
			line = append(line[:0], '{')
			for n, column := range columns {
				if n > 0 {
					line = append(line, ',')
				}
				line = append(line, column.key...)
				var err error
				if line, err = appendArrowCell(line, rec.Column(column.at), i); err != nil {
					return fmt.Errorf("arrow batch decode: column %q: %w", rec.ColumnName(column.at), err)
				}
			}
			line = append(line, "}\n"...)
			if _, err := out.Write(line); err != nil {
				return err
			}
		}
	}
	if err := arrowStreamEnd(b.rdr, b.src); err != nil {
		return fmt.Errorf("arrow batch decode: %w", err)
	}
	return out.Flush()
}

type ndjsonColumn struct {
	at  int    // its position in the schema
	key string // its name as JSON, with the colon
}

// ndjsonColumnsOf is the order encoding/json gives the keys of a row: by name.
// The last of two columns with one name is the one a row has.
func ndjsonColumnsOf(schema *arrow.Schema) []ndjsonColumn {
	last := map[string]int{}
	for at, field := range schema.Fields() {
		last[field.Name] = at
	}
	names := make([]string, 0, len(last))
	for name := range last {
		names = append(names, name)
	}
	slices.Sort(names)
	columns := make([]ndjsonColumn, len(names))
	for i, name := range names {
		columns[i] = ndjsonColumn{at: last[name], key: string(appendJSONText(nil, name)) + ":"}
	}
	return columns
}

// appendArrowCell appends the JSON of what arrowValue returns for the cell.
// The types that most columns have need no value of type any in between.
func appendArrowCell(line []byte, col arrow.Array, i int) ([]byte, error) {
	if col.IsNull(i) {
		return append(line, "null"...), nil
	}
	switch c := col.(type) {
	case *array.String:
		return appendJSONText(line, c.Value(i)), nil
	case *array.Int64:
		return strconv.AppendInt(line, c.Value(i), 10), nil
	case *array.Float64:
		return appendJSONFloat(line, c.Value(i)), nil
	case *array.Boolean:
		return strconv.AppendBool(line, c.Value(i)), nil
	}
	v, err := arrowValue(col, i)
	if err != nil {
		return line, err
	}
	switch v := v.(type) {
	case string:
		return appendJSONText(line, v), nil
	case int64:
		return strconv.AppendInt(line, v, 10), nil
	case float64:
		return appendJSONFloat(line, v), nil
	case common.Binary:
		line = append(line, `{"`+common.BytesMark+`":"`...)
		line = base64.StdEncoding.AppendEncode(line, []byte(v))
		return append(line, `"}`...), nil
	}
	return line, fmt.Errorf("a value of type %T has no JSON here", v)
}

// appendJSONText appends s as encoding/json writes it.
func appendJSONText(line []byte, s string) []byte {
	if !isPlainJSON(s) {
		text, _ := json.Marshal(s) // cannot fail for a string
		return append(line, text...)
	}
	line = append(line, '"')
	line = append(line, s...)
	return append(line, '"')
}

// isPlainJSON reports whether encoding/json writes s as it is, between quotes.
// It says no to every text with the byte 0xE2, with which the two line ends
// that it escapes begin.
func isPlainJSON(s string) bool {
	ascii := true
	for i := range len(s) {
		switch c := s[i]; {
		case c < ' ', c == '"', c == '\\', c == '<', c == '>', c == '&', c == 0xE2:
			return false
		case c >= utf8.RuneSelf:
			ascii = false
		}
	}
	return ascii || utf8.ValidString(s)
}

// appendJSONFloat appends f as encoding/json writes it, which is a whole number
// without a point, or a NaN or an infinity as its text.
func appendJSONFloat(line []byte, f float64) []byte {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return append(append(append(line, '"'), fmt.Sprint(f)...), '"')
	}
	if n, whole := numericValue(f).(int64); whole {
		return strconv.AppendInt(line, n, 10)
	}
	if size := math.Abs(f); size >= 1e-6 && size < 1e21 {
		return strconv.AppendFloat(line, f, 'f', -1, 64)
	}
	// 1e-09 is written as 1e-9.
	return append(line, strings.Replace(strconv.FormatFloat(f, 'e', -1, 64), "e-0", "e-", 1)...)
}
