package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// DecodePipelineStrict decodes a pipeline payload refusing unknown
// top-level fields (ADR-014 rule 8). Forward-compatible payloads belong
// under the one open namespace, "extensions", which is persisted and
// echoed verbatim without interpretation. Before this, unknown fields
// vanished at decode — the client believed it sent them, the server never
// saw them, and nothing said so.
func DecodePipelineStrict(r io.Reader) (*Pipeline, error) {
	// The first value, as a decoder reads it: whatever follows is left alone.
	var doc json.RawMessage
	var p Pipeline
	err := json.NewDecoder(r).Decode(&doc)
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(doc))
		dec.DisallowUnknownFields()
		err = dec.Decode(&p)
	}
	if err == nil {
		err = unknownNodeField(doc)
	}
	if err != nil {
		if after, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			return nil, fmt.Errorf("unknown field %s: this server's IR contract is fail-closed; put forward-compatible data under \"extensions\"", after)
		}
		if wrong, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && wrong.Field != "" {
			return nil, fmt.Errorf("field %q cannot be a %s", wrong.Field, wrong.Value)
		}
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	return &p, nil
}

// UnmarshalJSON reads a step, and keeps the large whole numbers of its config.
func (n *Node) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, (*plainNode)(n)); err != nil || !common.HasLongNumber(data) {
		return err
	}
	var exact struct {
		Config common.Settings `json:"config"`
	}
	if err := json.Unmarshal(data, &exact); err != nil {
		return err
	}
	n.Config = exact.Config
	return nil
}

// plainNode is a Node that encoding/json reads by itself.
type plainNode Node

// unknownNodeField is the error of a step with a field that Node does not have.
// A decoder does not ask its own DisallowUnknownFields of a type that reads
// itself, as Node does.
func unknownNodeField(pipeline []byte) error {
	var inner struct {
		Nodes []json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal(pipeline, &inner); err != nil {
		return err
	}
	for _, node := range inner.Nodes {
		dec := json.NewDecoder(bytes.NewReader(node))
		dec.DisallowUnknownFields()
		if err := dec.Decode(new(plainNode)); err != nil {
			return err
		}
		if err := unknownNodeField(node); err != nil { // a group has steps too
			return err
		}
	}
	return nil
}
