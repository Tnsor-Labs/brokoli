package engine

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// LineageNode represents a data asset or processing step in the lineage graph.
type LineageNode struct {
	ID         string           `json:"id"`
	Type       string           `json:"type"` // file, table, api, processing
	Name       string           `json:"name"`
	SubType    string           `json:"sub_type,omitempty"`    // for processing: transform, join, code, quality_check, sql_generate
	PipelineID string           `json:"pipeline_id,omitempty"` // which pipeline owns this (processing nodes only)
	Pipeline   string           `json:"pipeline,omitempty"`    // pipeline name (processing nodes only)
	Metadata   *LineageMetadata `json:"metadata,omitempty"`
	// Builds are the dbt models that built a table, and the last run that each
	// did so in, the newest first.
	Builds []LineageBuild `json:"builds,omitempty"`
	// ColumnsOpaque means this node cannot say which of its output
	// columns came from which input, so no column edges are drawn
	// through it (ADR-039).
	//
	// It is a statement, not a gap. A code node runs arbitrary user code
	// and nothing available to this engine can trace a column through
	// it; saying so is the correct answer, and it is rendered as one.
	// Node-level lineage through the same node stays complete.
	ColumnsOpaque bool `json:"columns_opaque,omitempty"`
	// OpaqueReason is why, in terms a reader of the graph can act on.
	OpaqueReason string `json:"opaque_reason,omitempty"`
}

// LineageBuild is what built a table, and when it last did.
type LineageBuild struct {
	Model      string    `json:"model"` // dbt's unique id, as "model.shop.orders"
	PipelineID string    `json:"pipeline_id"`
	Pipeline   string    `json:"pipeline"`
	RunID      string    `json:"run_id"`
	BuiltAt    time.Time `json:"built_at"`
}

// LineageMetadata is the latest observed metadata for a dataset or processing
// step. It is deliberately observation-shaped: absent metadata means the
// system has not profiled that node, not that the dataset has no schema.
type LineageMetadata struct {
	Namespace   string          `json:"namespace,omitempty"`
	Dataset     string          `json:"dataset,omitempty"`
	RowCount    int             `json:"row_count,omitempty"`
	ColumnCount int             `json:"column_count,omitempty"`
	Columns     []LineageColumn `json:"columns,omitempty"`
	ObservedAt  *time.Time      `json:"observed_at,omitempty"`
}

type LineageColumn struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
	// NullPct and UniquePct are meaningfully zero (a column with no nulls,
	// or no duplicate values, is real profiling data, not "unprofiled") —
	// no omitempty, unlike the sibling string/slice fields where empty
	// really does mean absent.
	NullPct   float64 `json:"null_pct"`
	UniquePct float64 `json:"unique_pct"`
	MinVal    string  `json:"min_val,omitempty"`
	MaxVal    string  `json:"max_val,omitempty"`
}

// LineageProfile is the profile payload persisted by NodeProfileStore for a
// pipeline node. RunID/ObservedAt are optional because older stores expose
// only the latest profile JSON, not its source run identity.
type LineageProfile struct {
	Profile    *DataProfile
	Schema     *SchemaSnapshot
	RunID      string
	ObservedAt *time.Time
	// Provenance is this node's execution record from the same run as the
	// profile, when the store keeps one (ADR-039). It is what can promote a
	// declared column edge to attested.
	Provenance *models.NodeProvenance
	// Recent are the last records of a dbt step, the newest first. Which
	// tables it builds is only known from what it built.
	Recent []models.NodeProvenance
}

// LineageEdge represents data flow between nodes through a pipeline.
type LineageEdge struct {
	From       string `json:"from"`
	To         string `json:"to"`
	PipelineID string `json:"pipeline_id"`
	Pipeline   string `json:"pipeline"`
}

// LineageGraph is the full cross-pipeline data flow graph.
type LineageGraph struct {
	Nodes       []LineageNode       `json:"nodes"`
	Edges       []LineageEdge       `json:"edges"`
	ColumnEdges []LineageColumnEdge `json:"column_edges,omitempty"`
}

type LineageColumnEdge struct {
	From       string `json:"from"`
	FromColumn string `json:"from_column"`
	To         string `json:"to"`
	ToColumn   string `json:"to_column"`
	// Evidence is how this edge was established (ADR-039). It replaces a
	// Confidence float that was 0.7 on every edge ever produced, which
	// carried no information while reading as a calibrated probability.
	//
	// A consumer that wants only facts filters to "declared" and
	// "attested".
	Evidence EvidenceLevel `json:"evidence"`
	// MappingReason states the derivation in the pipeline's own terms:
	// "renamed from qty", "price * qty", "join key: id matched against
	// customer_id". It used to be the constant string "observed column
	// name match".
	MappingReason string `json:"mapping_reason"`
}

// BuildLineageGraph scans all pipelines and constructs a lineage graph
// by walking actual DAG edges inside each pipeline.
func BuildLineageGraph(pipelines []models.Pipeline) *LineageGraph {
	return buildLineageGraph(pipelines, nil)
}

// BuildLineageGraphWithProfiles adds observed schema/statistics and
// evidence-backed column mappings to the topology graph.
func BuildLineageGraphWithProfiles(pipelines []models.Pipeline, profiles map[string]LineageProfile) *LineageGraph {
	return buildLineageGraph(pipelines, profiles)
}

func buildLineageGraph(pipelines []models.Pipeline, profiles map[string]LineageProfile) *LineageGraph {
	g := &lineageBuilder{
		profiles: profiles,
		nodes:    make(map[string]LineageNode),
		edges:    make(map[LineageEdge]bool),
		columns:  make(map[lineageColumns]LineageColumnEdge),
	}
	for i := range pipelines {
		g.add(&pipelines[i])
	}
	return g.graph()
}

// lineageBuilder collects the graph of several pipelines. An asset that more
// than one of them reads or writes is one node.
type lineageBuilder struct {
	profiles map[string]LineageProfile
	nodes    map[string]LineageNode
	edges    map[LineageEdge]bool
	columns  map[lineageColumns]LineageColumnEdge
}

// lineageColumns is what one column edge connects.
type lineageColumns struct{ from, fromColumn, to, toColumn string }

// lineagePipeline is a pipeline as the graph needs it.
type lineagePipeline struct {
	*models.Pipeline
	// resolved are the pipeline's nodes by ID, with variables resolved: two
	// pipelines that name one file through different variables share an asset.
	resolved map[string]models.Node
	// incoming are the edges that lead to a node, by its ID.
	incoming map[string][]models.Edge
	// ids are the IDs that the nodes have in the graph. A node that names no
	// asset, such as a source_file without a path, has none.
	ids map[string]string
}

func resolveForLineage(p *models.Pipeline) *lineagePipeline {
	vars := NewVariableContext(p.Params, "lineage", time.Now())
	lp := &lineagePipeline{Pipeline: p, resolved: make(map[string]models.Node, len(p.Nodes)),
		incoming: make(map[string][]models.Edge, len(p.Nodes)), ids: make(map[string]string, len(p.Nodes))}
	for _, n := range p.Nodes {
		n.Config = vars.ResolveConfig(n.Config)
		lp.resolved[n.ID] = n
	}
	for _, e := range p.Edges {
		lp.incoming[e.To] = append(lp.incoming[e.To], e)
	}
	return lp
}

func (g *lineageBuilder) add(pipeline *models.Pipeline) {
	p := resolveForLineage(pipeline)
	for _, n := range p.Nodes {
		if id := g.addNode(p, p.resolved[n.ID]); id != "" {
			p.ids[n.ID] = id
		}
	}
	for _, e := range p.Edges {
		from, to := p.ids[e.From], p.ids[e.To]
		if from != "" && to != "" {
			g.edges[LineageEdge{From: from, To: to, PipelineID: p.ID, Pipeline: p.Name}] = true
		}
	}
	for _, n := range p.Nodes {
		if p.ids[n.ID] != "" {
			g.addColumns(p, n.ID)
		}
	}
}

// addNode adds the asset that a source or sink names, or the step that any
// other node is, and returns its ID.
func (g *lineageBuilder) addNode(p *lineagePipeline, n models.Node) string {
	node, _, external := p.asset(n)
	if !external {
		node = LineageNode{ID: "proc:" + p.ID + ":" + n.ID, Type: "processing", Name: cmp.Or(n.Name, string(n.Type)),
			SubType: string(n.Type), PipelineID: p.ID, Pipeline: p.Name}
	}
	if node.ID == "" {
		return ""
	}
	g.keep(node)
	if n.Type == models.NodeTypeSQLGenerate { // its output is a table as well
		if table, _ := n.Config["table"].(string); table != "" {
			g.keep(tableAsset(table))
		}
	}
	if profile, ok := g.profiles[profileKey(p.ID, n.ID)]; ok {
		g.attachProfile(node.ID, profile)
		g.addBuilds(p, node.ID, profile.Recent)
	}
	return node.ID
}

// addBuilds adds the tables that a dbt step built, each with the last run that
// built it.
func (g *lineageBuilder) addBuilds(p *lineagePipeline, step string, recent []models.NodeProvenance) {
	seen := make(map[models.BuiltRelation]bool)
	for _, record := range recent {
		for _, relation := range record.Relations {
			if seen[relation] {
				continue
			}
			seen[relation] = true
			table := tableAsset(relation.Name)
			g.keep(table)
			table = g.nodes[table.ID]
			table.Builds = append(table.Builds, LineageBuild{Model: relation.Model, PipelineID: p.ID, Pipeline: p.Name,
				RunID: record.RunID, BuiltAt: record.RecordedAt})
			g.nodes[table.ID] = table
			g.edges[LineageEdge{From: step, To: table.ID, PipelineID: p.ID, Pipeline: p.Name}] = true
		}
	}
}

// keep adds a node, unless an earlier pipeline brought it: what is known of an
// asset by then stays.
func (g *lineageBuilder) keep(node LineageNode) {
	if _, known := g.nodes[node.ID]; !known {
		g.nodes[node.ID] = node
	}
}

// addColumns adds the column edges into a node, from what its type declares
// (ADR-039).
//
// Per node rather than per edge, because the declaration is a property of the
// node: a join's output depends on both its inputs together, and asking one
// edge at a time cannot express that.
func (g *lineageBuilder) addColumns(p *lineagePipeline, nodeID string) {
	to := p.ids[nodeID]
	req := ColumnLineageRequest{Node: p.resolved[nodeID]}
	// Two inputs can be two outputs of one step, so an input goes by the
	// outputKey of its step's ID. The columns of a step that names its outputs
	// are known by both names.
	prefixes := make(map[string]string)
	for _, e := range p.incoming[nodeID] {
		if id := p.ids[e.From]; id != "" {
			port, _ := edgePorts(e)
			input := outputKey(id, port)
			if namedOutputs(p.resolved[e.From]) != nil {
				prefixes[input] = port + "."
			}
			req.Inputs = append(req.Inputs, NodeInput{Node: input, Columns: observedColumns(g.profiles, p.ID, e.From, port)})
		}
	}
	decl := ColumnLineageFor(req)
	if decl.Opaque {
		// The node says it cannot trace columns, and the graph says so too
		// rather than leaving a reader to wonder why a node has no column
		// edges. No edges are drawn through it: a plausible claim about a
		// black box is worse than no claim.
		node := g.nodes[to]
		node.ColumnsOpaque, node.OpaqueReason = true, decl.Reason
		g.nodes[to] = node
		return
	}
	// The run the profile came from stored this node's single input and its
	// output with the same digest: the bytes did not change, so an identity
	// edge from that input is proven, not only declared.
	attestedFrom, attestedRun := unchangedInput(g.profiles, p.ID, nodeID, p.ids)
	for _, d := range decl.Derivations {
		for _, src := range d.From {
			from, _ := splitOutputKey(src.Node)
			edge := LineageColumnEdge{From: from, FromColumn: prefixes[src.Node] + src.Column, To: to, ToColumn: d.Output,
				Evidence: d.Evidence, MappingReason: d.Rule}
			if attestedFrom != "" && src.Node == attestedFrom && src.Column == d.Output {
				edge.Evidence = EvidenceAttested
				edge.MappingReason = d.Rule + "; run " + attestedRun + " stored identical bytes in and out"
			}
			g.columns[lineageColumns{edge.From, edge.FromColumn, to, d.Output}] = edge
		}
	}
}

// graph is what was collected, in an order that depends on nothing else.
func (g *lineageBuilder) graph() *LineageGraph {
	out := &LineageGraph{Nodes: make([]LineageNode, 0, len(g.nodes)), Edges: make([]LineageEdge, 0, len(g.edges))}
	for _, id := range slices.Sorted(maps.Keys(g.nodes)) {
		slices.SortFunc(g.nodes[id].Builds, func(a, b LineageBuild) int {
			return cmp.Or(b.BuiltAt.Compare(a.BuiltAt), cmp.Compare(a.PipelineID, b.PipelineID), cmp.Compare(a.Model, b.Model))
		})
		out.Nodes = append(out.Nodes, g.nodes[id])
	}
	out.Edges = slices.AppendSeq(out.Edges, maps.Keys(g.edges))
	slices.SortFunc(out.Edges, func(a, b LineageEdge) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(a.PipelineID, b.PipelineID))
	})
	out.ColumnEdges = slices.SortedFunc(maps.Values(g.columns), func(a, b LineageColumnEdge) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.FromColumn, b.FromColumn),
			cmp.Compare(a.To, b.To), cmp.Compare(a.ToColumn, b.ToColumn))
	})
	return out
}

func profileKey(pipelineID, nodeID string) string { return pipelineID + ":" + nodeID }

// ProfileKey is the key profiles are looked up by, exported so a caller
// assembling profiles uses this one definition rather than rebuilding or
// parsing the format.
func ProfileKey(pipelineID, nodeID string) string { return profileKey(pipelineID, nodeID) }

// attachProfile adds what a run observed of a node. A shared asset (e.g. a file
// two pipelines both write to) can carry a profile from each pipeline; it keeps
// whichever was actually observed most recently. Column count says nothing about
// recency: an older, wider schema must not beat a genuinely newer, narrower one.
func (g *lineageBuilder) attachProfile(id string, profile LineageProfile) {
	if profile.Profile == nil {
		return
	}
	node, metadata := g.nodes[id], metadataFromProfile(id, profile)
	if node.Metadata == nil || node.Metadata.ObservedAt == nil ||
		(metadata.ObservedAt != nil && metadata.ObservedAt.After(*node.Metadata.ObservedAt)) {
		node.Metadata = metadata
		g.nodes[id] = node
	}
}

func metadataFromProfile(datasetID string, profile LineageProfile) *LineageMetadata {
	metadata := &LineageMetadata{Dataset: datasetID, ObservedAt: profile.ObservedAt}
	if profile.Profile == nil {
		return metadata
	}
	metadata.RowCount = profile.Profile.RowCount
	metadata.ColumnCount = profile.Profile.ColumnCount
	metadata.Columns = make([]LineageColumn, 0, len(profile.Profile.Columns))
	for _, column := range profile.Profile.Columns {
		metadata.Columns = append(metadata.Columns, LineageColumn{
			Name: column.Name, Type: column.Type, NullPct: column.NullPct,
			UniquePct: column.UniquePct, MinVal: column.MinVal, MaxVal: column.MaxVal,
		})
	}
	return metadata
}

// observedColumns returns the column names last observed on an output of a
// node, or nothing when the pipeline has never run.
//
// A source's columns are not in the pipeline definition: a CSV's header
// is a fact about the file, not about the DAG. So the declared mapping
// rule comes from the node type and the column names come from the last
// execution. A pipeline that has never run still has a lineage graph;
// it just has no column edges to draw yet, which is the honest answer
// rather than a guess at what the file might contain.
func observedColumns(profiles map[string]LineageProfile, pipelineID, nodeID, port string) []string {
	profile, ok := profiles[profileKey(pipelineID, nodeID)]
	if !ok || profile.Profile == nil {
		return nil
	}
	out := make([]string, 0, len(profile.Profile.Columns))
	for _, c := range profile.Profile.Columns {
		switch c.Output {
		case "":
			out = append(out, c.Name)
		case port:
			out = append(out, strings.TrimPrefix(c.Name, port+"."))
		}
	}
	return out
}

// unchangedInput reports a node's input, by the outputKey of its lineage ID, when the run
// its profile came from proves the node changed nothing: exactly one
// input, and that input and the output both stored with the same digest.
//
// One input only. With two, an output matching one of them says nothing
// about what happened to the other. And a digest on both sides, never an
// empty one on each: an absent digest means the dataset was not stored,
// which proves nothing, and "" == "" must not read as "identical".
func unchangedInput(profiles map[string]LineageProfile, pipelineID, nodeID string, lineageID map[string]string) (inputLID, runID string) {
	prof, ok := profiles[profileKey(pipelineID, nodeID)]
	if !ok || prof.Provenance == nil {
		return "", ""
	}
	rec := prof.Provenance
	if rec.Output == nil || len(rec.Inputs) != 1 {
		return "", ""
	}
	in := rec.Inputs[0]
	if in.Digest == "" || rec.Output.Digest == "" || in.Digest != rec.Output.Digest {
		return "", ""
	}
	return outputKey(lineageID[in.Node], cmp.Or(in.Port, defaultOutputPort)), rec.RunID
}

// --- Asset extraction helpers ---

// asset is the external asset that a source or sink reads or writes. external is
// false for the other nodes: what a step reads and writes stays inside the run.
// The asset has no ID when the node does not name one, such as a source_file
// without a path.
func (p *lineagePipeline) asset(n models.Node) (node LineageNode, input, external bool) {
	switch n.Type {
	case models.NodeTypeSourceFile:
		return fileAsset(n.Config), true, true
	case models.NodeTypeSourceAPI:
		return apiAsset(n.Config), true, true
	case models.NodeTypeSourceDB:
		query, _ := n.Config["query"].(string)
		return tableAsset(extractTableFromQuery(query)), true, true
	case models.NodeTypeSinkFile:
		return fileAsset(n.Config), false, true
	case models.NodeTypeSinkDB:
		return tableAsset(p.sinkTable(n)), false, true
	}
	return LineageNode{}, false, false
}

func fileAsset(config map[string]any) LineageNode {
	path, _ := config["path"].(string)
	if path == "" {
		return LineageNode{}
	}
	id := "file:" + path
	// A remote file is a different asset from a local file with the same
	// path (ADR-040), so it is named by its connection as well.
	if connID, _ := config["conn_id"].(string); strings.TrimSpace(connID) != "" {
		id = remoteFileAssetID(strings.TrimSpace(connID), path)
	}
	// Use the filename as display name
	return LineageNode{ID: id, Type: "file", Name: path[strings.LastIndex(path, "/")+1:]}
}

func apiAsset(config map[string]any) LineageNode {
	url, _ := config["url"].(string)
	if url == "" {
		return LineageNode{}
	}
	// Truncate to just the host for display
	name := url
	if scheme, rest, ok := strings.Cut(url, "://"); ok && strings.HasPrefix(scheme, "http") {
		if host, _, ok := strings.Cut(rest, "/"); ok {
			name = scheme + "://" + host + "/..."
		}
	}
	return LineageNode{ID: "api:" + url, Type: "api", Name: name}
}

func tableAsset(table string) LineageNode {
	return LineageNode{ID: "table:" + table, Type: "table", Name: table}
}

// sinkTable is the table that a sink_db writes: the one that a sql_generate
// before it is for, else its own, else the database of its URI.
func (p *lineagePipeline) sinkTable(sink models.Node) string {
	if table := p.upstreamTable(sink.ID); table != "" {
		return table
	}
	if table, _ := sink.Config["table"].(string); table != "" {
		return table
	}
	uri, _ := sink.Config["uri"].(string)
	return extractDBName(uri)
}

// upstreamTable walks backward from a node to the nearest sql_generate that
// names a table.
func (p *lineagePipeline) upstreamTable(nodeID string) string {
	seen := map[string]bool{nodeID: true}
	for queue := []string{nodeID}; len(queue) > 0; queue = queue[1:] {
		for _, e := range p.incoming[queue[0]] {
			from := e.From
			if seen[from] {
				continue
			}
			seen[from] = true
			if n := p.resolved[from]; n.Type == models.NodeTypeSQLGenerate {
				if table, _ := n.Config["table"].(string); table != "" {
					return table
				}
			}
			queue = append(queue, from)
		}
	}
	return ""
}

// extractDBName pulls a database name from a connection URI.
func extractDBName(uri string) string {
	if uri == "" {
		return unknownDatabase
	}
	// Handle postgres://user:pass@host:port/dbname
	if idx := strings.LastIndex(uri, "/"); idx >= 0 {
		name := uri[idx+1:]
		// Strip query params
		if qi := strings.Index(name, "?"); qi >= 0 {
			name = name[:qi]
		}
		if name != "" {
			return name
		}
	}
	return unknownDatabase
}

// What stands for a dataset whose name could not be read.
const (
	unknownTable    = "unknown_table"
	unknownDatabase = "unknown_db"
)

// tableAfter finds the first name after FROM or JOIN, looking into a subquery
// for it.
var tableAfter = regexp.MustCompile(`(?i)\b(?:from|join)\s+([^\s;,()]+)`)

// extractTableFromQuery does basic extraction of table name from SQL.
func extractTableFromQuery(query string) string {
	if m := tableAfter.FindStringSubmatch(query); m != nil {
		return m[1]
	}
	return unknownTable
}
