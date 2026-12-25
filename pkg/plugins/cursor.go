package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

// ConnectorStateStore is the narrow persistence contract the manager needs
// to keep incremental-sync cursors across runs (Tnsor-Labs/brokoli#993).
// The implementation lives in package store (SQLiteStore and PostgresStore);
// the manager depends on this interface rather than importing store, so the
// plugin package stays free of a database dependency and a store-less host
// (the CLI) keeps working with StateStore left nil.
//
// state is the plugin's opaque MsgState value serialized as JSON. configHash
// fingerprints what the source was configured to read when the cursor was
// stored (ExecutionContext.CursorConfig): a read with another one ignores the
// cursor and starts from scratch, so a config change never resumes against a
// stale cursor.
type ConnectorStateStore interface {
	GetConnectorState(pipelineID, nodeID, stream string) (state, configHash string, ok bool, err error)
	// StageConnectorState keeps a cursor aside until runID succeeds. A
	// source that finished says nothing about the sinks after it: a cursor
	// that moved then would make the next run skip rows no sink received.
	StageConnectorState(runID, pipelineID, nodeID, stream, state, configHash string) error
}

// cursor is the incremental state of one stream of one source node. Its
// problems are the run log's, never the read's: without a cursor a source
// reads from the start, which is slower and still correct.
type cursor struct {
	store  ConnectorStateStore // nil when the cursor cannot be kept
	ctx    extensions.ExecutionContext
	stream string
	hashes []string // see hashes
	log    func(string)
}

// hashes are the fingerprints a cursor for ctx may be stored under: the one
// it is stored under now, and the one of all of Config, which every cursor
// had before CursorConfig.
func hashes(ctx extensions.ExecutionContext) ([]string, error) {
	all, err := configFingerprint(ctx.Config)
	if err != nil || ctx.CursorConfig == nil {
		return []string{all}, err
	}
	lasting, err := configFingerprint(ctx.CursorConfig)
	return []string{lasting, all}, err
}

func (m *Manager) cursor(ctx extensions.ExecutionContext, stream string, log func(string)) *cursor {
	c := &cursor{ctx: ctx, stream: stream, log: log}
	if m.StateStore == nil || ctx.RunID == "" || ctx.PipelineID == "" || ctx.NodeID == "" {
		return c
	}
	accepted, err := hashes(ctx)
	if err != nil {
		log(fmt.Sprintf("[warn] could not fingerprint config for stream %q (%v); reading from the start and not storing state", stream, err))
		return c
	}
	c.store, c.hashes = m.StateStore, accepted
	return c
}

// load returns the cursor of the last successful run, or nil to read from
// the start. A cursor stored under another config does not apply.
func (c *cursor) load() map[string]any {
	if c.store == nil {
		return nil
	}
	raw, hash, ok, err := c.store.GetConnectorState(c.ctx.PipelineID, c.ctx.NodeID, c.stream)
	switch {
	case err != nil:
		c.log(fmt.Sprintf("[warn] could not load incremental state for stream %q (%v); reading from the start", c.stream, err))
		return nil
	case !ok:
		return nil
	case !slices.Contains(c.hashes, hash):
		c.log(fmt.Sprintf("[info] node config changed since the last run; incremental state for stream %q is reset and this run reads from the start", c.stream))
		return nil
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		c.log(fmt.Sprintf("[warn] stored incremental state for stream %q is unreadable (%v); reading from the start", c.stream, err))
		return nil
	}
	return state
}

// stage keeps the cursor a read returned, to apply once the run succeeds.
func (c *cursor) stage(plugin string, state map[string]any) {
	if len(state) == 0 {
		return
	}
	if c.store == nil {
		// No run store (a CLI invocation) or no run to tie it to. Say so
		// rather than let it look like working incremental sync.
		c.log(fmt.Sprintf("[warn] plugin %s returned incremental state for stream %q, but this host does not persist or replay it, so the next run reads from the start (Tnsor-Labs/brokoli#993)", plugin, c.stream))
		return
	}
	raw, err := json.Marshal(state)
	if err == nil {
		err = c.store.StageConnectorState(c.ctx.RunID, c.ctx.PipelineID, c.ctx.NodeID, c.stream, string(raw), c.hashes[0])
	}
	if err != nil {
		c.log(fmt.Sprintf("[warn] could not store incremental state for stream %q (%v); the next run reads again what this one did", c.stream, err))
	}
}

// configFingerprint returns a stable hash of a node's config, used to decide
// whether a stored cursor still applies. encoding/json sorts map keys, so the
// same config always hashes the same regardless of field order.
func configFingerprint(config map[string]any) (string, error) {
	b, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
