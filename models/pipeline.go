package models

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// Pipeline represents a data processing pipeline with its nodes and edges.
type Pipeline struct {
	ID          string `json:"id"`
	IRVersion   string `json:"ir_version,omitempty"` // pipeline IR protocol version (e.g. "2.0"); empty means pre-versioned (pre-Phase-0 SDK clients)
	Name        string `json:"name"`
	Description string `json:"description"`
	Nodes       []Node `json:"nodes"`
	Edges       []Edge `json:"edges"`
	Schedule    string `json:"schedule"` // cron expression, empty for manual-only
	// Catchup opts this pipeline into per-interval catch-up (ADR-028
	// phase 2, #397): after downtime, one run per missed schedule
	// interval, oldest first, instead of the default single catch-up run
	// for the most recently missed tick.
	Catchup bool `json:"catchup,omitempty"`
	// Overlap says what a run does that is to start while another run of
	// this pipeline has not ended: OverlapSkip, OverlapWait, or start as well
	// (OverlapAllow, or empty).
	Overlap string `json:"overlap,omitempty"`
	// Draft marks a pipeline that is still being built. It skips
	// executable validation on persistence, and in exchange cannot run by
	// any route: not the scheduler, not a manual or async run, not a
	// webhook, not a backfill, and not dependency fan-out (#107).
	//
	// #106 made persistence fail-closed, which is right for anything that
	// can run, but it also meant a pipeline could not exist before it was
	// complete. Starting one from scratch was impossible, not merely
	// awkward.
	//
	// omitempty on purpose: an absent field means false means an ordinary
	// pipeline, so every existing row, export and SDK payload keeps the
	// meaning it already had.
	Draft      bool              `json:"draft,omitempty"`
	WebhookURL string            `json:"webhook_url"` // URL for event notifications
	Params     map[string]string `json:"params"`      // default parameter values, legacy/untyped (ADR-032 section 3)
	// Parameters is the ADR-032 typed pipeline parameter declaration
	// object (docs/schema/task-interface-v1.json#/$defs/pipeline_parameters).
	// Additive and optional, distinct from the legacy Params above and
	// never silently merged with it. Free-form here (like Config on Node)
	// because full BPTD typing lives in the JSON Schema and its own
	// contract tests, not as a parallel Go type system -- see
	// models/ir_schema_contract_test.go and issue #439 step 2. Consulted
	// at run trigger time (ADR-032 rollout step 4, #445/#446):
	// engine.runPipelineAsync resolves a submitted run's typed parameters
	// against this declaration via taskinterface.ResolveParameters before
	// creating any run, and the resolved snapshot persists on Run.Parameters.
	Parameters       map[string]any   `json:"parameters,omitempty"`
	Tags             []string         `json:"tags"`                        // labels for filtering/grouping
	Hooks            map[string]Hook  `json:"hooks,omitempty"`             // on_start, on_success, on_failure, on_node_failure
	ScheduleTimezone string           `json:"schedule_timezone,omitempty"` // e.g. "America/New_York", defaults to UTC
	SLADeadline      string           `json:"sla_deadline,omitempty"`      // "HH:MM" — must complete by this time daily
	SLATimezone      string           `json:"sla_timezone,omitempty"`      // e.g. "America/New_York", defaults to UTC
	DependsOn        []string         `json:"depends_on,omitempty"`        // legacy: pipeline IDs that must succeed before this runs
	DependencyRules  []DependencyRule `json:"dependency_rules,omitempty"`  // rich cross-pipeline dependency rules
	WebhookToken     string           `json:"webhook_token,omitempty"`     // token for triggering via webhook
	// MaxInstances is the run-wide budget on mapped instances across every
	// level of nesting (ADR-050 phase 2c, IR 2.3): a group mapped per table,
	// each running a group mapped per partition, multiplies, so one counter
	// for the whole run bounds the blow-up. Checked as items are discovered
	// and failing the run with the count reached, never by truncating a
	// collection. 0 (absent) means the server's default budget. omitempty so
	// every existing payload keeps its meaning.
	MaxInstances int `json:"max_instances,omitempty"`
	// Extensions is the one open namespace in an otherwise fail-closed
	// payload (ADR-014 rules 8/9): newer clients park fields this server
	// doesn't understand here, and the server persists and echoes them back
	// without interpreting them (whitespace-normalized, semantically
	// intact). Everything outside it that the
	// server doesn't recognize is a 400 at decode time.
	Extensions  map[string]json.RawMessage `json:"extensions,omitempty"`
	Enabled     bool                       `json:"enabled"`
	PipelineID  string                     `json:"pipeline_id"`            // stable slug for git-sync matching
	Source      string                     `json:"source"`                 // "ui" or "git"
	WorkspaceID string                     `json:"workspace_id,omitempty"` // workspace isolation
	OrgID       string                     `json:"org_id,omitempty"`       // tenant isolation
	CreatedAt   time.Time                  `json:"created_at"`
	UpdatedAt   time.Time                  `json:"updated_at"`
}

// The values of Pipeline.Overlap.
const (
	OverlapAllow = "allow"
	OverlapSkip  = "skip"
	OverlapWait  = "wait"
)

const (
	PipelineSourceUI  = "ui"
	PipelineSourceGit = "git"
	// PipelineSourceGenerated is a pipeline a generator made, which is
	// changed by changing the generator.
	PipelineSourceGenerated = "generated"
)

// CurrentIRVersion is the pipeline intermediate-representation protocol
// version this host emits/expects by default. Bump when the deployed
// pipeline JSON shape changes in a way the host needs to be aware of
// (e.g. Phase 0's addition of node capabilities).
const CurrentIRVersion = "2.0"

// ConditionalEdgesIRVersion is the first IR version whose edges may carry
// branch selection.
const ConditionalEdgesIRVersion = "2.1"

// TaskInterfaceIRVersion is the first IR version whose nodes/pipeline may
// carry an ADR-032 'interface'/'parameters' object
// (docs/schema/pipeline-ir-2.2.json). engine/validate.go's
// validateEdgeAssignability consults node Interface for edge assignability,
// and a pipeline's Parameters are resolved and validated at run trigger
// time (ADR-032 rollout step 4, #439/#443/#446) -- emitting either field
// requires the server to advertise the "task-interface-v1" execution
// feature (models.SupportedExecutionFeatures), not merely accept this IR
// version.
const TaskInterfaceIRVersion = "2.2"

// IRGroupsVersion is the first IR version whose nodes may be a 'group'
// with a 'map' block -- a named subgraph run once per item of an upstream
// collection, its per-item outputs combined by 'collect' (ADR-050 phase 2,
// docs/schema/pipeline-ir-2.3.json). Additive over 2.0-2.2: a 2.3 document
// keeps conditional-edge (2.1) and task-interface (2.2) semantics, which is
// why every version gate below is an ordered IRVersionAtLeast check rather
// than string equality. Emitting a group requires the server to advertise
// the "mapped-groups" execution feature (models.SupportedExecutionFeatures),
// not merely accept this IR version.
const IRGroupsVersion = "2.3"

// SupportedIRVersions lists every ir_version this host can accept in a
// deployed pipeline. Expand when introducing a new version; only remove
// an old entry when formally deprecating it.
var SupportedIRVersions = []string{"2.0", ConditionalEdgesIRVersion, TaskInterfaceIRVersion, IRGroupsVersion}

// FeatureTaskPortsV1 is ADR-032 section 12's execution feature for named
// inputs and outputs: a 'task' node may declare several of each, and an edge
// says which it connects. A server from before it connects the one result with
// the one input instead, so an SDK must not send such a pipeline to it. A
// worker advertises the same name as a capability, for the same reason.
const FeatureTaskPortsV1 = "task-ports-v1"

// FeatureGenerators is the execution feature for apply_pipelines. It is not
// in SupportedExecutionFeatures because it depends on the deployment: a
// server lists it when it saves what a generator returns wherever its runs
// execute. A worker advertises the same name as a capability when it can
// send that to its server.
const FeatureGenerators = "pipeline-generators"

// FeatureTaskTables is the execution feature for input_as: "table". A 'task'
// node, or a 'code' node with a Python script, may take its rows as one Arrow
// table instead of a list, and return one. A server from before it passes the
// list, and the code fails on it, so an SDK must not send such a node to it. A
// worker advertises the same name as a capability, for the same reason.
const FeatureTaskTables = "task-tables-v1"

// WorkerFeatures are the execution features that a worker advertises as
// capabilities. A job that needs one goes only to a worker that has said it
// has it, since one from before the feature would run the job wrong.
var WorkerFeatures = []string{FeatureGenerators, FeatureTaskTables, FeatureTaskPortsV1}

// SupportedExecutionFeatures names the pipeline semantics this host can
// actually EXECUTE, advertised at /api/capabilities (ADR-014 rule 5) so
// client preflight can gate features instead of only IR versions. The
// honesty rule for this list: a feature appears here only when a
// pipeline using it runs — not when it merely persists. dataset_map and
// dataset_filter are deliberately absent: they persist and dispatch, but
// their runtime rejects SDK-emitted configs (no function source), so a
// client that gates on this list correctly refuses to deploy them.
var SupportedExecutionFeatures = []string{
	// Conditional edge routing: true/false branches, skipped
	// propagation, convergence-after-resolution (IR 2.1, v0.10.9).
	"conditional-routing",
	// @task.expand() fan-out. Executes per item — sequentially inside
	// one node today; parallel work-unit scheduling is #90 M2/M3.
	"dynamic-expansion",
	// Multi-input union node (row concatenation).
	"union",
	// Declarative source_api pagination with persisted, resumable
	// checkpoints and per-page retry policy (config.pagination +
	// config.execution).
	"pagination-checkpoints",
	// Deferrable waits (#399): the wait node type -- file_exists, http,
	// interval_elapsed and pipeline conditions -- parks its run without a
	// slot and wakes it when the condition fires.
	"deferrable-waits",
	// ADR-028 data intervals, complete as of #397 phases 1-3: scheduled
	// runs carry [start, end) and ${interval.*} resolves in node config;
	// pipeline.catchup opts into per-interval catch-up; backfill walks
	// the schedule's own grid. Named with an underscore because the
	// accepted ADR spells it that way and the SDK gate matches exactly.
	"data_intervals",
	// ADR-029: the code-node wrapper's streaming idiom -- emit(row) /
	// begin_emit(columns), lazy re-iterable rows, generator outputs.
	// Before this was advertised, an emit() script deployed silently to
	// a server whose wrapper predated the idiom and misbehaved at run
	// time; the SDK preflight gates on this name.
	"code-streaming-emit",
	// ADR-031 task bundles: a code node whose config carries a
	// task_bundle reference executes a versioned, content-addressed
	// project artifact mounted by the worker instead of a bare script.
	// A server that does not advertise this must refuse such pipelines
	// at deploy preflight -- "deployed, then fails at run time" is the
	// exact failure mode this list exists to prevent.
	"task-bundles",
	// ADR-032 rollout step 3 (#439): a node's "interface" field and a
	// pipeline's "parameters" field (IR 2.2) are honestly usable --
	// persisted, edge-assignability-checked (engine/validate.go), and
	// (for pipeline parameters) resolved and validated at trigger time
	// via taskinterface.ResolveParameters (models/node_interfaces.go,
	// pkg/taskinterface). Named for the schema these fields conform to
	// (docs/schema/task-interface-v1.json), not a numbered ADR step,
	// because it gates SDK emission of that schema, not the step
	// number -- an SDK checks capabilities, not ADR rollout progress.
	// Distinct from FeatureTaskPortsV1, for the names of ports on edges.
	"task-interface-v1",
	// ADR-033 rollout phase 2b (#439 step 5): a 'task' IR node whose
	// config carries a task_bundle (task-bundle/v2) reference executes
	// for real, locally, through pkg/taskharness's brokoli.task-runtime/v1
	// duplex protocol and a Python reference harness -- trusted isolation
	// profile only, "scalar" output kind only. Remote/distributed
	// dispatch of task nodes is not yet built (see engine/task.go); an
	// SDK gating on this name only needs the local-execution guarantee,
	// the same scope task-bundles (v1) advertised for code nodes before
	// remote task_bundle dispatch existed either.
	"task-runtime-v1",
	"task-bundle-v2",
	// A run's resolved ADR-032 section 7 declared parameters are actually
	// DELIVERED to the task that declared them, as its own `parameters`
	// binding (issue #487). Deliberately distinct from task-interface-v1:
	// that name says only that the server understands the declaration,
	// and every server advertising it up to now validated a submitted
	// parameter, recorded it on the run row, and then ran the task with
	// its default -- a green run and a wrong answer. An SDK gating on
	// this name is asking whether the value it sends will be honoured,
	// which is a different question from whether it will be accepted.
	"task-parameters-v1",
	FeatureTaskTables,
	FeatureTaskPortsV1,
	// ADR-050 phase 1 (#967): a node's `map` block runs it once per item
	// of an upstream node, in parallel, with keys, limits and a failure
	// policy. A server from before it ignored the block and ran the node
	// once over its whole input, a green run and a wrong answer, so an
	// SDK must not send `map` to a server that does not advertise this.
	// Which node types can map is /api/capabilities' map_node_types.
	"node-map",

	// FeatureMappedGroups: this host runs a 'group' node -- a named
	// subgraph with a 'map' block, executed once per item of its upstream
	// collection, its per-item outputs combined by 'collect' (ADR-050 phase
	// 2, IR 2.3). Advertised only because the group executor actually runs;
	// accepting ir_version 2.3 alone does not imply it, exactly as 2.2
	// acceptance does not imply task-interface routing.
	"mapped-groups",

	// FeatureCall: this host runs a 'call' node -- it starts the named
	// pipeline as a child run, parks until it finishes, and outputs its
	// result (ADR-050 phase 3, #969). Advertised only because the call
	// executor actually runs, so an SDK that emits a call is refused by a
	// host that would otherwise leave the node with no handler.
	"call",

	// Pipeline.Overlap decides what a run does that would overlap another
	// one of its pipeline. An older server refuses the field.
	"run-overlap",
}

var supportedConditionExpressions = []*regexp.Regexp{
	regexp.MustCompile(`^row_count\s*(==|!=|>=|<=|>|<)\s*\d+$`),
	regexp.MustCompile(`^column_exists\(\s*"[^"]+"\s*\)$`),
	regexp.MustCompile(`^null_pct\(\s*"[^"]+"\s*\)\s*(==|!=|>=|<=|>|<)\s*(?:\d+(?:\.\d*)?|\.\d+)$`),
	regexp.MustCompile(`^(min|max)\(\s*"[^"]+"\s*\)\s*(==|!=|>=|<=|>|<)\s*(?:\d+(?:\.\d*)?|\.\d+)$`),
}

// IsConditionExpressionSupported reports whether expr belongs to the
// condition language implemented by the runtime.
func IsConditionExpressionSupported(expr string) bool {
	expr = strings.TrimSpace(expr)
	if expr == "always_true" || expr == "always_false" {
		return true
	}
	for _, pattern := range supportedConditionExpressions {
		if pattern.MatchString(expr) {
			return true
		}
	}
	return false
}

// IsIRVersionSupported returns true if the host can accept a pipeline
// carrying the given ir_version. An empty version is always accepted —
// it means the pipeline predates ir_version being introduced (old SDK
// clients or hand-written JSON), and is treated as implicitly supported
// for backward compatibility.
func IsIRVersionSupported(v string) bool {
	if v == "" {
		return true
	}
	return slices.Contains(SupportedIRVersions, v)
}

// irVersionRank maps an ir_version string to a comparable integer
// (major*1000 + minor), so versions can be ordered rather than matched by
// exact string. An empty or unparseable version ranks below 2.0, matching
// the legacy "predates ir_version" documents, which carry none of the
// versioned semantics (conditional edges, task interfaces, groups).
func irVersionRank(v string) int {
	if v == "" {
		return -1
	}
	major, minor := 0, 0
	if _, err := fmt.Sscanf(v, "%d.%d", &major, &minor); err != nil {
		return -1
	}
	return major*1000 + minor
}

// IRVersionAtLeast reports whether pipeline IR version v is at least floor,
// comparing by major.minor order. It is the correct gate for a versioned
// feature ("this behaviour exists from version X on"): a later version
// keeps every earlier version's semantics. Using string equality instead
// silently drops older semantics from a newer document -- the bug ADR-050
// phase 2 had to fix to introduce 2.3 without breaking 2.1 routing and 2.2
// interfaces.
func IRVersionAtLeast(v, floor string) bool {
	return irVersionRank(v) >= irVersionRank(floor)
}

// NodeType defines the kind of operation a node performs.
type NodeType string

const (
	NodeTypeSourceFile   NodeType = "source_file"
	NodeTypeSourceAPI    NodeType = "source_api"
	NodeTypeSourceDB     NodeType = "source_db"
	NodeTypeTransform    NodeType = "transform"
	NodeTypeProject      NodeType = "project"
	NodeTypeAggregate    NodeType = "aggregate"
	NodeTypeFilter       NodeType = "filter"
	NodeTypeQualityCheck NodeType = "quality_check"
	NodeTypeContractGate NodeType = "contract_gate"
	NodeTypeSQLGenerate  NodeType = "sql_generate"
	NodeTypeCode         NodeType = "code"
	NodeTypeJoin         NodeType = "join"
	NodeTypeSinkFile     NodeType = "sink_file"
	NodeTypeSinkDB       NodeType = "sink_db"
	NodeTypeSinkAPI      NodeType = "sink_api"
	NodeTypeMigrate      NodeType = "migrate"
	NodeTypeCondition    NodeType = "condition" // if/else branching
	// NodeTypeWait parks the run until a declarative condition fires
	// (#399): file_exists, http, interval_elapsed, or pipeline. While
	// parked the run costs no concurrency slot; one leader-gated watcher
	// babysits every parked wait.
	NodeTypeWait   NodeType = "wait"
	NodeTypeDBT    NodeType = "dbt"    // dbt run/test/build
	NodeTypeNotify NodeType = "notify" // send Slack/email/webhook notification
	NodeTypeBash   NodeType = "bash"   // trusted worker shell command

	// NodeTypeGroup is a named subgraph (its own Nodes and Edges) with one
	// input port and one output port (ADR-050 phase 2, IR 2.3). With a
	// Config["map"] block it runs its subgraph once per item of the
	// collection on its single incoming edge, and Collect names how the
	// per-item outputs become the group's one output. Requires ir_version
	// >= IRGroupsVersion and the "mapped-groups" execution feature.
	NodeTypeGroup NodeType = "group"

	// NodeTypeUnion concatenates two or more upstream datasets into one.
	// Emitted by brokoli-sdk's union(name, *refs) and
	// CollectionRef.collect(mode="union") (both compile to this same node
	// type — see brokoli-sdk pipeline.py _build_union_node).
	NodeTypeUnion NodeType = "union"
	// NodeTypeDatasetMap applies a referenced function to every row of the
	// WHOLE upstream dataset (no per-partition execution yet — see
	// engine.runPartitionTransform). Emitted by brokoli-sdk's
	// DatasetRef.map(fn).
	NodeTypeDatasetMap NodeType = "dataset_map"
	// NodeTypeDatasetFilter applies a referenced predicate to the WHOLE
	// upstream dataset (no per-partition execution yet — see
	// engine.runPartitionTransform). Emitted by brokoli-sdk's
	// DatasetRef.filter(fn).
	NodeTypeDatasetFilter NodeType = "dataset_filter"

	// NodeTypeTask is ADR-033's polyglot task node: a task-bundle/v2
	// implementation dispatched through the brokoli.task-runtime/v1
	// protocol, additive alongside NodeTypeCode's existing task-bundle/1
	// path (ADR-035 Decision 1 -- this is a new, separate node type, not
	// a replacement). Rollout phase 0 (issue #439 step 5): recognized and
	// round-trips through JSON/model parsing, but engine.ValidatePipeline
	// hard-refuses any pipeline containing one -- "recognized but not yet
	// executable" is a deliberate, named policy (ADR-033 section 18:
	// "compile-only task forms remain rejected until their payload and
	// runtime semantics are represented by this protocol"), not a gap.
	// See docs/schema/task-bundle-v2.json and docs/schema/task-runtime-v1.json.
	NodeTypeTask NodeType = "task"

	// NodeTypeCall runs another pipeline as a step (ADR-050 phase 3, #969).
	// Its Config names a pipeline (pipeline_id and either a pinned version
	// or the current one) and the parameters to pass; executing it starts a
	// child run, parks the parent until the child reaches a terminal state,
	// and outputs the child's result. Child runs are ordinary runs linked to
	// the parent (ParentRunID/ParentNodeID), so they keep their own history
	// and retries, and cancelling the parent cancels them. Requires the
	// "call" execution feature.
	NodeTypeCall NodeType = "call"

	// NodeTypeApplyPipelines creates, updates and retires pipelines to
	// match the definitions in its input, which makes the pipeline holding
	// it a generator (ADR-050 phase 4, #970). Its input has a row for each
	// pipeline: a stable `key`, and the definition in `pipeline`. Requires
	// the "pipeline-generators" execution feature.
	NodeTypeApplyPipelines NodeType = "apply_pipelines"
)

// Position represents a node's position on the visual canvas.
type Position struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Node represents a single processing step in a pipeline.
type Node struct {
	ID       string         `json:"id"`
	Type     NodeType       `json:"type"`
	Name     string         `json:"name"`
	Config   map[string]any `json:"config"`
	Position Position       `json:"position"`
	// Interface is the node's ADR-032 task interface (named ports,
	// cardinality, task-local parameters), when known
	// (docs/schema/task-interface-v1.json#/$defs/task_interface). Additive
	// and optional; absent means unknown, never a guess (ADR-032 section
	// 6). api.nodeTypeInterfaces is the reference table of already-known
	// values for built-in node types -- this field is where a real,
	// per-node value would live once something actually populates one
	// (issue #439 step 2 remainder); nothing does yet.
	Interface    map[string]any `json:"interface,omitempty"`
	Capabilities []string       `json:"capabilities,omitempty"` // e.g. ["source", "dataset-output"], ["sink"], ["compute"]; see CapabilitySource etc.

	// Nodes and Edges are the inner subgraph of a NodeTypeGroup (ADR-050
	// phase 2, IR 2.3). They are empty for every other node type. The
	// group runs this subgraph once per mapped item; the map block itself
	// stays in Config["map"] like every other mappable node, so the
	// phase-1 parser and limits apply unchanged.
	Nodes []Node `json:"nodes,omitempty"`
	Edges []Edge `json:"edges,omitempty"`
	// Collect names how a mapped group's per-item outputs become its single
	// output: CollectUnion (one dataset) or CollectNone. CollectList is
	// reserved for the nesting PR and refused until then. Empty for a
	// non-group node.
	Collect string `json:"collect,omitempty"`
}

// Collect modes for a mapped NodeTypeGroup (ADR-050 phase 2).
const (
	// CollectUnion concatenates every per-item group output into one
	// dataset -- the same combine the phase-1 single-node map applies.
	CollectUnion = "union"
	// CollectNone discards the per-item outputs; the group yields an empty
	// dataset. For a mapped group run purely for its side effects (sinks).
	CollectNone = "none"
	// CollectList makes the per-item outputs a collection a later group can
	// map over again. Reserved for the nested-mapping PR (its only consumer
	// is re-mapping), and refused at validation until then.
	CollectList = "list"
)

// Node capability tags. IR v2 pipelines (ir_version >= "2.0") declare a
// node's role explicitly via Node.Capabilities, independent of its
// concrete Type. This lets decorator-based SDK nodes (e.g. Type ==
// "code" wrapping a user function) participate in structural validation
// (source/sink detection) without the host special-casing every
// user-defined node type. Nodes with an empty Capabilities slice (old
// SDK clients, hand-written JSON) fall back to type-based inference.
const (
	CapabilitySource        = "source"
	CapabilitySink          = "sink"
	CapabilityCompute       = "compute"
	CapabilityDatasetOutput = "dataset-output"
	// CapabilityAction is a node that does something, with or without an
	// input, so a pipeline may start with it.
	CapabilityAction = "action"
	// CapabilityDynamicExpansion and CapabilityCollectionOutput are emitted
	// by brokoli-sdk's _TaskWrapper.expand() (Tnsor-Labs/brokoli#31) on the
	// `code` node it builds: ["compute", "dynamic-expansion",
	// "collection-output"]. The engine does not currently gate expansion
	// recognition on these tags (it keys off the `expansion` config block
	// itself, which is authoritative and present regardless of whether a
	// given SDK/client version also sets capabilities) — they're recorded
	// here for documentation and for any future code that wants to detect
	// expansion nodes without inspecting Config.
	CapabilityDynamicExpansion = "dynamic-expansion"
	CapabilityCollectionOutput = "collection-output"
)

// Hook defines a lifecycle callback (webhook, slack, email).
type Hook struct {
	Type    string            `json:"type"` // webhook, slack, email
	URL     string            `json:"url"`  // webhook URL or Slack webhook
	Enabled bool              `json:"enabled"`
	Extra   map[string]string `json:"extra,omitempty"` // additional config
}

// WithoutWebhookToken is a copy of p without its webhook token, for what other
// people or places may keep: whoever has the token can start runs.
func (p *Pipeline) WithoutWebhookToken() *Pipeline {
	c := *p
	c.WebhookToken = ""
	return &c
}

// Validate checks a pipeline for structural errors before persisting.
func (p *Pipeline) Validate() error {
	for _, check := range []func() error{p.checkText, p.checkTimes, p.checkDependencies, p.checkGraph} {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

func (p *Pipeline) checkText() error {
	switch {
	case !IsIRVersionSupported(p.IRVersion):
		return fmt.Errorf("unsupported pipeline IR version %q", p.IRVersion)
	case p.Name == "":
		return fmt.Errorf("pipeline name is required")
	case strings.ContainsAny(p.Name, "<>\"'&"):
		return fmt.Errorf("pipeline name contains invalid characters")
	case len(p.Name) > 255:
		return fmt.Errorf("pipeline name too long (max 255 characters)")
	case len(p.Description) > 2000:
		return fmt.Errorf("description too long (max 2000 characters)")
	}
	return taskinterface.ValidateParameters(p.Parameters)
}

func (p *Pipeline) checkTimes() error {
	if _, err := time.LoadLocation(p.ScheduleTimezone); err != nil { // "" is UTC
		return fmt.Errorf("invalid schedule timezone %q: %w", p.ScheduleTimezone, err)
	}
	if _, err := time.LoadLocation(p.SLATimezone); err != nil {
		return fmt.Errorf("invalid timezone %q: %w", p.SLATimezone, err)
	}
	if p.SLADeadline == "" {
		return nil
	}
	if _, err := time.Parse("15:04", p.SLADeadline); err != nil {
		return fmt.Errorf("invalid SLA deadline %q, expected HH:MM", p.SLADeadline)
	}
	return nil
}

func (p *Pipeline) checkDependencies() error {
	for i := range p.DependencyRules {
		if err := p.DependencyRules[i].Validate(); err != nil {
			return err
		}
		if p.DependencyRules[i].PipelineID == p.ID && p.ID != "" {
			return fmt.Errorf("dependency rule: pipeline cannot depend on itself")
		}
	}
	if p.ID != "" && slices.Contains(p.DependsOn, p.ID) {
		return fmt.Errorf("depends_on: pipeline cannot depend on itself")
	}
	return nil
}

// checkGraph checks that the edges lead from node to node, and that the
// branches of a condition are told apart.
func (p *Pipeline) checkGraph() error {
	if len(p.Nodes) > 500 {
		return fmt.Errorf("too many nodes (max 500)")
	}
	types := make(map[string]NodeType, len(p.Nodes))
	for _, n := range p.Nodes {
		if _, twice := types[n.ID]; twice {
			return fmt.Errorf("duplicate node ID: %s", n.ID)
		}
		types[n.ID] = n.Type
	}
	inputs := make(map[string]int)
	for _, e := range p.Edges {
		if _, ok := types[e.From]; !ok {
			return fmt.Errorf("edge references unknown source node: %s", e.From)
		}
		if _, ok := types[e.To]; !ok {
			return fmt.Errorf("edge references unknown target node: %s", e.To)
		}
		if err := p.checkBranch(e, types[e.From] == NodeTypeCondition); err != nil {
			return err
		}
		inputs[e.To]++
	}
	if !IRVersionAtLeast(p.IRVersion, ConditionalEdgesIRVersion) {
		return nil
	}
	for _, n := range p.Nodes {
		if n.Type != NodeTypeCondition {
			continue
		}
		if inputs[n.ID] != 1 {
			return fmt.Errorf("condition node %s must have exactly 1 input, got %d", n.ID, inputs[n.ID])
		}
		if expression, ok := n.Config["expression"].(string); !ok || !IsConditionExpressionSupported(expression) {
			return fmt.Errorf("condition node %s has an unsupported expression", n.ID)
		}
	}
	return nil
}

// checkBranch checks that an edge names a branch if it comes from a condition,
// and only then. IR versions before ConditionalEdgesIRVersion have no branches.
func (p *Pipeline) checkBranch(e Edge, fromCondition bool) error {
	branches := IRVersionAtLeast(p.IRVersion, ConditionalEdgesIRVersion)
	switch {
	case e.Condition != nil && !branches:
		return fmt.Errorf("conditional edge %s -> %s requires pipeline IR %s or later", e.From, e.To, ConditionalEdgesIRVersion)
	case e.Condition != nil && !fromCondition:
		return fmt.Errorf("conditional edge %s -> %s must originate from a condition node", e.From, e.To)
	case e.Condition == nil && fromCondition && branches:
		return fmt.Errorf("condition node edge %s -> %s requires an explicit true or false branch", e.From, e.To)
	}
	return nil
}

// EffectiveDependencies returns the normalized rules, merging legacy DependsOn strings
// (treated as default gate/succeeded rules) with explicit DependencyRules. When the same
// PipelineID appears in both, the explicit rule wins.
func (p *Pipeline) EffectiveDependencies() []DependencyRule {
	return EffectiveDependencies(p.DependencyRules, p.DependsOn)
}

// Edge represents a directed connection between two nodes.
type Edge struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Condition *bool  `json:"condition,omitempty"`

	// FromPort/ToPort name the specific output and input ports this edge
	// connects (ADR-032 section 6). Empty means "result" and "input", which
	// every step has unless it declares others.
	FromPort string `json:"from_port,omitempty"`
	ToPort   string `json:"to_port,omitempty"`
}
