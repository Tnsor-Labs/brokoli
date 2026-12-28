package engine

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// PutDataset streams ds into a blob and returns the reference to it, for
// ReadDataset to read.
//
// Arrow when the dataset is exactly representable as typed columns,
// NDJSON otherwise. The choice is per dataset and recorded on the ref,
// so a reader never has to guess, and a dataset that cannot round-trip
// through Arrow keeps the encoding that can, and the log says why once
// per cause (see arrowSchemaFor for what disqualifies one).
//
// Worth the branch because the read side is where datasets are paid
// for: a spilled dataset is written once and may be read many times,
// and Arrow decodes 6-8x faster with a quarter of the allocations.
func PutDataset(ctx context.Context, blobs artifact.Store, namespace string, ds *common.DataSet) (*artifact.DatasetRef, error) {
	return putDataset(ctx, blobs, namespace, ds, "")
}

// putDataset is PutDataset with the format to store ds in, when the caller
// has a reason to want one (see nodeOutputs.PutPreferring).
func putDataset(ctx context.Context, blobs artifact.Store, namespace string, ds *common.DataSet, preferred string) (*artifact.DatasetRef, error) {
	format := artifact.FormatNDJSON
	mediaType := artifact.MediaTypeNDJSON
	encode := func(w io.Writer) error {
		marked, err := encodeNDJSON(w, ds)
		if marked {
			format = artifact.FormatNDJSONBytes
		}
		return err
	}
	if preferred != artifact.FormatNDJSON {
		if schema, reason := arrowSchemaFor(ds); schema != nil {
			format = artifact.FormatArrowIPC
			mediaType = artifact.MediaTypeArrowIPC
			encode = func(w io.Writer) error { return EncodeArrowIPC(w, ds) }
		} else {
			announceArrowFallback(reason)
		}
	}

	ref, err := putBlob(ctx, blobs, namespace, mediaType, encode)
	if err != nil {
		return nil, err
	}

	// Recorded because NDJSON rows do not preserve the order of columns.
	cols, rowCount := []string{}, 0
	if ds != nil {
		if ds.Columns != nil {
			cols = ds.Columns
		}
		rowCount = len(ds.Rows)
	}
	return &artifact.DatasetRef{
		ArtifactRef: *ref,
		Format:      format,
		Columns:     cols,
		RowCount:    int64(rowCount),
	}, nil
}

// putBlob stores what encode writes. The two run side by side, so nothing holds
// the encoded form, and encode is done when putBlob returns. A failed encode is
// a failed Put and not a blob that was cut.
func putBlob(ctx context.Context, blobs artifact.Store, namespace, mediaType string, encode func(io.Writer) error) (*artifact.ArtifactRef, error) {
	pr, pw := io.Pipe()
	encoded := make(chan error, 1)
	go func() {
		err := encode(pw)
		pw.CloseWithError(err) // nil is the end
		encoded <- err
	}()
	ref, err := blobs.Put(ctx, namespace, pr, artifact.PutOptions{MediaType: mediaType})
	_ = pr.CloseWithError(err) // ends encode, had the store stopped early
	if encodeErr := <-encoded; encodeErr != nil && err != nil && !errors.Is(encodeErr, err) {
		return nil, encodeErr // the cause, without what the store says about it
	}
	return ref, err
}

// ReadDataset reads the whole dataset that ref names, in whichever format it
// was stored.
func ReadDataset(ctx context.Context, blobs artifact.Store, ref *artifact.DatasetRef) (*common.DataSet, error) {
	rc, err := blobs.Open(ctx, &ref.ArtifactRef)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	ds, err := decodeDatasetRef(rc, ref)
	if err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	return ds, nil
}

// decodeDatasetRef is ReadDataset for a blob that is already open.
func decodeDatasetRef(r io.Reader, ref *artifact.DatasetRef) (*common.DataSet, error) {
	batches, err := newDatasetReader(r, ref)
	if err != nil {
		return nil, err
	}
	switch batches := batches.(type) {
	case *NDJSONBatchReader:
		return batches.all()
	case *ArrowBatchReader:
		defer batches.Release()
	case *arrowPartsReader:
		defer batches.Release()
	}
	out := &common.DataSet{Columns: batches.Columns()}
	for {
		batch, err := batches.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out.Rows = append(out.Rows, batch.Rows...)
	}
}

// OpenBatches opens a batch reader over a reference previously returned by
// GetRef, using the ref's own recorded column order. Caller closes the
// returned closer when done (also on error paths — the reader holds an
// open blob).
func (o *nodeOutputs) OpenBatches(ref *artifact.DatasetRef) (DatasetBatchReader, io.Closer, error) {
	rc, err := o.blobs.Open(context.Background(), &ref.ArtifactRef)
	if err != nil {
		return nil, nil, err
	}
	batches, err := newDatasetReader(rc, ref)
	if err != nil {
		_ = rc.Close()
		return nil, nil, err
	}
	return batches, rc, nil
}

// newDatasetReader is the one place that knows the formats.
//
// The ref names its own, and it must never be assumed: an Arrow blob read as
// NDJSON is not an error, it is a dataset without rows. A ref without a
// format is NDJSON, as every ref was before Arrow.
func newDatasetReader(r io.Reader, ref *artifact.DatasetRef) (DatasetBatchReader, error) {
	switch ref.Format {
	case artifact.FormatArrowIPC:
		return NewArrowBatchReader(r, ref.Columns)
	case artifact.FormatArrowParts, artifact.FormatArrowPartsBytes:
		return newArrowPartsReader(r, ref), nil
	case artifact.FormatNDJSON, "":
		return NewNDJSONBatchReader(r, ref.Columns, 0), nil
	case artifact.FormatNDJSONBytes:
		return newKeptBytesReader(r, ref.Columns), nil
	default:
		return nil, errUnknownFormat(ref)
	}
}

func errUnknownFormat(ref *artifact.DatasetRef) error {
	return fmt.Errorf("dataset ref declares format %q, which this server cannot read (supported: %s, %s, %s, %s, %s)",
		ref.Format, artifact.FormatNDJSON, artifact.FormatNDJSONBytes, artifact.FormatArrowIPC,
		artifact.FormatArrowParts, artifact.FormatArrowPartsBytes)
}
