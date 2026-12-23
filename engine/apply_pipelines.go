package engine

// The `apply_pipelines` node makes the pipelines its input describes (ADR-050
// phase 4, #970). A pipeline holding one is a generator: its sources read
// what the generated pipelines depend on, a node of the author's own code
// turns that into definitions, and this node creates, updates and retires
// pipelines to match.
//
// The node only reads and checks its input. Saving a pipeline needs a
// person's permissions, and belongs to the server, so the changes are made by
// a PipelineApplier. A worker's sends them to its server (ServerApplier). A
// process without one refuses the node.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

const (
	// defaultMaxPipelines is how many pipelines a generator may return when
	// its node does not say, and maxMaxPipelines the most it may ask for.
	defaultMaxPipelines = 100
	maxMaxPipelines     = 1000
	// maxPipelineNodes is the most nodes a stored pipeline may have
	// (models.Pipeline.Validate).
	maxPipelineNodes = 500
	maxGeneratedKey  = 200
)

// GeneratedPipeline is one pipeline a generator returned.
type GeneratedPipeline struct {
	// Key identifies the pipeline among its generator's, from one run to
	// the next.
	Key string `json:"key"`
	// Definition is the pipeline as JSON, as the API takes it.
	Definition json.RawMessage `json:"pipeline"`
}

// ApplyPipelinesRequest is what one run of a generator asks for.
type ApplyPipelinesRequest struct {
	// Generator is the pipeline as this run executes it.
	Generator *models.Pipeline
	RunID     string
	StartedAt time.Time
	// Review proposes changes instead of making them.
	Review bool
	// MaxNodes bounds each pipeline's nodes, those inside groups included.
	MaxNodes int
	// InputFingerprint identifies what the definitions were made from, or
	// is "" when that is not known.
	InputFingerprint string
	Pipelines        []GeneratedPipeline
}

// What an apply did with one pipeline.
const (
	GeneratedCreated   = "created"
	GeneratedUpdated   = "updated"
	GeneratedUnchanged = "unchanged"
	GeneratedProposed  = "proposed" // waits as a change request
	GeneratedDeclined  = "declined" // the same change was declined before
	GeneratedRetired   = "retired"
)

// GeneratedChange says what happened to one generated pipeline.
type GeneratedChange struct {
	Key        string `json:"key"`
	PipelineID string `json:"pipeline_id"`
	Name       string `json:"name"`
	Action     string `json:"action"`
	Detail     string `json:"detail,omitempty"`
}

// PipelineApplier makes a generator's pipelines match what it returned. When
// it fails, the changes it had already made are returned beside the error.
type PipelineApplier interface {
	ApplyPipelines(ctx context.Context, req ApplyPipelinesRequest) ([]GeneratedChange, error)
}

// GeneratorLister lists the IDs of one workspace's generators.
type GeneratorLister interface {
	Generators(orgID, workspaceID string) ([]string, error)
}

type applyPipelinesConfig struct {
	review       bool
	allowEmpty   bool
	maxPipelines int
	maxNodes     int
	// runOnInputChange runs the generator when another pipeline writes one
	// of its inputs.
	runOnInputChange bool
}

func parseApplyPipelinesConfig(config map[string]any) (applyPipelinesConfig, error) {
	cfg := applyPipelinesConfig{review: true}
	switch mode := config["apply"]; mode {
	case nil, "", "review":
	case "auto":
		cfg.review = false
	default:
		return cfg, fmt.Errorf(`'apply' is %v; use "review" (a person applies each change) or "auto"`, mode)
	}
	var err error
	if cfg.allowEmpty, err = flagSetting(config, "allow_empty"); err != nil {
		return cfg, err
	}
	if cfg.runOnInputChange, err = flagSetting(config, "run_on_input_change"); err != nil {
		return cfg, err
	}
	if cfg.maxPipelines, err = countSetting(config, "max_pipelines", defaultMaxPipelines, maxMaxPipelines); err != nil {
		return cfg, err
	}
	cfg.maxNodes, err = countSetting(config, "max_nodes", maxPipelineNodes, maxPipelineNodes)
	return cfg, err
}

// flagSetting reads true or false, and false when absent.
func flagSetting(config map[string]any, key string) (bool, error) {
	switch v := config[key].(type) {
	case nil:
		return false, nil
	case bool:
		return v, nil
	default:
		return false, fmt.Errorf("'%s' is %v; use true or false", key, v)
	}
}

// countSetting reads a whole number between 1 and limit, or def when absent.
func countSetting(config map[string]any, key string, def, limit int) (int, error) {
	var n float64
	switch v := config[key].(type) {
	case nil:
		return def, nil
	case float64:
		n = v
	case int:
		n = float64(v)
	default:
		return 0, fmt.Errorf("'%s' is %v; use a number", key, v)
	}
	if n < 1 || n > float64(limit) || n != float64(int(n)) {
		return 0, fmt.Errorf("'%s' is %v; use a whole number from 1 to %d", key, n, limit)
	}
	return int(n), nil
}

// IsGenerator reports whether p makes other pipelines.
func IsGenerator(p *models.Pipeline) bool {
	return p != nil && countNodes(p.Nodes, func(n models.Node) bool { return n.Type == models.NodeTypeApplyPipelines }) > 0
}

// countNodes counts the nodes that match, those inside groups included. A
// nil match counts every node.
func countNodes(nodes []models.Node, match func(models.Node) bool) int {
	total := 0
	for _, n := range nodes {
		if match == nil || match(n) {
			total++
		}
		total += countNodes(n.Nodes, match)
	}
	return total
}

// NodeCount is the number of nodes in p, those inside groups included.
func NodeCount(p *models.Pipeline) int { return countNodes(p.Nodes, nil) }

func validateGenerator(p *models.Pipeline, ve *ValidationError) {
	if !IsGenerator(p) {
		return
	}
	var appliers []models.Node
	for _, n := range p.Nodes {
		if n.Type == models.NodeTypeApplyPipelines {
			appliers = append(appliers, n)
		}
	}
	switch len(appliers) {
	case 0:
		ve.Add("An apply_pipelines node cannot be inside a group: it applies everything its generator returns at once")
		return
	case 1:
	default:
		ve.Add("A pipeline can have one apply_pipelines node; each would retire what the other made")
	}
	for _, n := range appliers {
		cfg, err := parseApplyPipelinesConfig(n.Config)
		if err != nil {
			ve.Add(fmt.Sprintf("Node %q: %v", n.Name, err))
		} else if cfg.runOnInputChange && len(readsOf(p)) == 0 {
			ve.Add(fmt.Sprintf("Node %q: 'run_on_input_change' needs a file or a database table that this pipeline reads", n.Name))
		}
		inputs := 0
		for _, e := range p.Edges {
			if e.To == n.ID {
				inputs++
			}
		}
		if inputs != 1 {
			ve.Add(fmt.Sprintf("Node %q (apply_pipelines) must have exactly 1 input, got %d", n.Name, inputs))
		}
	}
}

// generatedPipelines reads an apply_pipelines node's input: one row for each
// pipeline, with its `key` and its definition in `pipeline`, as an object or
// as JSON text.
func generatedPipelines(input *common.DataSet, cfg applyPipelinesConfig) ([]GeneratedPipeline, error) {
	if len(input.Rows) == 0 && !cfg.allowEmpty {
		return nil, errors.New("the generator returned no pipelines, which would retire every one it has made; " +
			"set 'allow_empty' if that can be right")
	}
	if len(input.Rows) > cfg.maxPipelines {
		return nil, fmt.Errorf("the generator returned %d pipelines and 'max_pipelines' is %d; nothing was applied",
			len(input.Rows), cfg.maxPipelines)
	}
	out := make([]GeneratedPipeline, 0, len(input.Rows))
	seen := make(map[string]int, len(input.Rows))
	for i, row := range input.Rows {
		key, err := generatedKey(row["key"])
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", i+1, err)
		}
		if first, dup := seen[key]; dup {
			return nil, fmt.Errorf("rows %d and %d have the same key %q; a key names one pipeline", first, i+1, key)
		}
		seen[key] = i + 1

		var definition json.RawMessage
		switch v := row["pipeline"].(type) {
		case nil:
			return nil, fmt.Errorf("row %d (key %q) has no 'pipeline'", i+1, key)
		case string:
			definition = json.RawMessage(v)
		default:
			if definition, err = json.Marshal(v); err != nil {
				return nil, fmt.Errorf("row %d (key %q): %w", i+1, key, err)
			}
		}
		if trimmed := strings.TrimSpace(string(definition)); !strings.HasPrefix(trimmed, "{") || !json.Valid(definition) {
			return nil, fmt.Errorf("row %d (key %q): 'pipeline' must be an object, or the JSON text of one", i+1, key)
		}
		out = append(out, GeneratedPipeline{Key: key, Definition: definition})
	}
	return out, nil
}

// generatedKey reads a key: text, or a whole number such as a customer id.
func generatedKey(raw any) (string, error) {
	var key string
	switch v := raw.(type) {
	case nil:
		return "", errors.New("'key' is missing; it names the pipeline from one run to the next")
	case string:
		key = v
	case int, int64, json.Number:
		key = fmt.Sprint(v)
	case float64:
		if v != float64(int64(v)) {
			return "", fmt.Errorf("'key' is %v; use text or a whole number", v)
		}
		key = fmt.Sprint(int64(v))
	default:
		return "", fmt.Errorf("'key' is %v; use text or a whole number", v)
	}
	switch {
	case strings.TrimSpace(key) == "":
		return "", errors.New("'key' is empty; it names the pipeline from one run to the next")
	case len(key) > maxGeneratedKey:
		return "", fmt.Errorf("'key' is longer than %d bytes", maxGeneratedKey)
	case !utf8.ValidString(key) || strings.ContainsFunc(key, unicode.IsControl):
		return "", fmt.Errorf("'key' %q holds control characters", key)
	}
	return key, nil
}

func (r *Runner) runApplyPipelines(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	cfg, err := parseApplyPipelinesConfig(node.Config)
	if err != nil {
		return nil, err
	}
	if r.pipelineApplier == nil {
		return nil, errors.New("this process cannot save pipelines, so a generator cannot run here")
	}
	pipelines, err := generatedPipelines(input, cfg)
	if err != nil {
		return nil, err
	}
	req := ApplyPipelinesRequest{
		Generator: r.pipe, RunID: r.run.ID, StartedAt: time.Now().UTC(),
		Review: cfg.review, MaxNodes: cfg.maxNodes, Pipelines: pipelines,
	}
	if r.run.StartedAt != nil {
		req.StartedAt = *r.run.StartedAt
	}
	if fingerprint, ok := r.generatorInputs.Load(node.ID); ok {
		req.InputFingerprint = fingerprint.(string)
	}
	changes, err := r.pipelineApplier.ApplyPipelines(ctx, req)

	out := &common.DataSet{Columns: []string{"key", "pipeline_id", "name", "action", "detail"}, Rows: []common.DataRow{}}
	unchanged := 0
	for _, c := range changes {
		out.Rows = append(out.Rows, common.DataRow{
			"key": c.Key, "pipeline_id": c.PipelineID, "name": c.Name, "action": c.Action, "detail": c.Detail,
		})
		if c.Action == GeneratedUnchanged {
			unchanged++
			continue
		}
		line := fmt.Sprintf("%s: %s", c.Key, c.Action)
		if c.Detail != "" {
			line += " (" + c.Detail + ")"
		}
		r.log(node.ID, models.LogLevelInfo, "%s", line)
	}
	if unchanged > 0 {
		r.log(node.ID, models.LogLevelInfo, "%d pipeline(s) unchanged", unchanged)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// noteGeneratorInput records what a generator's code is about to read, when
// node is that code: the node feeding apply_pipelines. The same input giving
// different pipelines means the code is not deterministic.
//
// Nothing is recorded, and so nothing is compared, when Brokoli cannot see
// everything the code depends on: a node with no input of its own, which
// reads from outside if it reads at all, and one whose settings refer to
// variables or to the run.
func (r *Runner) noteGeneratorInput(node models.Node, inputs []*common.DataSet, ref *artifact.DatasetRef) {
	applier := ""
	for _, e := range r.pipe.Edges {
		if e.From == node.ID && r.nodeType(e.To) == models.NodeTypeApplyPipelines {
			applier = e.To
		}
	}
	if applier == "" {
		return
	}
	r.generatorInputs.Delete(applier)
	i := slices.IndexFunc(r.pipe.Nodes, func(n models.Node) bool { return n.ID == node.ID })
	if i < 0 || (len(inputs) == 0 && ref == nil) {
		return
	}
	// The settings as written: the resolved ones may hold credentials.
	config := r.pipe.Nodes[i].Config
	if r.varCtx != nil && !reflect.DeepEqual(config, resolveNodeConfig(r.varCtx, r.pipe.Nodes[i])) {
		return
	}
	sum := sha256.New()
	enc := json.NewEncoder(sum)
	parts := []any{config, r.params, r.parameters}
	if ref != nil {
		parts = append(parts, ref.Checksum)
	}
	for _, ds := range inputs {
		parts = append(parts, ds.Columns, ds.Rows)
	}
	for _, part := range parts {
		if enc.Encode(part) != nil {
			return
		}
	}
	r.generatorInputs.Store(applier, "sha256:"+hex.EncodeToString(sum.Sum(nil)))
}

func (r *Runner) nodeType(id string) models.NodeType {
	for _, n := range r.pipe.Nodes {
		if n.ID == id {
			return n.Type
		}
	}
	return ""
}
