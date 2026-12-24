package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"gopkg.in/yaml.v3"
)

const yamlFormatVersion = "1"

// The YAML form of a pipeline is its JSON form, written as YAML, with a
// version and without what follows. There is no list of the fields it has:
// one that is added to the model is in it.
var (
	// yamlServerFields belong to the server a pipeline is on: who it is
	// there, and the token that starts it, which is a secret.
	yamlServerFields = map[string]bool{
		"id": true, "org_id": true, "workspace_id": true, "source": true,
		"webhook_token": true, "created_at": true, "updated_at": true,
	}
	// yamlInternalConfig are the config keys that only the editor uses.
	yamlInternalConfig = map[string]bool{"_schema_hint": true}
)

// ImportPipelineYAML parses YAML bytes into a Pipeline model. A field it does
// not know is an error, as in a pipeline sent as JSON. Validates edge
// endpoints and node types, and lays out nodes that have no position.
func ImportPipelineYAML(data []byte, executors ...extensions.NodeExecutor) (*models.Pipeline, error) {
	p, err := decodePipelineYAML(data)
	if err != nil {
		return nil, err
	}
	if p.Name == "" {
		return nil, fmt.Errorf("pipeline name is required")
	}
	if len(p.Nodes) == 0 {
		return nil, fmt.Errorf("pipeline must have at least one node")
	}
	p.ID = common.NewID()
	p.CreatedAt = time.Now()
	p.UpdatedAt = p.CreatedAt

	nodeIDs := make(map[string]bool, len(p.Nodes))
	needsLayout := false
	for i := range p.Nodes {
		n := &p.Nodes[i]
		if n.ID == "" {
			return nil, fmt.Errorf("node missing id")
		}
		if nodeIDs[n.ID] {
			return nil, fmt.Errorf("duplicate node id: %s", n.ID)
		}
		nodeIDs[n.ID] = true
		if n.Type == "" {
			return nil, fmt.Errorf("node %q missing type", n.ID)
		}
		if !IsBuiltInNodeType(n.Type) && !executorCanHandle(n.Type, executors) {
			return nil, fmt.Errorf("node %q has unknown type %q", n.ID, n.Type)
		}
		if n.Config == nil {
			n.Config = make(map[string]any)
		}
		if err := validateNodeConfigImport(*n); err != nil {
			return nil, fmt.Errorf("node %q (%s): %w", n.ID, n.Name, err)
		}
		needsLayout = needsLayout || n.Position == models.Position{}
	}
	for _, e := range p.Edges {
		if !nodeIDs[e.From] {
			return nil, fmt.Errorf("edge references unknown source node: %s", e.From)
		}
		if !nodeIDs[e.To] {
			return nil, fmt.Errorf("edge references unknown target node: %s", e.To)
		}
		if e.From == e.To {
			return nil, fmt.Errorf("self-referencing edge: %s", e.From)
		}
	}
	if needsLayout {
		autoLayoutNodes(p)
	}
	return p, nil
}

func decodePipelineYAML(data []byte) (*models.Pipeline, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	asTyped(&root, reflect.TypeFor[models.Pipeline]())
	doc := map[string]any{"enabled": true}
	if err := root.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	delete(doc, "version")
	asJSON, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	return models.DecodePipelineStrict(bytes.NewReader(asJSON))
}

// asTyped gives the scalars in n the type that the field of t they are for
// has, so that a YAML author need not quote "id: 1" or "tags: [2026]", and may
// write "enabled: yes". Where t is open, as in a config, a value keeps the type
// it is written with, except that a date stays text and does not become a time.
// An alias is typed where it is defined.
func asTyped(n *yaml.Node, t reflect.Type) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch n.Kind {
	case yaml.DocumentNode:
		asTyped(n.Content[0], t)
	case yaml.SequenceNode:
		if t.Kind() == reflect.Slice {
			t = t.Elem()
		} else {
			t = anyType
		}
		for _, item := range n.Content {
			asTyped(item, t)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			if key.Kind == yaml.ScalarNode && key.ShortTag() != "!!merge" {
				key.Tag = "!!str"
			}
			asTyped(value, valueType(t, key.Value))
		}
	case yaml.ScalarNode:
		var b bool
		switch tag := n.ShortTag(); {
		case tag == "!!timestamp", t.Kind() == reflect.String && tag != "!!null":
			n.Tag = "!!str"
		case t.Kind() == reflect.Bool && n.Decode(&b) == nil:
			n.Tag, n.Value = "!!bool", strconv.FormatBool(b)
		}
	}
}

var anyType = reflect.TypeFor[any]()

// valueType is the type of the value that t has for key, in JSON.
func valueType(t reflect.Type, key string) reflect.Type {
	switch t.Kind() {
	case reflect.Map:
		return t.Elem()
	case reflect.Struct:
		for f := range t.Fields() {
			if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name == key {
				return f.Type
			}
		}
	}
	return anyType
}

// ExportPipelineYAML converts a Pipeline model to YAML bytes, without its empty
// fields.
func ExportPipelineYAML(p *models.Pipeline) ([]byte, error) {
	asJSON, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("marshal YAML: %w", err)
	}
	var doc yaml.Node // JSON is YAML, and a Node keeps its order
	if err := yaml.Unmarshal(asJSON, &doc); err != nil {
		return nil, fmt.Errorf("marshal YAML: %w", err)
	}
	if err := blockStyle(&doc); err != nil {
		return nil, fmt.Errorf("marshal YAML: %w", err)
	}
	root := doc.Content[0]
	keepFields(root, func(key string, value *yaml.Node) bool {
		if key == "enabled" {
			return value.Value == "false" // enabled is what an import assumes
		}
		return !yamlServerFields[key] && !emptyYAML(value)
	})
	tidyNodes(root)

	// The settings first, as a reader wants them; the graph is long.
	fields := []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "version"},
		{Kind: yaml.ScalarNode, Value: yamlFormatVersion, Style: yaml.DoubleQuotedStyle},
	}
	var graph []*yaml.Node
	for entry := range slices.Chunk(root.Content, 2) {
		if key := entry[0].Value; key == "nodes" || key == "edges" {
			graph = append(graph, entry...)
		} else {
			fields = append(fields, entry...)
		}
	}
	root.Content = append(fields, graph...)

	data, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, fmt.Errorf("marshal YAML: %w", err)
	}
	return data, nil
}

// tidyNodes drops the empty fields of the nodes and edges in graph, a
// pipeline or a group, and the config keys that are internal. The rest of a
// config is the author's, empty values included.
func tidyNodes(graph *yaml.Node) {
	notEmpty := func(_ string, value *yaml.Node) bool { return !emptyYAML(value) }
	for _, edge := range yamlField(graph, "edges") {
		keepFields(edge, notEmpty)
	}
	for _, node := range yamlField(graph, "nodes") {
		keepFields(node, func(key string, value *yaml.Node) bool {
			switch key {
			case "config":
				keepFields(value, func(key string, _ *yaml.Node) bool { return !yamlInternalConfig[key] })
			case "position":
				keepFields(value, func(_ string, at *yaml.Node) bool { return at.Value != "0" })
			}
			return !emptyYAML(value)
		})
		tidyNodes(node)
	}
}

// keepFields removes the entries of a mapping that keep refuses.
func keepFields(mapping *yaml.Node, keep func(key string, value *yaml.Node) bool) {
	kept := mapping.Content[:0]
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if key, value := mapping.Content[i], mapping.Content[i+1]; keep(key.Value, value) {
			kept = append(kept, key, value)
		}
	}
	mapping.Content = kept
}

// yamlField is the elements of a mapping's list.
func yamlField(mapping *yaml.Node, name string) []*yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == name {
			return mapping.Content[i+1].Content
		}
	}
	return nil
}

func emptyYAML(n *yaml.Node) bool {
	if n.Kind == yaml.ScalarNode {
		return n.Value == "" || n.ShortTag() == "!!null"
	}
	return len(n.Content) == 0
}

// blockStyle undoes the braces and quotes of JSON. Encode decides which text
// needs quotes in YAML, such as "on" or "06:00", which are not text in YAML 1.1.
func blockStyle(n *yaml.Node) error {
	if n.Style = 0; n.Kind == yaml.ScalarNode && n.ShortTag() == "!!str" {
		return n.Encode(n.Value)
	}
	for _, child := range n.Content {
		if err := blockStyle(child); err != nil {
			return err
		}
	}
	return nil
}

// validateNodeConfigImport checks required config fields per node type.
// This is a best-effort check at import time; the engine does a deeper validation at runtime.
func validateNodeConfigImport(n models.Node) error {
	cfg := n.Config
	switch n.Type {
	case models.NodeTypeSourceAPI:
		if _, ok := cfg["url"]; !ok {
			return fmt.Errorf("source_api requires 'url' in config")
		}
	case models.NodeTypeSourceFile:
		if _, ok := cfg["path"]; !ok {
			return fmt.Errorf("source_file requires 'path' in config")
		}
	case models.NodeTypeSourceDB:
		if getStr(cfg, "uri") == "" && getStr(cfg, "conn_id") == "" {
			return fmt.Errorf("source_db requires 'uri' or 'conn_id' in config")
		}
		if _, ok := cfg["query"]; !ok {
			return fmt.Errorf("source_db requires 'query' in config")
		}
	case models.NodeTypeSinkFile:
		if _, ok := cfg["path"]; !ok {
			return fmt.Errorf("sink_file requires 'path' in config")
		}
	case models.NodeTypeSinkDB:
		if getStr(cfg, "uri") == "" && getStr(cfg, "conn_id") == "" {
			return fmt.Errorf("sink_db requires 'uri' or 'conn_id' in config")
		}
	case models.NodeTypeJoin:
		if _, ok := cfg["left_key"]; !ok {
			return fmt.Errorf("join requires 'left_key' in config")
		}
		if _, ok := cfg["right_key"]; !ok {
			return fmt.Errorf("join requires 'right_key' in config")
		}
	case models.NodeTypeCondition:
		if _, ok := cfg["expression"]; !ok {
			return fmt.Errorf("condition requires 'expression' in config")
		}
	case models.NodeTypeDatasetMap:
		if msg := functionRefConfigError(cfg, "dataset_map"); msg != "" {
			return fmt.Errorf("%s", msg)
		}
	case models.NodeTypeDatasetFilter:
		if msg := functionRefConfigError(cfg, "dataset_filter"); msg != "" {
			return fmt.Errorf("%s", msg)
		}
		// NodeTypeUnion isn't checked here: its only requirement (>=2
		// incoming edges) isn't knowable from a single node's config in
		// this per-node import check — see validateEdgeSemantics in
		// engine/validate.go, which runs at deploy time with the full
		// edge list available.
	}
	return nil
}

// autoLayoutNodes assigns positions to nodes that are missing them, using a
// simple topological-level layout (layer by longest path from roots, stack
// within layers). This is server-side only — the UI has its own richer layout.
func autoLayoutNodes(p *models.Pipeline) {
	nodeIndex := make(map[string]int, len(p.Nodes))
	for i, n := range p.Nodes {
		nodeIndex[n.ID] = i
	}

	// Build incoming edge count for topological level assignment.
	incoming := make(map[string][]string, len(p.Nodes))
	for _, n := range p.Nodes {
		incoming[n.ID] = nil
	}
	for _, e := range p.Edges {
		incoming[e.To] = append(incoming[e.To], e.From)
	}

	// Longest-path level assignment.
	level := make(map[string]int, len(p.Nodes))
	visiting := make(map[string]bool)
	var assignLevel func(id string) int
	assignLevel = func(id string) int {
		if l, ok := level[id]; ok {
			return l
		}
		if visiting[id] {
			return 0
		}
		visiting[id] = true
		parents := incoming[id]
		if len(parents) == 0 {
			level[id] = 0
			return 0
		}
		maxParent := 0
		for _, pid := range parents {
			if l := assignLevel(pid); l > maxParent {
				maxParent = l
			}
		}
		level[id] = maxParent + 1
		return maxParent + 1
	}
	for _, n := range p.Nodes {
		assignLevel(n.ID)
	}

	// Group by level, assign positions.
	byLevel := make(map[int][]string)
	for _, n := range p.Nodes {
		byLevel[level[n.ID]] = append(byLevel[level[n.ID]], n.ID)
	}

	const (
		colWidth  = 280.0
		rowHeight = 100.0
		startX    = 50.0
		startY    = 50.0
	)

	for lv, ids := range byLevel {
		for row, id := range ids {
			idx := nodeIndex[id]
			if p.Nodes[idx].Position.X == 0 && p.Nodes[idx].Position.Y == 0 {
				p.Nodes[idx].Position = models.Position{
					X: startX + float64(lv)*colWidth,
					Y: startY + float64(row)*rowHeight,
				}
			}
		}
	}
}
