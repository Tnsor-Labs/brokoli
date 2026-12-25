package common

import (
	"encoding/base64"
	"fmt"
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
