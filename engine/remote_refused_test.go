package engine

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// refusingQueue is a queue that knows its workers, and that none of them can
// run the job.
type refusingQueue struct {
	fakeInstanceJobQueue
	refused []extensions.RunJob
}

func (q *refusingQueue) Enqueue(job extensions.RunJob) error {
	q.refused = append(q.refused, job)
	return errors.New("no connected worker has " + strings.Join(job.RequiredCapabilities, ", "))
}

// A job that no worker can run must not wait until its time is up: the queue
// may refuse it, and the step then fails at once with the queue's reason.
func TestAJobThatTheQueueRefusesFailsTheStepAtOnce(t *testing.T) {
	for _, step := range []struct {
		name, nodeID, instance, reason string
		pipeline                       func(*testing.T, *store.SQLiteStore) *models.Pipeline
	}{
		{"task", "task", "", "no connected worker has task-runtime-v1, task-runtime-v1:python", func(t *testing.T, s *store.SQLiteStore) *models.Pipeline {
			return taskRemoteDispatchPipeline("refused-task", seedRemoteTaskBundle(t, s, "def run():\n    return 1\n"))
		}},
		{"item of a mapped node", "parse", "idx:0", "no connected worker has", func(t *testing.T, _ *store.SQLiteStore) *models.Pipeline {
			p := remoteDispatchTestPipeline("refused-item")
			p.Nodes[0].Config["path"] = writeCSV(t, t.TempDir(), "files.csv", "path\na.csv\n")
			return p
		}},
	} {
		t.Run(step.name, func(t *testing.T) {
			s := newExpansionTestStore(t, "refused").(*store.SQLiteStore)
			pipeline := step.pipeline(t, s)
			if err := s.CreatePipeline(pipeline); err != nil {
				t.Fatal(err)
			}
			queue := &refusingQueue{}
			eng := drainEngineOnCleanup(t, NewEngine(s))
			eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(t.TempDir(), "artifacts"))
			eng.InstanceJobQueue = queue

			started := time.Now()
			run, err := eng.RunPipeline(pipeline.ID)
			if err == nil || !strings.Contains(err.Error(), step.reason) {
				t.Fatalf("the run ended with %v, want the queue's reason %q", err, step.reason)
			}
			if took := time.Since(started); took > 30*time.Second {
				t.Errorf("the run took %s to fail", took)
			}
			if len(queue.refused) != 1 {
				t.Errorf("the job was offered %d times, want once", len(queue.refused))
			}
			attempt, err := s.GetExecutionAttempt(run.ID, step.nodeID, step.instance, 0)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.Status != models.AttemptStatusFailed || !strings.Contains(attempt.Error, step.reason) {
				t.Errorf("the attempt is %s with %q", attempt.Status, attempt.Error)
			}
		})
	}
}
