package models

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// DecodePipelineStrict decodes a pipeline payload refusing unknown
// top-level fields (ADR-014 rule 8). Forward-compatible payloads belong
// under the one open namespace, "extensions", which is persisted and
// echoed verbatim without interpretation. Before this, unknown fields
// vanished at decode — the client believed it sent them, the server never
// saw them, and nothing said so.
func DecodePipelineStrict(r io.Reader) (*Pipeline, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var p Pipeline
	if err := dec.Decode(&p); err != nil {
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
