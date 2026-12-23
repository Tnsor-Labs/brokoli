package extensions

import (
	"context"
	"errors"
)

// GeneratorResultSender takes what a generator returned from the worker that
// ran it to the server, and brings back the server's reply. Both are opaque:
// engine.ServerApplier makes the one and reads the other, and the server's
// side is api.ApplyForWorker.
//
// It wraps ErrResultRefused when the server answered and will not take the
// result, so that sending it again is no use.
type GeneratorResultSender func(ctx context.Context, runID string, result []byte) ([]byte, error)

// ErrResultRefused says the server will not take a generator's result.
var ErrResultRefused = errors.New("the server refused the result")
