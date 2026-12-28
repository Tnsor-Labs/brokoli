package engine

// What a task does besides returning its output decides whether it may run
// twice (ADR-033 section 14, "effects" in the bundle's manifest):
//
//   - pure: it may.
//   - idempotent_with_key: it may, and hands the key it is given to the
//     system it changes, which then does the work once.
//   - non_idempotent: it may not. Its start is recorded, and a run starts it
//     once, whether the second start would come from a retry or from a job
//     that is delivered again.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskruntime"
	"github.com/Tnsor-Labs/brokoli/store"
)

// startedOnceError is the failure of a non_idempotent task that has started,
// so its node is not tried again.
type startedOnceError struct{ err error }

func (e *startedOnceError) Error() string { return e.err.Error() }
func (e *startedOnceError) Unwrap() error { return e.err }

// errTaskAlreadyStarted refuses the second start of a non_idempotent task.
var errTaskAlreadyStarted error = &startedOnceError{errors.New(
	"the task was already started in this run, and its bundle says that it must not run twice (effects: non_idempotent); " +
		"check what it did, then resume the run from this node to run it again")}

// effectKeyEnv is the variable an idempotent_with_key task finds its key in.
const effectKeyEnv = "BROKOLI_EFFECT_IDEMPOTENCY_KEY"

// effectKey names one execution of a task within a run. It is the same in
// every attempt.
func effectKey(runID, nodeID, instanceKey string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{runID, nodeID, instanceKey}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// executionRecordKey is what the resolved execution record of a task is kept
// under: its node, or, where the record also says that the task was started,
// the item it runs for.
func executionRecordKey(manifest *taskbundlev2.Manifest, nodeID, instanceKey string) string {
	runsOnce := slices.ContainsFunc(manifest.Payloads, func(p taskbundlev2.Payload) bool {
		return p.Effects == taskbundlev2.EffectNonIdempotent
	})
	if instanceKey == "" || !runsOnce {
		return nodeID
	}
	return nodeID + "#" + instanceKey
}

// claimOnlyStart records that a non_idempotent task is about to start. The
// record can be made once, so of two workers with the same job one gets it.
func claimOnlyStart(s store.Store, runID, key string, record *taskruntime.ResolvedExecutionRecord) error {
	records, ok := s.(store.ResolvedExecutionRecordStore)
	if !ok {
		return fmt.Errorf("store %T cannot record that a task was started, so one that must not run twice (effects: non_idempotent) cannot run", s)
	}
	switch created, err := records.PutResolvedExecutionRecord(runID, key, record); {
	case errors.Is(err, store.ErrResolvedExecutionRecordConflict):
		return errTaskAlreadyStarted
	case err != nil:
		return fmt.Errorf("record the start of a task that must not run twice: %w", err)
	case !created:
		return errTaskAlreadyStarted
	}
	return nil
}

// startedOnWorker reports whether a worker has started a task that must not
// run twice. The worker's error reaches the runner as text, which does not say.
// What cannot be read counts as not started: the next attempt is refused if it
// was.
func (r *Runner) startedOnWorker(nodeID, instanceKey, digest string) bool {
	records, ok := r.store.(store.ResolvedExecutionRecordStore)
	if !ok {
		return false
	}
	bundles, ok := r.store.(store.TaskBundleV2Store)
	if !ok {
		return false
	}
	archive, err := bundles.GetTaskBundleV2(r.pipe.OrgID, digest)
	if err != nil {
		return false
	}
	manifest, err := taskbundlev2.ReadManifest(archive)
	if err != nil {
		return false
	}
	record, err := records.GetResolvedExecutionRecord(r.run.ID, executionRecordKey(manifest, nodeID, instanceKey))
	if err != nil {
		return false
	}
	payload, found := taskbundlev2.FindPayload(manifest, record.PayloadID)
	return found && payload.Effects == taskbundlev2.EffectNonIdempotent
}
