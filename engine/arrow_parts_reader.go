package engine

import (
	"bufio"
	"fmt"
	"io"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// arrowPartsReader reads artifact.FormatArrowParts. The parts need no marks
// between them: an Arrow stream says where it ends, and starts with a byte that
// no line of JSON starts with.
type arrowPartsReader struct {
	src       *bufio.Reader
	columns   []string
	keptBytes bool
	reuseRows bool
	first     int
	pick      func(*arrow.Schema) []bool

	arrow *ArrowBatchReader // the part being read, or
	rest  *NDJSONBatchReader
}

func newArrowPartsReader(r io.Reader, ref *artifact.DatasetRef) *arrowPartsReader {
	return &arrowPartsReader{
		src:       bufio.NewReaderSize(r, encodeBufferSize),
		columns:   ref.Columns,
		keptBytes: ref.Format == artifact.FormatArrowPartsBytes,
	}
}

func (p *arrowPartsReader) Columns() []string { return p.columns }

// ReuseRows is ArrowBatchReader.ReuseRows.
func (p *arrowPartsReader) ReuseRows() { p.reuseRows = true }

// FirstRows is ArrowBatchReader.FirstRows.
func (p *arrowPartsReader) FirstRows(n int) { p.first = n }

// PickCells implements columnarReader.
func (p *arrowPartsReader) PickCells(pick func(*arrow.Schema) []bool) { p.pick = pick }

// Record implements columnarReader.
func (p *arrowPartsReader) Record() arrow.RecordBatch {
	if p.arrow == nil {
		return nil
	}
	return p.arrow.Record()
}

// Next implements DatasetBatchReader.
func (p *arrowPartsReader) Next() (*common.DataSet, error) {
	for {
		switch {
		case p.rest != nil:
			return p.rest.Next()
		case p.arrow != nil:
			batch, err := p.arrow.Next()
			if err != io.EOF {
				return batch, err
			}
		}
		if err := p.nextPart(); err != nil {
			return nil, err
		}
	}
}

// nextPart opens the part that follows, or returns io.EOF after the last one.
func (p *arrowPartsReader) nextPart() error {
	first, err := p.src.Peek(1)
	if err != nil {
		return err // with io.EOF once the store has checked all of it
	}
	p.Release()
	if first[0] == '{' {
		p.rest = NewNDJSONBatchReader(p.src, p.columns, 0)
		p.rest.keptBytes = p.keptBytes
		if p.first > 0 {
			p.rest.FirstRows(p.first)
		}
		return nil
	}
	part, err := NewArrowBatchReader(p.src, p.columns)
	if err != nil {
		return err
	}
	part.src = nil
	part.reuseRows, part.first = p.reuseRows, p.first
	if p.pick != nil {
		part.PickCells(p.pick)
	}
	p.arrow = part
	return nil
}

// WriteNDJSON writes all rows as lines of JSON, before any call of Next.
func (p *arrowPartsReader) WriteNDJSON(w io.Writer) error {
	for {
		if err := p.nextPart(); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if p.rest != nil {
			_, err := io.Copy(w, p.src)
			return err
		}
		if err := p.arrow.WriteNDJSON(w); err != nil {
			return fmt.Errorf("arrow part: %w", err)
		}
	}
}

// Release frees the buffers of the part being read.
func (p *arrowPartsReader) Release() {
	if p.arrow != nil {
		p.arrow.Release()
		p.arrow = nil
	}
}
