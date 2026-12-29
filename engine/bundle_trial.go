package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness"
)

// BundleTrial runs a task bundle by itself: without a server, a run or a
// store. Everything from the input's contract to the reading of the result is
// what a run does.
type BundleTrial struct {
	Archive []byte
	// Node is the task node, for its interface, limits and timeout.
	Node models.Node
	// Params and Parameters are the untyped and the resolved typed parameters
	// of the run, of which a pipeline has one or the other.
	Params     map[string]string
	Parameters map[string]any
	Input      *common.DataSet
	// Files keeps what the task returns as a file. Without it such a task
	// fails.
	Files    artifact.Store
	Handlers taskharness.Handlers
}

// Run extracts the bundle, runs the payload that this machine can run and
// returns its output.
func (t BundleTrial) Run(ctx context.Context) (*common.DataSet, error) {
	if t.Input != nil && len(t.Input.Rows) > 0 {
		if _, ok := portValueFromInterface(t.Node.Interface, "inputs", "input"); !ok {
			return nil, errors.New("the task's interface declares no input, so it would not see these rows")
		}
	}
	dir, err := os.MkdirTemp("", "brokoli-bundle-trial-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	manifest, err := taskbundlev2.Extract(t.Archive, dir)
	if err != nil {
		return nil, err
	}
	payload, _, err := SelectTaskPayload(manifest)
	if err != nil {
		return nil, err
	}
	attempt := &taskAttempt{
		digest:        taskbundlev2.DigestOf(t.Archive),
		manifest:      manifest,
		payload:       payload,
		bundleDir:     dir,
		config:        t.Node.Config,
		nodeInterface: t.Node.Interface,
		kwargs:        taskKwargs(t.Params, t.Parameters),
		input:         inputInMemory(t.Input),
		timeoutSec:    configTimeout(t.Node, 30),
		effectKey:     rand.Text(),
		blobs:         t.Files,
		namespace:     "trial",
		handlers:      t.Handlers,
	}
	result, err := attempt.run(ctx)
	return result.output, err
}

// SelectTaskPayload returns the payload of a bundle that a run on this machine
// would use, and the runtime it would use for it.
func SelectTaskPayload(manifest *taskbundlev2.Manifest) (*taskbundlev2.Payload, TaskRuntime, error) {
	payload, err := taskbundlev2.SelectPayload(manifest, supportedTaskRuntimes)
	if err != nil {
		return nil, TaskRuntime{}, err
	}
	rt, err := resolveTaskRuntime(payload)
	if err != nil {
		return nil, TaskRuntime{}, fmt.Errorf("payload %q: %w", payload.ID, err)
	}
	return payload, rt, nil
}
