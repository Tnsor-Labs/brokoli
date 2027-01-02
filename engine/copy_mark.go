package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// nodeWatermarkStore keeps how far a node has read its source, between runs.
type nodeWatermarkStore interface {
	GetNodeWatermark(pipelineID, nodeID string) (string, bool, error)
	SetNodeWatermark(pipelineID, nodeID, value string) error
}

// copyMark is how far a migrate node has copied its source: the highest value
// of its cursor column, or its position in the change log.
//
// It is true of one copy only. A node that is pointed at another table, reads
// forward on another column or writes to another destination starts a new one,
// and would leave rows out without an error if it went on from the old mark.
// So what the mark is a mark of is kept beside it. A destination table that is
// gone starts a new one too: what was copied went with it.
type copyMark struct {
	store              nodeWatermarkStore
	pipelineID, nodeID string
	copies             string      // what the node copies now
	noted              bool        // the store knows that
	tableGone          func() bool // the destination table is not there, and the node would create it
}

// Why a copy starts from the beginning.
const (
	copyIsNew     = "this is the first run"
	copyChanged   = "the source, the way to find new rows or the destination has changed since the last run"
	copyTableGone = "the destination table is not there any more"
)

// copyMark is the mark of a node, or nil where none can be kept.
func (r *Runner) copyMark(ctx context.Context, node models.Node, destURI, dialect string) *copyMark {
	store, ok := r.store.(nodeWatermarkStore)
	if !ok || r.run == nil {
		return nil
	}
	// As the pipeline says it: a table with the date of the run in its name is
	// the same setting every day.
	config := node.Config
	if r.pipe != nil {
		if written := nodeWithID(r.pipe.Nodes, node.ID); written != nil {
			config = written.Config
		}
	}
	return &copyMark{
		store: store, pipelineID: r.run.PipelineID, nodeID: node.ID, copies: whatIsCopied(config),
		tableGone: func() bool {
			if !boolConfig(node.Config["create_table"]) {
				return false // the write fails and says so
			}
			_, _, there := destTableColumns(ctx, destURI, getDialect(dialect), getStr(node.Config, "dest_table"))
			return !there
		},
	}
}

// read returns the mark to go on from, or why there is none and the copy starts
// from the beginning.
func (m *copyMark) read() (mark, anew string, err error) {
	mark, found, err := m.store.GetNodeWatermark(m.pipelineID, m.nodeID)
	if err != nil {
		return "", "", err
	}
	if !found || mark == "" {
		return "", copyIsNew, nil
	}
	of, known, err := m.store.GetNodeWatermark(m.pipelineID, m.subject())
	switch {
	case err != nil:
		return "", "", err
	case known && of != m.copies:
		return "", copyChanged, nil
	case m.tableGone():
		return "", copyTableGone, nil
	}
	m.noted = known
	// A version that did not note it has kept this mark.
	return mark, "", m.note()
}

// advance stores the mark after what it stands for has been written.
func (m *copyMark) advance(mark string) error {
	// The mark first. Stopped in between, the next run finds a mark that is not
	// of its copy and reads everything, which writes the same rows again. The
	// other way around it would go on from a mark of another copy.
	if err := m.store.SetNodeWatermark(m.pipelineID, m.nodeID, mark); err != nil {
		return err
	}
	return m.note()
}

func (m *copyMark) note() error {
	if m.noted {
		return nil
	}
	if err := m.store.SetNodeWatermark(m.pipelineID, m.subject(), m.copies); err != nil {
		return fmt.Errorf("note what the mark is of: %w", err)
	}
	m.noted = true
	return nil
}

// subject is the key of what the mark is of. It is an entry of its own, so an
// older version that runs beside this one reads the mark as it always did.
func (m *copyMark) subject() string { return m.nodeID + "@copies" }

// whatIsCopied identifies the copy that a node makes: where it reads, how it
// finds what is new, and where it writes. It is a digest, because a query can
// be long and can hold what should not be repeated in another table.
func whatIsCopied(config map[string]any) string {
	how := "cursor " + getStr(config, "cursor_column")
	if boolConfig(config["cdc"]) {
		how = "change log"
	}
	at := func(side string) string {
		if id := getStr(config, side+"_conn_id"); id != "" {
			return id
		}
		return withoutUser(getStr(config, side+"_uri"))
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		how, at("source"), getStr(config, "source_table"), getStr(config, "source_query"), at("dest"), getStr(config, "dest_table"),
	}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// withoutUser is the address without who signs in: a new password does not
// make it another database.
func withoutUser(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	u.User = nil
	return u.String()
}

// nodeWithID finds a node of a pipeline, also inside groups.
func nodeWithID(nodes []models.Node, id string) *models.Node {
	for i := range nodes {
		if nodes[i].ID == id {
			return &nodes[i]
		}
		if inside := nodeWithID(nodes[i].Nodes, id); inside != nil {
			return inside
		}
	}
	return nil
}
