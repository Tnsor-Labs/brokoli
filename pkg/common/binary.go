package common

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
)

// Binary is a cell from a column of bytes, such as a bytea or a BLOB. It is a
// string and prints and encodes as one, so whatever reads a cell as text sees
// what it always saw. The type of its own is for a writer, which must not send
// arbitrary bytes as text.
type Binary string

// BytesMark is the key of the object that stands for a Binary in JSON, whose
// text must be valid Unicode. Its value is the base64 of the bytes. The
// wrappers of the code node have the name too (wrapper.py and contract.mjs),
// and it is part of the plugin protocol.
const BytesMark = "$brokoli:bytes"

// Marked is the object that stands for b in JSON.
func (b Binary) Marked() map[string][]byte {
	return map[string][]byte{BytesMark: []byte(b)}
}

// MarkBytes returns row with each cell of bytes as the object that stands for
// it, and whether there was one. It leaves row itself as it is.
func MarkBytes[M ~map[string]any](row M) (M, bool) {
	marked := false
	for col, v := range row {
		if b, ok := v.(Binary); ok {
			if !marked {
				row, marked = maps.Clone(row), true
			}
			row[col] = b.Marked()
		}
	}
	return row, marked
}

// UnmarkBytes puts a Binary in place of each cell of a decoded row that stands
// for one.
func UnmarkBytes(row map[string]any) error {
	for col, v := range row {
		object, ok := v.(map[string]any)
		if !ok || len(object) != 1 {
			continue
		}
		text, ok := object[BytesMark].(string)
		if !ok {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return fmt.Errorf("column %q: %w", col, err)
		}
		row[col] = Binary(b)
	}
	return nil
}

// WireRow is a row that travels as JSON between a server and a worker, and
// arrives as it was sent. Decoded as a plain map, every number becomes a
// float64, which changes a whole number past 2^53, and bytes that are no text
// are replaced.
type WireRow map[string]any

// MarshalJSON marks the cells of bytes.
func (r WireRow) MarshalJSON() ([]byte, error) {
	marked, _ := MarkBytes(map[string]any(r))
	return json.Marshal(marked)
}

// UnmarshalJSON reads numbers as the other rows of the engine have them, and
// marked cells as bytes.
func (r *WireRow) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var row map[string]any
	if err := dec.Decode(&row); err != nil {
		return err
	}
	NormalizeJSONNumbers(row)
	*r = row
	return UnmarkBytes(row)
}
