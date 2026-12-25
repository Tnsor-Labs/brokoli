package engine

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// rowSpool is a temporary file of rows, written once from start to end and
// then read the same way. It is private to one node execution: rows come
// back with the Go types they went in with, which NDJSON does not promise,
// and nothing else ever reads the format.
type rowSpool struct {
	file    *os.File
	columns []string
	writer  *bufio.Writer
	buf     []byte
	rows    int64
}

const rowSpoolBuffer = 64 << 10

func newRowSpool(dir string, columns []string) (*rowSpool, error) {
	f, err := os.CreateTemp(dir, "rows-*")
	if err != nil {
		return nil, err
	}
	return &rowSpool{file: f, columns: columns, writer: bufio.NewWriterSize(f, rowSpoolBuffer)}, nil
}

const (
	cellAbsent byte = iota // the row has no such key
	cellNull
	cellFalse
	cellTrue
	cellInt64
	cellFloat64
	cellString
	cellBytes
	cellBinary
	cellTime
	cellJSON // anything else, as the dataset encoding writes it
)

func (s *rowSpool) write(in joinInput) error {
	b := binary.AppendUvarint(s.buf[:0], uint64(in.ordinal)) // #nosec G115 -- a row count, never negative
	if in.hasKey {
		b = appendText(append(b, 1), in.key)
	} else {
		b = append(b, 0)
	}
	for _, c := range s.columns {
		v, present := in.row[c]
		if !present {
			b = append(b, cellAbsent)
			continue
		}
		var err error
		if b, err = appendCell(b, v); err != nil {
			return fmt.Errorf("column %q: %w", c, err)
		}
	}
	s.buf = b
	s.rows++
	_, err := s.writer.Write(b)
	return err
}

func appendText[T ~string | []byte](b []byte, text T) []byte {
	return append(binary.AppendUvarint(b, uint64(len(text))), text...)
}

func appendCell(b []byte, v any) ([]byte, error) {
	switch v := v.(type) {
	case nil:
		return append(b, cellNull), nil
	case bool:
		if v {
			return append(b, cellTrue), nil
		}
		return append(b, cellFalse), nil
	case int64:
		return binary.AppendVarint(append(b, cellInt64), v), nil
	case float64:
		return binary.LittleEndian.AppendUint64(append(b, cellFloat64), math.Float64bits(v)), nil
	case string:
		return appendText(append(b, cellString), v), nil
	case []byte:
		return appendText(append(b, cellBytes), v), nil
	case common.Binary:
		return appendText(append(b, cellBinary), v), nil
	case time.Time:
		text, err := v.MarshalBinary()
		if err != nil {
			return b, err
		}
		return appendText(append(b, cellTime), text), nil
	}
	text, err := json.Marshal(v)
	if err != nil {
		return b, err
	}
	return appendText(append(b, cellJSON), text), nil
}

// rewind ends the writing and returns a reader over the rows.
func (s *rowSpool) rewind() (*rowSpoolReader, error) {
	if err := s.writer.Flush(); err != nil {
		return nil, err
	}
	s.writer, s.buf = nil, nil
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return &rowSpoolReader{r: bufio.NewReaderSize(s.file, rowSpoolBuffer), columns: s.columns, left: s.rows}, nil
}

// discard closes the file and removes it. Doing it again does nothing.
func (s *rowSpool) discard() {
	_ = s.file.Close()
	_ = os.Remove(s.file.Name())
}

type rowSpoolReader struct {
	r       *bufio.Reader
	columns []string
	left    int64
}

// next returns the next row, or io.EOF after the last one that was written.
// A file that ends before that is an error, never a short result.
func (s *rowSpoolReader) next() (joinInput, error) {
	if s.left == 0 {
		return joinInput{}, io.EOF
	}
	in, err := s.read()
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return joinInput{}, fmt.Errorf("read spooled rows: %w", err)
	}
	s.left--
	return in, nil
}

func (s *rowSpoolReader) read() (joinInput, error) {
	ordinal, err := binary.ReadUvarint(s.r)
	if err != nil {
		return joinInput{}, err
	}
	in := joinInput{ordinal: int64(ordinal), row: make(common.DataRow, len(s.columns))} // #nosec G115 -- written from an int64
	keyed, err := s.r.ReadByte()
	if err != nil {
		return joinInput{}, err
	}
	if keyed == 1 {
		key, err := s.text()
		if err != nil {
			return joinInput{}, err
		}
		in.key, in.hasKey = string(key), true
	}
	for _, c := range s.columns {
		kind, err := s.r.ReadByte()
		if err != nil {
			return joinInput{}, err
		}
		if kind == cellAbsent {
			continue
		}
		if in.row[c], err = s.cell(kind); err != nil {
			return joinInput{}, err
		}
	}
	return in, nil
}

func (s *rowSpoolReader) text() ([]byte, error) {
	n, err := binary.ReadUvarint(s.r)
	if err != nil {
		return nil, err
	}
	text := make([]byte, n)
	_, err = io.ReadFull(s.r, text)
	return text, err
}

func (s *rowSpoolReader) cell(kind byte) (any, error) {
	switch kind {
	case cellNull:
		return nil, nil
	case cellFalse:
		return false, nil
	case cellTrue:
		return true, nil
	case cellInt64:
		n, err := binary.ReadVarint(s.r)
		return n, err
	case cellFloat64:
		var bits [8]byte
		_, err := io.ReadFull(s.r, bits[:])
		return math.Float64frombits(binary.LittleEndian.Uint64(bits[:])), err
	}
	text, err := s.text()
	if err != nil {
		return nil, err
	}
	switch kind {
	case cellString:
		return string(text), nil
	case cellBytes:
		return text, nil
	case cellBinary:
		return common.Binary(text), nil
	case cellTime:
		var t time.Time
		err := t.UnmarshalBinary(text)
		return t, err
	case cellJSON:
		return common.DecodeJSONValue(text)
	}
	return nil, fmt.Errorf("unknown cell kind %d", kind)
}
