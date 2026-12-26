package engine

import (
	"fmt"
	"io"

	"github.com/Tnsor-Labs/brokoli/models"
)

// S3 and Azure take a file in parts, and only so many of them, so the size of
// a part is what limits the size of a file. The parts of one file are all of
// one size, since Cloudflare R2 requires that, and the size of the file is not
// known when the first is sent. A file larger than the default allows needs
// part_size_mb on the node.
const (
	defaultPartSize = 16 << 20
	// partsInFlight are uploaded at once. Each is held in memory, and on S3
	// so is the next one.
	partsInFlight = 3

	minPartSizeMB = 5 // the smallest that S3 takes
	maxPartSizeMB = 1024
)

// The most parts that a file may have.
var (
	maxS3Parts    int64 = 10_000
	maxAzureParts int64 = 50_000
)

// uploadPartSize is the size of a part in bytes, as set on the node or the
// default.
func uploadPartSize(node models.Node) (int64, error) {
	value := node.Config["part_size_mb"]
	if value == nil || value == "" {
		return defaultPartSize, nil
	}
	mb, err := positiveWholeNumber(value)
	if err != nil || mb < minPartSizeMB || mb > maxPartSizeMB {
		return 0, fmt.Errorf("part_size_mb is %v; it must be a whole number from %d to %d", value, minPartSizeMB, maxPartSizeMB)
	}
	return mb << 20, nil
}

// inParts passes on what fits in the parts that a store takes, and then fails
// with what to do about it.
func inParts(body io.Reader, partSize, maxParts int64) io.Reader {
	return &partsReader{body: body, partSize: partSize, maxParts: maxParts}
}

type partsReader struct {
	body               io.Reader
	partSize, maxParts int64
	read               int64
}

func (r *partsReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.read += int64(n)
	if r.read > r.partSize*r.maxParts {
		return 0, fmt.Errorf("the file is larger than the %d parts of %d MiB that the store accepts; set part_size_mb on the node to more than %d",
			r.maxParts, r.partSize>>20, r.partSize>>20)
	}
	return n, err
}
