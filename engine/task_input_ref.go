package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/datacap"
)

// Reference-based input for remotely dispatched task nodes (ADR-033
// sections 6 and 8).
//
// A task's input used to travel inside the work order, which is fine for
// a modest dataset and wrong for a large one -- so anything over
// maxInlineTaskInputRows was refused outright, naming the cap. That
// refusal was honest but it left the pipeline with no way forward.
//
// Now a dataset over the cap is written to the blob store once and the
// order carries a content digest plus a read capability for it. The
// claimant can do nothing with that pair except present it back to the
// control plane, which is what ADR-033 section 6 means by "references
// are opaque control-plane-issued capabilities, never locations".

// inputCapabilityTTL bounds how long a worker may fetch its input for.
//
// Longer than a typical dispatch-to-start delay and far shorter than
// datacap.MaxTTL: nothing revokes a bearer token mid-flight, so a grant
// that outlives the attempt it belongs to is a grant that outlives its
// reason to exist.
const inputCapabilityTTL = 30 * time.Minute

// controlPlaneURL is where a claimant presents its capabilities.
//
// BROKOLI_SERVER_URL is the existing convention for "this server, as
// something else on the network reaches it" (see pkg/fetchers and
// pkg/netguard, which both already read it). Reusing it means an
// operator who has configured it once does not configure it again.
func controlPlaneURL() string {
	if base := os.Getenv("BROKOLI_SERVER_URL"); base != "" {
		return base
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	return "http://127.0.0.1:" + port
}

// spillTaskInput stores a task's input in the form that a harness reads, and
// returns the digest of its content. The worker checks the rows against the
// task's contract.
//
// A task that takes a table gets the file that a task on this server would,
// and format names it. It is "" for NDJSON.
func spillTaskInput(ctx context.Context, blobs artifact.Store, runID string, input *taskInput, as string) (digest, format string, err error) {
	if as == inputAsTable {
		digest, format, err = spillTaskTable(ctx, blobs, runID, input)
		if err != nil || format != "" {
			return digest, format, err
		}
	}
	pr, pw := io.Pipe()
	go func() {
		_, err := input.encode(ctx, pw, nil)
		_ = pw.CloseWithError(err)
	}()
	ref, err := blobs.Put(ctx, runID, pr, artifact.PutOptions{
		MediaType: "application/x-ndjson",
	})
	_ = pr.Close() // ends the encoder if the store stopped early
	if err != nil {
		return "", "", fmt.Errorf("store task input: %w", err)
	}
	return ref.Checksum, "", nil
}

// spillTaskTable is spillTaskInput for a table. It stores nothing, and returns
// no format, when some rows have no Arrow type.
func spillTaskTable(ctx context.Context, blobs artifact.Store, runID string, input *taskInput) (digest, format string, err error) {
	f, err := os.CreateTemp("", "brokoli_in_*.arrow")
	if err != nil {
		return "", "", fmt.Errorf("store task input: %w", err)
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	format, err = input.writeTable(ctx, f, func() *rowContract { return nil })
	if err != nil || format == "" {
		return "", "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", "", fmt.Errorf("store task input: %w", err)
	}
	ref, err := blobs.Put(ctx, runID, f, artifact.PutOptions{MediaType: artifact.MediaTypeArrowIPC})
	if err != nil {
		return "", "", fmt.Errorf("store task input: %w", err)
	}
	return ref.Checksum, format, nil
}

// issueInputCapability mints the read grant for one staged input.
//
// Bound to this attempt's fencing generation like every other
// capability, so a superseded attempt's grant stops working the moment a
// retry claims the attempt -- the same property that stops it writing.
func issueInputCapability(issuer *datacap.Issuer, orgID, runID, nodeID string, attempt int, fencingGeneration int64, digest string) (string, error) {
	return issuer.Issue(datacap.Capability{
		OrgID:             orgID,
		RunID:             runID,
		NodeID:            nodeID,
		Attempt:           attempt,
		FencingGeneration: fencingGeneration,
		Direction:         datacap.DirectionRead,
		Namespace:         runID,
		ObjectID:          digest,
		Checksum:          digest,
		NotAfter:          time.Now().Add(inputCapabilityTTL),
	})
}

// errTaskInputTooLargeToInline says the dataset cannot ride inside a
// work order. A distinct error rather than a message, so the dispatcher
// can act on it instead of only reporting it.
var errTaskInputTooLargeToInline = errors.New("task input is too large to inline")

// inputReference is what a work order says of an input that is stored for it.
type inputReference struct {
	digest, format, capability, planeURL string
}

// stageTaskInputByReference spills a task's input and mints the read
// capability for it.
//
// Every prerequisite is required, and each missing one is named. This
// path exists to replace a hard refusal, so falling back silently -- to
// a truncated input, or to no input at all -- would turn a clear failure
// into a wrong answer, which is strictly worse than the refusal it
// replaced.
func (r *Runner) stageTaskInputByReference(ctx context.Context, node models.Node, input *taskInput, attempt int, fencingGeneration int64) (*inputReference, error) {
	// The SHARED store, not taskBlobStore(). These bytes are read by a
	// different pod, and the per-pod store answers writes happily and
	// then 404s the reader three hops later, after a capability has been
	// minted and a work order dispatched (#572, ADR-038).
	blobs := r.taskSharedBlobStore()
	if blobs == nil {
		return nil, fmt.Errorf(
			"task node %q has %d input rows, over the %d-row inline cap, so it must be staged where the worker "+
				"can fetch it, and this deployment has no shared blob store configured "+
				"(set BROKOLI_BLOB_S3_BUCKET and its credentials, or keep inputs under the cap)",
			node.ID, input.count, maxInlineTaskInputRows)
	}
	issuer := r.dataCapIssuer
	if issuer == nil {
		return nil, fmt.Errorf(
			"task node %q needs reference-based input (%d rows, over the %d-row cap) but this server issues no data capabilities",
			node.ID, input.count, maxInlineTaskInputRows)
	}

	as, err := taskInputAs(node.Config)
	if err != nil {
		return nil, fmt.Errorf("task node %q: %w", node.ID, err)
	}
	digest, format, err := spillTaskInput(ctx, blobs, r.run.ID, input, as)
	if err != nil {
		return nil, fmt.Errorf("task node %q: %w", node.ID, err)
	}
	token, err := issueInputCapability(issuer, r.orgID, r.run.ID, node.ID, attempt, fencingGeneration, digest)
	if err != nil {
		return nil, fmt.Errorf("task node %q: issue input capability: %w", node.ID, err)
	}
	return &inputReference{digest: digest, format: format, capability: token, planeURL: controlPlaneURL()}, nil
}

// inputByReference is the input that the dispatcher stored for a worker. The
// worker reads it with the capability that came with it.
//
// The CapabilityStore verifies the content against the digest, so a truncated
// or substituted response is an error at its end, before the task has started.
func inputByReference(wo *extensions.InstanceWorkOrder, runID, nodeID string) (*taskInput, error) {
	if wo.InputCapability == "" || wo.ControlPlaneURL == "" {
		return nil, fmt.Errorf(
			"work order names input %s by reference but carries no %s to fetch it with",
			wo.InputRef, map[bool]string{true: "control plane URL", false: "capability"}[wo.ControlPlaneURL == ""])
	}
	store := &artifact.CapabilityStore{
		BaseURL:      wo.ControlPlaneURL,
		AuthHeader:   workerAuthHeader(),
		RunID:        runID,
		NodeID:       nodeID,
		Attempt:      wo.CapabilityAttempt,
		Capabilities: map[string]string{wo.InputRef: wo.InputCapability},
	}
	if wo.InputFormat != "" {
		return inputInStore(&nodeOutputs{blobs: store}, &artifact.DatasetRef{
			ArtifactRef: artifact.ArtifactRef{Checksum: wo.InputRef},
			Format:      wo.InputFormat, Columns: wo.InputColumns, RowCount: maxInlineTaskInputRows + 1,
		}), nil
	}
	return &taskInput{columns: wo.InputColumns, count: maxInlineTaskInputRows + 1, rows: func(ctx context.Context) iter.Seq2[common.DataRow, error] {
		return func(yield func(common.DataRow, error) bool) {
			rc, err := store.Open(ctx, &artifact.ArtifactRef{Checksum: wo.InputRef})
			if err != nil {
				yield(nil, fmt.Errorf("fetch %s: %w", wo.InputRef, err))
				return
			}
			defer rc.Close()
			for row, err := range readNDJSONRows(rc) {
				if err != nil {
					err = fmt.Errorf("decode %s: %w", wo.InputRef, err)
				}
				if !yield(row, err) {
					return
				}
			}
		}
	}}, nil
}
