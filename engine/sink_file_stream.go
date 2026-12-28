package engine

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Writing a file sink without holding the file in memory.
//
// runSinkFile marshals the whole dataset into one []byte and hands it to
// os.WriteFile, so writing a 200k-row extract costs the dataset plus a
// second full copy of it encoded. That is what OOM-killed the worker on
// the pipeline #304 was filed for: the source had already been taught to
// stream, and the file sink pulled the entire thing back into memory to
// serialise it.
//
// The output here is byte-identical to encoding/csv and to
// json.MarshalIndent(rows, "", "  ") — asserted by test against the
// existing implementations, because a sink whose format shifts when the
// planner picks a different path is worse than a slow one.

// sinkFileFormatStreams reports whether a format can be written
// incrementally. "sql" cannot: it reads a single sql_output cell from the
// first row, which is by definition a tiny input that never arrives as a
// reference anyway.
func sinkFileFormatStreams(format string) bool {
	return format == "csv" || format == "json"
}

// encodeSinkFile writes rows pulled from next to w in format, holding one
// batch at a time, and returns the rows written. Where w leads, a local
// file or a delivery in progress, is writeFileOutput's business.
func encodeSinkFile(w io.Writer, format string, columns []string, batches DatasetBatchReader) (int64, error) {
	switch format {
	case "csv":
		return streamCSV(w, columns, batches)
	case "json":
		return streamJSONArray(w, batches.Next)
	}
	return 0, fmt.Errorf("format %q cannot be streamed", format)
}

func streamCSV(w io.Writer, columns []string, batches DatasetBatchReader) (int64, error) {
	out := bufio.NewWriterSize(w, encodeBufferSize)
	line := appendCSVHeader(nil, columns)
	if _, err := out.Write(line); err != nil {
		return 0, err
	}
	if typed, ok := batches.(*ArrowBatchReader); ok {
		rows, err := typed.WriteCSV(out, columns)
		if err != nil {
			return 0, err
		}
		return rows, out.Flush()
	}
	rows := int64(0)
	for {
		batch, err := batches.Next()
		if err == io.EOF {
			return rows, out.Flush()
		}
		if err != nil {
			return 0, err
		}
		for _, row := range batch.Rows {
			line = appendCSVRow(line[:0], row, columns)
			if _, err := out.Write(line); err != nil {
				return 0, err
			}
		}
		rows += int64(len(batch.Rows))
	}
}

// streamJSONArray reproduces json.MarshalIndent(rows, "", "  ") exactly:
// each element is marshalled with a two-space prefix so its inner fields
// land four spaces in and its closing brace two, which is what the
// whole-slice call produces.
func streamJSONArray(w io.Writer, next func() (*common.DataSet, error)) (int64, error) {
	rows := int64(0)
	for {
		batch, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
		for _, row := range batch.Rows {
			var encoded []byte
			err := common.WriteJSON(row, func(row any) (err error) {
				encoded, err = json.MarshalIndent(row, "  ", "  ")
				return err
			})
			if err != nil {
				return 0, err
			}
			if rows == 0 {
				if _, err := io.WriteString(w, "[\n  "); err != nil {
					return 0, err
				}
			} else if _, err := io.WriteString(w, ",\n  "); err != nil {
				return 0, err
			}
			if _, err := w.Write(encoded); err != nil {
				return 0, err
			}
			rows++
		}
	}
	if rows == 0 {
		// json.MarshalIndent of an empty slice, matching the buffered path.
		_, err := io.WriteString(w, "[]")
		return 0, err
	}
	_, err := io.WriteString(w, "\n]")
	return rows, err
}

// countingWriter tracks bytes written so the sink can report a size
// without having the content in hand.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// uploadWritten passes what write writes to upload, as it is written, and
// returns how many bytes that was.
//
// Either side can fail first, and the other then fails on the pipe between
// them. The error is of the one that was the cause.
func uploadWritten(write func(io.Writer) error, upload func(io.Reader) error) (int64, error) {
	reader, writer := io.Pipe()
	uploaded := make(chan error, 1)
	go func() {
		err := upload(reader)
		_ = reader.CloseWithError(err) // or the write waits for a reader forever
		uploaded <- err
	}()

	counted := &countingWriter{w: writer}
	writeErr := write(counted)
	_ = writer.CloseWithError(writeErr) // a nil error is the end of the file
	uploadErr := <-uploaded
	if writeErr != nil && (uploadErr == nil || errors.Is(uploadErr, writeErr)) {
		return 0, writeErr
	}
	if uploadErr != nil {
		return 0, uploadErr
	}
	return counted.n, nil
}
