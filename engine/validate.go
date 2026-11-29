package engine

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/fetchers"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundle"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
	"github.com/Tnsor-Labs/brokoli/quality/contractgate"
)

// ValidationError holds all issues found during validation.
type ValidationError struct {
	Errors []string `json:"errors"`
}

func (v *ValidationError) Error() string {
	return strings.Join(v.Errors, "; ")
}

func (v *ValidationError) Add(msg string) {
	v.Errors = append(v.Errors, msg)
}

func (v *ValidationError) HasErrors() bool {
	return len(v.Errors) > 0
}

// ValidatePipeline checks a pipeline for structural and config issues.
//
// executors is optional (variadic so existing callers compile unchanged).
// An external node type is executable only when a non-nil executor claims it
// through CanHandle. Node capabilities and NodeKindDeclarer affect structural
// validation only; they do not authorize execution.
func ValidatePipeline(p *models.Pipeline, executors ...extensions.NodeExecutor) *ValidationError {
	ve := &ValidationError{}

	if p.Name == "" {
		ve.Add("Pipeline name is required")
	}

	// A schedule that cannot be parsed used to save cleanly and then fail
	// silently at registration: no run, no error, nothing in the editor to
	// say why (#552). The scheduler's own parser decides, so this can
	// never reject something that would have worked.
	if p.Schedule != "" {
		if _, err := scheduleFor(p.Schedule, p.ScheduleTimezone); err != nil {
			ve.Add(fmt.Sprintf("Invalid schedule %q: %v", p.Schedule, err))
		}
	}

	if !models.IsIRVersionSupported(p.IRVersion) {
		ve.Add(fmt.Sprintf("Unsupported pipeline IR version %q (supported: %s)", p.IRVersion, strings.Join(models.SupportedIRVersions, ", ")))
	}

	// The run-wide instance budget (ADR-050 phase 2c), if declared, must be
	// positive and within the server's ceiling.
	if p.MaxInstances != 0 {
		if p.MaxInstances < 0 {
			ve.Add(fmt.Sprintf("max_instances is %d; it must be a positive number of instances", p.MaxInstances))
		} else if err := currentMapLimits().runInstanceCeilingError("pipeline", p.MaxInstances); err != nil {
			ve.Add(err.Error())
		}
	}

	if len(p.Nodes) == 0 {
		ve.Add("Pipeline must have at least one node")
		return ve
	}

	// Check for duplicate node IDs
	nodeIDs := make(map[string]bool)
	nodeTypes := make(map[string]models.NodeType)
	for _, n := range p.Nodes {
		if n.ID == "" {
			ve.Add(fmt.Sprintf("Node %q has empty ID", n.Name))
		} else {
			if nodeIDs[n.ID] {
				ve.Add(fmt.Sprintf("Duplicate node ID: %s", n.ID))
			}
			nodeIDs[n.ID] = true
			nodeTypes[n.ID] = n.Type
		}
		// ADR-033 rollout phase 2b (#439 step 5): a 'task' node has a real
		// local execution path now (Runner.runTask), gated on its own
		// task_bundle config being well-formed -- the same "re-verify at
		// validate time, not just at run time" discipline the code-node
		// task_bundle check below already uses. Remote/distributed
		// dispatch of task nodes remains unbuilt (a later phase; see
		// engine/task.go's doc comment), but that is a dispatch-routing
		// concern, not something this structural check gates on.
		if n.Type == models.NodeTypeTask {
			if _, err := taskBundleV2Reference(n.Config); err != nil {
				ve.Add(fmt.Sprintf("Node %q (%s): %s", n.Name, n.ID, err))
			}
		} else if !IsBuiltInNodeType(n.Type) && !executorCanHandle(n.Type, executors) {
			ve.Add(fmt.Sprintf("Node %q (%s) has unsupported type %q", n.Name, n.ID, n.Type))
		}
	}

	// Check edges reference valid nodes
	for _, e := range p.Edges {
		if !nodeIDs[e.From] {
			ve.Add(fmt.Sprintf("Edge references unknown source node: %s", e.From))
		}
		if !nodeIDs[e.To] {
			ve.Add(fmt.Sprintf("Edge references unknown target node: %s", e.To))
		}
		if e.From == e.To {
			ve.Add(fmt.Sprintf("Self-loop on node: %s", e.From))
		}
		// ADR-032 section 12: port-aware edges additionally require the
		// "task-ports-v1" execution feature, which this host does not
		// advertise because port routing is not implemented. Refusing is
		// the fail-closed behaviour that capability negotiation is for:
		// accepting the pipeline would silently route the default
		// result -> input edge instead of the ports the author named,
		// which is the wrong data rather than a missing feature.
		if e.FromPort != "" || e.ToPort != "" {
			ve.Add(fmt.Sprintf(
				"Edge %s -> %s names ports (%s -> %s), which this server cannot route: it does not advertise the %q execution feature. Remove the port names to use the conventional single result/input connection",
				e.From, e.To, portOrDefault(e.FromPort, "result"), portOrDefault(e.ToPort, "input"), models.FeatureTaskPortsV1))
		}
		if e.Condition != nil {
			if !models.IRVersionAtLeast(p.IRVersion, models.ConditionalEdgesIRVersion) {
				ve.Add(fmt.Sprintf("Conditional edge %s -> %s requires pipeline IR %s or later", e.From, e.To, models.ConditionalEdgesIRVersion))
			}
			if nodeTypes[e.From] != models.NodeTypeCondition {
				ve.Add(fmt.Sprintf("Conditional edge %s -> %s must originate from a condition node", e.From, e.To))
			}
		}
		if models.IRVersionAtLeast(p.IRVersion, models.ConditionalEdgesIRVersion) && nodeTypes[e.From] == models.NodeTypeCondition && e.Condition == nil {
			ve.Add(fmt.Sprintf("Condition node edge %s -> %s requires an explicit true or false branch", e.From, e.To))
		}
	}

	// Check semantic connection rules
	validateEdgeSemantics(p.IRVersion, p.Nodes, p.Edges, ve, executors)

	// Check for cycles
	if _, err := topoSort(p.Nodes, p.Edges); err != nil {
		ve.Add("Pipeline contains a cycle")
	}

	// Check at least one source node (dbt, migrate, and task also produce/handle data without pipeline inputs)
	hasSource := false
	for _, n := range p.Nodes {
		if nodeIsSourceCapable(n, executors) {
			hasSource = true
			break
		}
	}
	if !hasSource {
		ve.Add("Pipeline must have at least one source node (source_file, source_api, source_db, dbt, migrate, or task)")
	}

	// Check disconnected nodes
	connected := make(map[string]bool)
	for _, e := range p.Edges {
		connected[e.From] = true
		connected[e.To] = true
	}
	if len(p.Nodes) > 1 {
		for _, n := range p.Nodes {
			if n.Type == models.NodeTypeMigrate {
				continue // migrate is intentionally standalone with no edges
			}
			if !connected[n.ID] {
				ve.Add(fmt.Sprintf("Node %q (%s) is disconnected", n.Name, n.ID))
			}
		}
	}

	// Check required config per node type
	for _, n := range p.Nodes {
		if err := nodeTypeDisabledError(n.Type); err != nil {
			ve.Add(fmt.Sprintf("Node %q: %v", n.Name, err))
		}
		validateNodeConfig(n, ve)
		if n.Type == models.NodeTypeGroup {
			// A group's 'map'/'collect'/subgraph is a 2.3 construct; a
			// pipeline carrying one must declare at least that version, the
			// same way a conditional edge must declare at least 2.1.
			if !models.IRVersionAtLeast(p.IRVersion, models.IRGroupsVersion) {
				ve.Add(fmt.Sprintf("Node %q is a group, which requires pipeline IR %s or later", n.Name, models.IRGroupsVersion))
			}
			for _, msg := range mappedGroupErrors(n) {
				ve.Add(msg)
			}
		}
	}
	validateDeclaredJoinSchemas(p, ve)

	return ve
}

// IsBuiltInNodeType reports whether the in-process runner implements nodeType.
// Keep this list aligned with Runner.runNodeLogic, including condition's
// control-plane dispatch before the built-in switch.
func IsBuiltInNodeType(nodeType models.NodeType) bool {
	switch nodeType {
	case models.NodeTypeSourceFile, models.NodeTypeSourceAPI, models.NodeTypeSourceDB,
		models.NodeTypeTransform, models.NodeTypeProject, models.NodeTypeAggregate, models.NodeTypeFilter, models.NodeTypeQualityCheck, models.NodeTypeContractGate, models.NodeTypeSQLGenerate,
		models.NodeTypeCode, models.NodeTypeTask, models.NodeTypeJoin, models.NodeTypeSinkFile,
		models.NodeTypeSinkDB, models.NodeTypeSinkAPI, models.NodeTypeMigrate,
		models.NodeTypeCondition, models.NodeTypeDBT, models.NodeTypeNotify, models.NodeTypeBash,
		models.NodeTypeUnion, models.NodeTypeDatasetMap, models.NodeTypeDatasetFilter,
		models.NodeTypeWait, models.NodeTypeGroup, models.NodeTypeCall:
		return true
	}
	return false
}

func executorCanHandle(nodeType models.NodeType, executors []extensions.NodeExecutor) bool {
	for _, exec := range executors {
		if exec != nil && exec.CanHandle(string(nodeType)) {
			return true
		}
	}
	return false
}

func validateEdgeSemantics(irVersion string, nodes []models.Node, edges []models.Edge, ve *ValidationError, executors []extensions.NodeExecutor) {
	nodesByID := make(map[string]models.Node, len(nodes))
	for _, n := range nodes {
		nodesByID[n.ID] = n
	}

	inputDegree := make(map[string]int)

	for _, e := range edges {
		fromNode := nodesByID[e.From]
		toNode := nodesByID[e.To]

		switch fromNode.Type {
		case models.NodeTypeSinkFile, models.NodeTypeSinkDB, models.NodeTypeSinkAPI,
			models.NodeTypeNotify, models.NodeTypeMigrate:
			ve.Add(fmt.Sprintf("Invalid connection: node %q (type %s) cannot have outgoing edges", e.From, fromNode.Type))
		}

		if nodeIsSourceCapable(toNode, executors) && !mapOverEdge(toNode, e.From) {
			ve.Add(fmt.Sprintf("Invalid connection: node %q (type %s) cannot receive incoming edges", e.To, toNode.Type))
		}

		validateEdgeAssignability(fromNode, toNode, ve)

		inputDegree[e.To]++
	}

	for _, n := range nodes {
		switch n.Type {
		case models.NodeTypeCondition:
			if models.IRVersionAtLeast(irVersion, models.ConditionalEdgesIRVersion) {
				if count := inputDegree[n.ID]; count != 1 {
					ve.Add(fmt.Sprintf("Node %q (condition) must have exactly 1 input, got %d", n.Name, count))
				}
				expression, ok := n.Config["expression"].(string)
				if !ok || !models.IsConditionExpressionSupported(expression) {
					ve.Add(fmt.Sprintf("Node %q (condition) has an unsupported expression", n.Name))
				}
			}
		case models.NodeTypeJoin:
			count := inputDegree[n.ID]
			if count != 2 {
				ve.Add(fmt.Sprintf("Node %q (join) must have exactly 2 inputs, got %d", n.Name, count))
			}
		case models.NodeTypeProject, models.NodeTypeAggregate, models.NodeTypeFilter, models.NodeTypeContractGate:
			if count := inputDegree[n.ID]; count != 1 {
				ve.Add(fmt.Sprintf("Node %q (%s) must have exactly 1 input, got %d", n.Name, n.Type, count))
			}
		case models.NodeTypeUnion:
			// Matches brokoli-sdk's own union()/collect() requirement
			// (_build_union_node: "union()/collect() requires at least
			// one upstream ref") plus the semantic requirement that
			// union of fewer than 2 inputs isn't a union at all — fail
			// loudly at deploy time instead of the previous silent
			// pass-through of whatever single input happened to exist.
			//
			// Exception (#31): exactly 1 incoming edge is allowed when
			// that sole upstream node is a dynamic-expansion `code` node
			// (carries an `expansion` config block). This is the exact
			// compiled shape of `CollectionRef.collect(mode="union")` on
			// a `.expand()` node — brokoli-sdk's _build_union_node always
			// emits one edge per ref, and .expand() only ever produces
			// one CollectionRef — so a single edge here is a legitimate
			// "identity union" this issue introduces, not a gap in this
			// check. See runUnion (engine/node_handlers.go) for the
			// matching runtime pass-through.
			count := inputDegree[n.ID]
			if count < 2 && !(count == 1 && unionFedBySingleExpansion(n.ID, edges, nodesByID)) {
				ve.Add(fmt.Sprintf("Node %q (union) requires at least 2 incoming edges, got %d", n.Name, count))
			}
		}
	}
}

// validateEdgeAssignability checks one edge's producer output port against
// its consumer input port with pkg/taskinterface's BPTD assignability
// engine (ADR-032 section 9), when both nodes have a known interface.
//
// "Known interface" means fromNode.Interface/toNode.Interface if the node
// declares its own (nothing populates this yet -- ADR-032 rollout step 3,
// SDK inference, will), else models.NodeTypeInterfaces's reference entry
// for the node's type when known. Today every reference-table dataset
// port declares row: unknown except migrate's (which can never appear as
// an edge's producer -- migrate cannot have outgoing edges, checked
// above), so this check is a real, exercised mechanism that cannot yet
// reject any pipeline actually reachable through today's SDKs; it starts
// mattering the moment a node's own Interface carries a concrete schema.
//
// Only Incompatible is a hard validation error. Unverified is a legitimate
// ADR-032 outcome ("never displayed as statically compatible", but not a
// proven violation either) and is not surfaced here -- there is no
// warning-vs-error channel in ValidationError yet, and treating Unverified
// as blocking would reject pipelines this check cannot actually disprove.
func validateEdgeAssignability(fromNode, toNode models.Node, ve *ValidationError) {
	producerIface := effectiveNodeInterface(fromNode)
	if producerIface == nil {
		return
	}
	consumerIface := effectiveNodeInterface(toNode)
	if consumerIface == nil {
		return
	}
	producerPort, ok := portValueFromInterface(producerIface, "outputs", "result")
	if !ok {
		return
	}
	consumerPort, ok := portValueFromInterface(consumerIface, "inputs", "input")
	if !ok {
		return
	}
	res := taskinterface.AssignPort(producerPort, consumerPort)
	if res.Verdict == taskinterface.Incompatible {
		ve.Add(fmt.Sprintf("Invalid connection: %s -> %s: %s: %s", fromNode.ID, toNode.ID, res.Path, res.Reason))
	}
}

// portOrDefault names a port for an error message, falling back to the
// conventional name when only one side of the edge declared one.
func portOrDefault(name, fallback string) string {
	if name == "" {
		return fallback
	}
	return name
}

// effectiveNodeInterface returns n's own declared ADR-032 interface if
// set, else the models.NodeTypeInterfaces reference entry for its type if
// known, else nil (genuinely unknown -- ADR-032 section 6: absence is
// honest, never a guess, and validateEdgeAssignability skips the check
// entirely rather than inventing a contract).
func effectiveNodeInterface(n models.Node) map[string]interface{} {
	if n.Interface != nil {
		return n.Interface
	}
	if iface, ok := models.NodeTypeInterfaces[n.Type]; ok {
		return iface
	}
	return nil
}

// portValueFromInterface extracts and parses one named port's value
// contract from a task-interface document's "inputs" or "outputs" group.
// Ports that use a convention this pipeline doesn't declare (no "input"/
// "result" port, e.g. a node with genuinely no data output) return
// ok == false, not an error -- there is nothing to check, not a violation.
func portValueFromInterface(iface map[string]interface{}, group, portName string) (taskinterface.PortValue, bool) {
	groupMap, _ := iface[group].(map[string]interface{})
	portRaw, ok := groupMap[portName]
	if !ok {
		return taskinterface.PortValue{}, false
	}
	portMap, ok := portRaw.(map[string]interface{})
	if !ok {
		return taskinterface.PortValue{}, false
	}
	valueRaw, ok := portMap["value"]
	if !ok {
		return taskinterface.PortValue{}, false
	}
	pv, err := taskinterface.ParsePortValue(valueRaw)
	if err != nil {
		return taskinterface.PortValue{}, false
	}
	return pv, true
}

// unionFedBySingleExpansion reports whether unionNodeID has exactly one
// incoming edge and that edge's source is a dynamic-expansion `code` node
// (see nodeHasExpansion) — the one case validateEdgeSemantics allows a
// union node to have fewer than 2 incoming edges.
func unionFedBySingleExpansion(unionNodeID string, edges []models.Edge, nodesByID map[string]models.Node) bool {
	var from string
	count := 0
	for _, e := range edges {
		if e.To == unionNodeID {
			count++
			from = e.From
		}
	}
	if count != 1 {
		return false
	}
	return nodeHasExpansion(nodesByID[from])
}

// functionRefConfigError checks that cfg carries a well-formed function
// reference for a dataset_map/dataset_filter node — i.e. the shape
// brokoli-sdk's DatasetRef.map()/.filter() actually emit:
// {"function": {"name": "..."}}. Returns "" when valid, or a
// human-readable message describing what's wrong/missing.
//
// This deliberately does NOT require config.function.script — today's
// real brokoli-sdk payloads never include it (see functionRefScript in
// engine/partition_transform.go for why), so requiring it here would
// reject every pipeline using this real, merged SDK feature outright.
// Its absence is instead a clear, specific *execution-time* error
// (ExecutePartitionTransform), not a deploy-time validation failure —
// the config is well-formed per the SDK's own contract even though the
// engine can't yet execute it.
func functionRefConfigError(cfg map[string]interface{}, kind string) string {
	raw, ok := cfg["function"]
	if !ok {
		return fmt.Sprintf("'function' reference is required for %s (e.g. {\"function\": {\"name\": \"my_func\"}})", kind)
	}
	fnRef, ok := raw.(map[string]interface{})
	if !ok {
		return fmt.Sprintf("'function' must be an object with a 'name' for %s", kind)
	}
	if getStr(fnRef, "name") == "" {
		return fmt.Sprintf("'function.name' is required for %s", kind)
	}
	return ""
}

// nodeIsSourceCapable reports whether a node can act as a pipeline source
// (i.e. it may have no incoming edges and satisfies the "must have a
// source" structural rule). IR v2 pipelines declare this explicitly via
// Node.Capabilities, which lets decorator-based nodes (e.g. Type ==
// "code" wrapping a user function tagged @source) count as sources even
// though their Type isn't one of the built-in source types. Nodes with
// an empty Capabilities slice next check executors for a
// NodeKindDeclarer that recognizes the type (e.g. a plugin manifest's
// declared Kind — Tnsor-Labs/brokoli#62); failing that, they fall back
// to the hardcoded type list so pre-Phase-0 pipelines validate exactly
// as before.
func nodeIsSourceCapable(n models.Node, executors []extensions.NodeExecutor) bool {
	if len(n.Capabilities) > 0 {
		for _, c := range n.Capabilities {
			if c == models.CapabilitySource {
				return true
			}
		}
		return false
	}
	for _, exec := range executors {
		declarer, ok := exec.(extensions.NodeKindDeclarer)
		if !ok {
			continue
		}
		caps, found := declarer.DeclaredCapabilities(string(n.Type))
		if !found {
			continue
		}
		for _, c := range caps {
			if c == models.CapabilitySource {
				return true
			}
		}
		return false
	}
	switch n.Type {
	case models.NodeTypeTask:
		// A task node is a source only while it consumes nothing. With
		// no declared input port its kwargs come from run parameters
		// alone, so it produces data from scratch exactly like
		// dbt/migrate -- and, like them, must not receive incoming
		// edges (validateEdgeSemantics enforces that uniformly for
		// every source-capable type).
		//
		// Declaring an input port (ADR-033 phase 5b) makes it a
		// consumer instead, and a consumer has to be allowed the edge
		// that feeds it. The DECLARED contract decides, which is the
		// same authority phase 3b uses for outputs -- a task with no
		// interface at all stays a source, since absence is honest and
		// nothing said it consumes anything.
		_, declaresInput := portValueFromInterface(effectiveNodeInterface(n), "inputs", "input")
		return !declaresInput
	case models.NodeTypeSourceFile, models.NodeTypeSourceAPI, models.NodeTypeSourceDB,
		models.NodeTypeDBT, models.NodeTypeMigrate:
		return true
	case models.NodeTypeCall:
		// A call produces data from scratch -- the child run's result -- with
		// no pipeline input, exactly like dbt/migrate, so it counts as a
		// source and (like them) takes no incoming edge in this first slice.
		// An ordering input, and a mapped call, come with map support.
		return true
	}
	return false
}

func validateNodeConfig(n models.Node, ve *ValidationError) {
	if err := mapUnsupportedError(n); err != nil {
		ve.Add(err.Error())
	}
	if raw, present := n.Config["schema"]; present && raw != nil {
		for _, message := range datasetSchemaConfigErrors(raw) {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, message))
		}
	}
	switch n.Type {
	case models.NodeTypeSourceFile:
		if getStr(n.Config, "path") == "" {
			ve.Add(fmt.Sprintf("Node %q: 'path' is required for source_file", n.Name))
		}
	case models.NodeTypeSourceAPI:
		if getStr(n.Config, "url") == "" {
			ve.Add(fmt.Sprintf("Node %q: 'url' is required for source_api", n.Name))
		}
		// An empty source_type defaults to "rest" at run time; a non-empty one
		// must name a registered fetcher, caught here rather than mid-run.
		if st := getStr(n.Config, "source_type"); st != "" && !fetchers.SourceTypeSupported(st) {
			ve.Add(fmt.Sprintf("Node %q: source_type %q is not supported; supported source types: %s",
				n.Name, st, strings.Join(fetchers.SupportedSourceTypes(), ", ")))
		}
		for _, message := range executionProfileErrors(n.Config) {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, message))
		}
		for _, msg := range mappedAPIErrors(n) {
			ve.Add(msg)
		}
	case models.NodeTypeSinkAPI:
		// A body_template that never names the rows placeholder would send the
		// template without the rows -- the silent drop this guards against.
		if bt, ok := n.Config["body_template"]; ok && bt != nil && !templateReferencesRows(bt) {
			ve.Add(fmt.Sprintf("Node %q: body_template does not reference %s, so every row would be dropped; put %s where the batch rows should go", n.Name, sinkRowsPlaceholder, sinkRowsPlaceholder))
		}
	case models.NodeTypeTask:
		for _, msg := range mappedTaskErrors(n) {
			ve.Add(msg)
		}
	case models.NodeTypeCall:
		for _, msg := range callNodeErrors(n) {
			ve.Add(msg)
		}
	case models.NodeTypeSourceDB:
		if getStr(n.Config, "uri") == "" && getStr(n.Config, "conn_id") == "" {
			ve.Add(fmt.Sprintf("Node %q: 'uri' or 'conn_id' is required for source_db", n.Name))
		}
		if getStr(n.Config, "query") == "" {
			ve.Add(fmt.Sprintf("Node %q: 'query' is required for source_db", n.Name))
		}
		for _, msg := range mappedSourceErrors(n) {
			ve.Add(msg)
		}
		for _, msg := range sqlParamPositionErrors(getStr(n.Config, "query")) {
			ve.Add(fmt.Sprintf("Node %q: 'query': %s", n.Name, msg))
		}
	case models.NodeTypeSQLGenerate:
		if getStr(n.Config, "table") == "" {
			ve.Add(fmt.Sprintf("Node %q: 'table' is required for sql_generate", n.Name))
		}
	case models.NodeTypeJoin:
		for _, message := range joinCollisionPolicyErrors(n.Config) {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, message))
		}
		if raw, present := n.Config["schema"]; present {
			for _, message := range datasetSchemaConfigErrors(raw) {
				ve.Add(fmt.Sprintf("Node %q: schema: %s", n.Name, message))
			}
		}
	case models.NodeTypeSinkFile:
		if getStr(n.Config, "path") == "" {
			ve.Add(fmt.Sprintf("Node %q: 'path' is required for sink_file", n.Name))
		}
	case models.NodeTypeSinkDB:
		if getStr(n.Config, "uri") == "" && getStr(n.Config, "conn_id") == "" {
			ve.Add(fmt.Sprintf("Node %q: 'uri' or 'conn_id' is required for sink_db", n.Name))
		}
		// ADR-027 phase 3: the upsert refusal moves to validation time,
		// where the editor shows it, rather than waiting for a run to
		// fail. Only the explicit-uri form is checkable statically; a
		// conn_id resolves at run time and the same refusal catches it
		// there (refuseUnearnedWrite).
		if strings.HasPrefix(getStr(n.Config, "uri"), "clickhouse://") &&
			strings.EqualFold(strings.TrimSpace(getStr(n.Config, "mode")), ModeUpsert) {
			ve.Add(fmt.Sprintf(
				"Node %q: ClickHouse has no upsert -- there is no synchronous merge to map mode: upsert "+
					"onto. ReplacingMergeTree deduplicates eventually, at merge time, which is a different "+
					"promise; append into a ReplacingMergeTree table you create if eventual dedup is what "+
					"you want", n.Name))
		}
		// The same rule for Snowflake, which has no write mode at all yet.
		if strings.HasPrefix(getStr(n.Config, "uri"), "snowflake://") {
			ve.Add(fmt.Sprintf("Node %q: %v", n.Name, errSnowflakeWrite))
		}
		// Oracle writes are refused whatever the mode; the same reasoning
		// as above for where the check can run.
		if strings.HasPrefix(getStr(n.Config, "uri"), "oracle://") {
			ve.Add(fmt.Sprintf("Node %q: Oracle connections are read-only in this build; "+
				"sink_db cannot write to Oracle yet", n.Name))
		}
		if err := refuseDatabricksWrite(getStr(n.Config, "uri")); err != nil {
			ve.Add(fmt.Sprintf("Node %q: %v", n.Name, err))
		}
		if err := refuseRedshiftWrite(getStr(n.Config, "uri")); err != nil {
			ve.Add(fmt.Sprintf("Node %q: %v", n.Name, err))
		}
	case models.NodeTypeMigrate:
		if strings.HasPrefix(getStr(n.Config, "dest_uri"), "snowflake://") {
			ve.Add(fmt.Sprintf("Node %q: %v", n.Name, errSnowflakeWrite))
		}
		if err := refuseRedshiftWrite(getStr(n.Config, "dest_uri")); err != nil {
			ve.Add(fmt.Sprintf("Node %q: %v", n.Name, err))
		}
		for _, msg := range sqlParamPositionErrors(getStr(n.Config, "source_query")) {
			ve.Add(fmt.Sprintf("Node %q: 'source_query': %s", n.Name, msg))
		}
		for _, msg := range migratePartitionErrors(n.Config) {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, msg))
		}
		if _, partitioned := n.Config["partition"]; partitioned {
			if !strings.EqualFold(getStr(n.Config, "mode"), ModeUpsert) {
				ve.Add(fmt.Sprintf("Node %q: partitioned migrate requires mode=upsert", n.Name))
			}
			if len(configStringSlice(n.Config["key_columns"])) == 0 {
				ve.Add(fmt.Sprintf("Node %q: partitioned migrate requires key_columns", n.Name))
			}
			if partition, _, err := parseMigratePartitionConfig(n.Config["partition"]); err == nil && !containsStringFold(configStringSlice(n.Config["key_columns"]), partition.Column) {
				ve.Add(fmt.Sprintf("Node %q: partition.column %q must be included in key_columns", n.Name, partition.Column))
			}
			if create, _ := n.Config["create_table"].(bool); create {
				ve.Add(fmt.Sprintf("Node %q: partitioned migrate requires create_table=false", n.Name))
			}
		}
		if boolConfig(n.Config["incremental"]) {
			cursor := getStr(n.Config, "cursor_column")
			if cursor == "" {
				ve.Add(fmt.Sprintf("Node %q: incremental migrate requires 'cursor_column'", n.Name))
			} else if !cursorIdentifier.MatchString(cursor) {
				ve.Add(fmt.Sprintf("Node %q: cursor_column %q must be a simple column name", n.Name, cursor))
			}
			if !strings.EqualFold(getStr(n.Config, "mode"), ModeUpsert) {
				ve.Add(fmt.Sprintf("Node %q: incremental migrate requires mode=upsert so re-read rows are not duplicated", n.Name))
			}
			if len(configStringSlice(n.Config["key_columns"])) == 0 {
				ve.Add(fmt.Sprintf("Node %q: incremental migrate requires key_columns", n.Name))
			}
			if _, partitioned := n.Config["partition"]; partitioned {
				ve.Add(fmt.Sprintf("Node %q: incremental and partitioned migrate cannot be combined", n.Name))
			}
		}
	case models.NodeTypeUnion:
		if mode := getStr(n.Config, "mode"); mode != "" && mode != "union" {
			ve.Add(fmt.Sprintf("Node %q: union only supports mode=\"union\" (got %q)", n.Name, mode))
		}
	case models.NodeTypeDatasetMap:
		if msg := functionRefConfigError(n.Config, "dataset_map"); msg != "" {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, msg))
		}
	case models.NodeTypeDatasetFilter:
		if msg := functionRefConfigError(n.Config, "dataset_filter"); msg != "" {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, msg))
		}
	case models.NodeTypeTransform:
		// The rule requirements must be checked HERE, on the path every
		// save takes (ValidatePipeline). v0.13.0 wired them only into
		// validateNodeConfigDetailed, the per-node detail path, so the
		// release that promised "refused on save" saved them anyway --
		// found by a live test that created the pipeline through the API.
		// The two validators are parallel switches; a check added to one
		// is not in the other.
		for _, msg := range transformRuleErrors(n) {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, msg))
		}
	case models.NodeTypeContractGate:
		if _, ok := n.Config["contract"]; !ok {
			ve.Add(fmt.Sprintf("Node %q: 'contract' is required for contract_gate", n.Name))
		} else if _, err := contractgate.DecodeContract(n.Config["contract"]); err != nil {
			ve.Add(fmt.Sprintf("Node %q: invalid contract_gate contract: %s", n.Name, err))
		}
	case models.NodeTypeCode:
		for _, msg := range codeExecutionKeyErrors(n.Config) {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, msg))
		}
		if msg := codeScriptParamError(n.Config); msg != "" {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, msg))
		}
		if raw, present := n.Config["output_schema"]; present {
			for _, msg := range datasetSchemaConfigErrors(raw) {
				ve.Add(fmt.Sprintf("Node %q: output_schema: %s", n.Name, msg))
			}
		}
		if nodeHasExpansion(n) {
			// parseExpansionConfig's errors already name the node
			// (Name/ID) themselves — see engine/expansion.go — so append
			// as-is rather than re-wrapping with another "Node %q:" prefix.
			if _, err := parseExpansionConfig(n); err != nil {
				ve.Add(err.Error())
			}
		}
	case models.NodeTypeBash:
		for _, msg := range bashConfigErrors(n.Config) {
			ve.Add(fmt.Sprintf("Node %q: %s", n.Name, msg))
		}
	}
}

var datasetSchemaKinds = map[string]bool{
	"boolean": true, "int64": true, "float64": true, "decimal": true,
	"string": true, "bytes": true, "date": true, "timestamp": true,
	"duration": true, "json": true, "unknown": true, "enum": true,
	"array": true, "map": true, "record": true,
}

func datasetSchemaConfigErrors(raw interface{}) []string {
	schema, ok := raw.(map[string]interface{})
	if !ok {
		return []string{"dataset schema must be an object"}
	}
	var errors []string
	if schema["contract"] != "brokoli.dataset-schema/v1" {
		errors = append(errors, "dataset schema contract must be 'brokoli.dataset-schema/v1'")
	}
	additional, ok := schema["additional_columns"].(string)
	if !ok || (additional != "closed" && additional != "open" && additional != "unknown") {
		errors = append(errors, "dataset schema additional_columns must be 'closed', 'open', or 'unknown'")
	}
	columns, ok := schema["columns"].([]interface{})
	if !ok {
		return append(errors, "dataset schema columns must be an array")
	}
	seen := map[string]bool{}
	for index, rawColumn := range columns {
		column, ok := rawColumn.(map[string]interface{})
		if !ok {
			errors = append(errors, fmt.Sprintf("dataset schema column %d must be an object", index))
			continue
		}
		name, ok := column["name"].(string)
		if !ok || name == "" {
			errors = append(errors, fmt.Sprintf("dataset schema column %d requires a non-empty name", index))
		} else if seen[name] {
			errors = append(errors, fmt.Sprintf("dataset schema contains duplicate column %q", name))
		} else {
			seen[name] = true
		}
		errors = append(errors, datasetTypeErrors(column["type"], fmt.Sprintf("dataset schema column %q type", name))...)
	}
	return errors
}

// validateDeclaredJoinSchemas checks the part of a join contract that can be
// proven before execution. Unknown or absent input schemas remain a runtime
// concern; two declared schemas, however, must agree on their keys and output
// collision policy rather than letting a fallback field lookup hide a typo.
func validateDeclaredJoinSchemas(p *models.Pipeline, ve *ValidationError) {
	nodes := make(map[string]models.Node, len(p.Nodes))
	incoming := make(map[string][]models.Node)
	for _, n := range p.Nodes {
		nodes[n.ID] = n
	}
	for _, edge := range p.Edges {
		if from, ok := nodes[edge.From]; ok {
			incoming[edge.To] = append(incoming[edge.To], from)
		}
	}
	for _, join := range p.Nodes {
		if join.Type != models.NodeTypeJoin || len(incoming[join.ID]) != 2 {
			continue
		}
		leftColumns, leftKinds, leftOK := declaredSchemaColumns(incoming[join.ID][0].Config["schema"])
		rightColumns, rightKinds, rightOK := declaredSchemaColumns(incoming[join.ID][1].Config["schema"])
		if !leftOK || !rightOK {
			continue
		}
		leftKey, _ := join.Config["left_key"].(string)
		rightKey, _ := join.Config["right_key"].(string)
		if rightKey == "" {
			rightKey = leftKey
		}
		if leftKinds[leftKey] != "" && rightKinds[rightKey] != "" &&
			leftKinds[leftKey] != "unknown" && rightKinds[rightKey] != "unknown" &&
			leftKinds[leftKey] != rightKinds[rightKey] {
			ve.Add(fmt.Sprintf("Node %q: schema: join keys %q and %q have incompatible declared types %q and %q",
				join.Name, leftKey, rightKey, leftKinds[leftKey], rightKinds[rightKey]))
			continue
		}
		policy, _ := join.Config["collision_policy"].(string)
		rightAlias, _ := join.Config["right_alias"].(string)
		if _, _, err := planJoinColumns(leftColumns, rightColumns, leftKey, rightKey, JoinOptions{
			CollisionPolicy: JoinCollisionPolicy(policy), RightAlias: rightAlias,
		}); err != nil {
			ve.Add(fmt.Sprintf("Node %q: schema: %v", join.Name, err))
		}
	}
}

func declaredSchemaColumns(raw interface{}) ([]string, map[string]string, bool) {
	schema, ok := raw.(map[string]interface{})
	if !ok {
		return nil, nil, false
	}
	columns, ok := schema["columns"].([]interface{})
	if !ok {
		return nil, nil, false
	}
	names := make([]string, 0, len(columns))
	kinds := make(map[string]string, len(columns))
	for _, rawColumn := range columns {
		column, ok := rawColumn.(map[string]interface{})
		if !ok {
			return nil, nil, false
		}
		name, _ := column["name"].(string)
		typ, _ := column["type"].(map[string]interface{})
		kind, _ := typ["kind"].(string)
		if name == "" || kind == "" {
			return nil, nil, false
		}
		names = append(names, name)
		kinds[name] = kind
	}
	return names, kinds, true
}

func datasetTypeErrors(raw interface{}, path string) []string {
	typ, ok := raw.(map[string]interface{})
	if !ok {
		return []string{path + " must be a BPTD object"}
	}
	kind, ok := typ["kind"].(string)
	if !ok || !datasetSchemaKinds[kind] {
		return []string{fmt.Sprintf("%s has unknown BPTD kind %q", path, kind)}
	}
	if kind == "array" {
		return datasetTypeErrors(typ["items"], path+".items")
	}
	if kind == "map" {
		if keys, present := typ["keys"]; present && keys != "string" {
			return []string{path + ".keys must be 'string'"}
		}
		return datasetTypeErrors(typ["values"], path+".values")
	}
	if kind == "record" {
		fields, ok := typ["fields"].([]interface{})
		if !ok {
			return []string{path + ".fields must be an array"}
		}
		var errors []string
		for index, rawField := range fields {
			field, ok := rawField.(map[string]interface{})
			if !ok {
				errors = append(errors, fmt.Sprintf("%s.fields[%d] must be an object", path, index))
				continue
			}
			fieldName, _ := field["name"].(string)
			errors = append(errors, datasetTypeErrors(field["type"], fmt.Sprintf("%s.fields[%d] %q type", path, index, fieldName))...)
		}
		return errors
	}
	if kind == "decimal" {
		return decimalTypeErrors(typ, path)
	}
	return nil
}

func decimalTypeErrors(typ map[string]interface{}, path string) []string {
	var errors []string
	precision, precisionOK := schemaInteger(typ["precision"])
	scale, scaleOK := schemaInteger(typ["scale"])

	if _, present := typ["precision"]; present {
		if !precisionOK || precision <= 0 {
			errors = append(errors, path+".precision must be a positive integer")
		}
	}
	if _, present := typ["scale"]; present {
		if !scaleOK || scale < 0 {
			errors = append(errors, path+".scale must be a non-negative integer")
		}
	}
	if precisionOK && scaleOK && scale > precision {
		errors = append(errors, path+".scale must not exceed precision")
	}
	return errors
}

func schemaInteger(value interface{}) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int8:
		return int(v), true
	case int16:
		return int(v), true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case uint:
		return int(v), uint64(v) <= uint64(^uint(0)>>1)
	case uint8:
		return int(v), true
	case uint16:
		return int(v), true
	case uint32:
		return int(v), uint64(v) <= uint64(^uint(0)>>1)
	case uint64:
		return int(v), v <= uint64(^uint(0)>>1)
	case float64:
		return int(v), v == float64(int(v))
	case float32:
		return int(v), v == float32(int(v))
	default:
		return 0, false
	}
}

func joinCollisionPolicyErrors(config map[string]interface{}) []string {
	var errors []string
	collisionPolicy := ""
	if raw, present := config["collision_policy"]; present && raw != nil {
		var ok bool
		collisionPolicy, ok = raw.(string)
		if !ok {
			errors = append(errors, "'collision_policy' must be a string")
		}
	}
	if collisionPolicy != "" && collisionPolicy != string(JoinCollisionPrefix) && collisionPolicy != string(JoinCollisionError) && collisionPolicy != string(JoinCollisionAlias) {
		errors = append(errors, fmt.Sprintf("'collision_policy' must be one of %q, %q, or %q (got %q)", JoinCollisionError, JoinCollisionPrefix, JoinCollisionAlias, collisionPolicy))
	}

	rightAlias := ""
	if raw, present := config["right_alias"]; present && raw != nil {
		var ok bool
		rightAlias, ok = raw.(string)
		if !ok {
			errors = append(errors, "'right_alias' must be a string")
		}
	}
	if collisionPolicy == string(JoinCollisionAlias) && strings.TrimSpace(rightAlias) == "" {
		errors = append(errors, "'right_alias' is required when 'collision_policy' is 'alias'")
	}
	if collisionPolicy != "" && collisionPolicy != string(JoinCollisionAlias) && rightAlias != "" {
		errors = append(errors, "'right_alias' is only valid when 'collision_policy' is 'alias'")
	}
	return errors
}

// codeExecutionKeyErrors validates the code node's execution-contract
// keys (ADR-029). These were silently coerced — or silently ignored on
// a typo'd type — for years.
func codeExecutionKeyErrors(config map[string]interface{}) []string {
	var errs []string
	language, languageErr := codeLanguage(config)
	if languageErr != nil {
		errs = append(errs, languageErr.Error())
	}
	for _, key := range []string{"timeout", "max_memory_mb", "max_cpu_seconds"} {
		if raw, ok := config[key]; ok {
			valid := false
			switch v := raw.(type) {
			case float64:
				valid = v > 0
			case int: // YAML-parsed pipelines carry ints, JSON carries float64
				valid = v > 0
			}
			if !valid {
				errs = append(errs, fmt.Sprintf("'%s' must be a positive number", key))
			}
		}
	}
	if raw, ok := config["python_path"]; ok {
		if v, isStr := raw.(string); !isStr || strings.TrimSpace(v) == "" {
			errs = append(errs, "'python_path' must be a non-empty string when set")
		}
	}
	if raw, ok := config["node_path"]; ok {
		if v, isStr := raw.(string); !isStr || strings.TrimSpace(v) == "" {
			errs = append(errs, "'node_path' must be a non-empty string when set")
		} else if languageErr == nil && language == "typescript" {
			if _, reason := plugins.ResolveNodePath(v, ">=20.0"); reason != "" {
				errs = append(errs, fmt.Sprintf("'node_path' must resolve Node >=20: %s", reason))
			}
		}
	}
	if languageErr == nil && language == "typescript" && !codeexec.PoolEnabled() {
		if runtime.GOOS == "windows" {
			errs = append(errs, "language 'typescript' requires the code worker pool, which is unavailable on Windows")
		} else {
			errs = append(errs, "language 'typescript' requires the code worker pool; BROKOLI_CODE_POOL=0 selects the Python-only legacy path")
		}
	}
	if raw, ok := config["task_bundle"]; ok {
		tb, isMap := raw.(map[string]interface{})
		if !isMap {
			errs = append(errs, "'task_bundle' must be an object like {\"digest\": \"sha256:...\", \"format\": \"task-bundle/1\"}")
		} else {
			digest, _ := tb["digest"].(string)
			if !taskbundle.IsDigest(digest) {
				errs = append(errs, "'task_bundle.digest' must be a content address of the form \"sha256:<64 hex chars>\"")
			}
			if format, _ := tb["format"].(string); format != taskbundle.Format {
				errs = append(errs, fmt.Sprintf("'task_bundle.format' must be %q", taskbundle.Format))
			}
		}
		if s, _ := config["script"].(string); s != "" {
			errs = append(errs, "'script' and 'task_bundle' are mutually exclusive on one code node")
		}
		if languageErr == nil && language == "typescript" {
			errs = append(errs, "task bundles are not executable for language 'typescript' yet (v1 mounts python bundles)")
		}
	}
	return errs
}

func getStr(m map[string]interface{}, key string) string {
	v, _ := m[key].(string)
	return v
}

// NodeValidationResult holds per-node validation issues.
type NodeValidationResult struct {
	NodeID   string   `json:"node_id"`
	NodeName string   `json:"node_name"`
	Errors   []string `json:"errors"`
	Warnings []string `json:"warnings"`
}

// ValidateNodes checks each node's config individually and returns per-node results.
// Only nodes with issues are returned.
func ValidateNodes(nodes []models.Node) []NodeValidationResult {
	var results []NodeValidationResult

	writtenHere := sinkFilePaths(nodes)
	for _, n := range nodes {
		r := NodeValidationResult{NodeID: n.ID, NodeName: n.Name}
		validateNodeConfigDetailed(n, &r)
		validateFileStorage(n, writtenHere, &r)
		if len(r.Errors) > 0 || len(r.Warnings) > 0 {
			results = append(results, r)
		}
	}
	return results
}

// sinkFilePaths collects the paths this pipeline writes for itself.
func sinkFilePaths(nodes []models.Node) map[string]bool {
	paths := map[string]bool{}
	for _, n := range nodes {
		// A remote sink writes a file on a server, not the path this
		// machine's readers would open.
		if n.Type == models.NodeTypeSinkFile && fileConnID(n) == "" {
			if p := getStr(n.Config, "path"); p != "" {
				paths[p] = true
			}
		}
	}
	return paths
}

// validateFileStorage warns about file dependencies this deployment
// cannot honour reliably.
//
// A pipeline that writes a file and reads it back in the same run is
// safe: every node of a run executes on one worker. A pipeline that reads
// a file *nobody in it wrote* depends on something outside the run — an
// earlier run, or an operator's upload — and with per-worker filesystems
// that dependency is a coin flip. The author is told at deploy time,
// which is the last moment where changing the design is cheap.
func validateFileStorage(n models.Node, writtenHere map[string]bool, r *NodeValidationResult) {
	if n.Type != models.NodeTypeSourceFile || !unsharedFileStorage() {
		return
	}
	// A remote file is fetched from its server by whichever worker runs
	// the node; worker disks play no part in it.
	if fileConnID(n) != "" {
		return
	}
	path := getStr(n.Config, "path")
	if path == "" || writtenHere[path] {
		return
	}
	r.Warnings = append(r.Warnings,
		"reads a file this pipeline does not write, and this deployment gives each worker its own filesystem: "+
			"the run may land on a worker without the file, or read a stale copy left by an older run. "+
			"Mount shared storage at the data directories and set BROKOLI_DATA_DIRS_SHARED=1, "+
			"or produce the file within this pipeline")
}

func validateNodeConfigDetailed(n models.Node, r *NodeValidationResult) {
	if err := mapUnsupportedError(n); err != nil {
		r.Errors = append(r.Errors, err.Error())
	}
	if err := nodeTypeDisabledError(n.Type); err != nil {
		r.Errors = append(r.Errors, err.Error())
	}
	switch n.Type {
	case models.NodeTypeSourceFile:
		if getStr(n.Config, "path") == "" {
			r.Errors = append(r.Errors, "'path' is required")
		}
	case models.NodeTypeSourceAPI:
		if getStr(n.Config, "url") == "" {
			r.Errors = append(r.Errors, "'url' is required")
		}
		if getStr(n.Config, "method") == "" {
			r.Warnings = append(r.Warnings, "'method' not set, defaults to GET")
		}
		r.Errors = append(r.Errors, mappedAPIErrors(n)...)
	case models.NodeTypeTask:
		r.Errors = append(r.Errors, mappedTaskErrors(n)...)
	case models.NodeTypeSourceDB:
		if getStr(n.Config, "uri") == "" && getStr(n.Config, "conn_id") == "" {
			r.Errors = append(r.Errors, "'uri' or 'conn_id' is required")
		}
		if getStr(n.Config, "query") == "" {
			r.Errors = append(r.Errors, "'query' is required")
		}
		r.Errors = append(r.Errors, mappedSourceErrors(n)...)
		r.Errors = append(r.Errors, sqlParamPositionErrors(getStr(n.Config, "query"))...)
	case models.NodeTypeSQLGenerate:
		if getStr(n.Config, "table") == "" {
			r.Errors = append(r.Errors, "'table' is required")
		}
		if getStr(n.Config, "dialect") == "" {
			r.Warnings = append(r.Warnings, "'dialect' not set, defaults to generic")
		}
	case models.NodeTypeSinkFile:
		if getStr(n.Config, "path") == "" {
			r.Errors = append(r.Errors, "'path' is required")
		}
	case models.NodeTypeSinkDB:
		if getStr(n.Config, "uri") == "" && getStr(n.Config, "conn_id") == "" {
			r.Errors = append(r.Errors, "'uri' or 'conn_id' is required")
		}
	case models.NodeTypeCode:
		if getStr(n.Config, "script") == "" && n.Config["task_bundle"] == nil {
			r.Errors = append(r.Errors, "'script' is required")
		}
		r.Errors = append(r.Errors, codeExecutionKeyErrors(n.Config)...)
		if msg := codeScriptParamError(n.Config); msg != "" {
			r.Errors = append(r.Errors, msg)
		}
		if nodeHasExpansion(n) {
			if _, err := parseExpansionConfig(n); err != nil {
				r.Errors = append(r.Errors, err.Error())
			}
		}
	case models.NodeTypeMigrate:
		r.Errors = append(r.Errors, migratePartitionErrors(n.Config)...)
		if _, partitioned := n.Config["partition"]; partitioned {
			if !strings.EqualFold(getStr(n.Config, "mode"), ModeUpsert) {
				r.Errors = append(r.Errors, "partitioned migrate requires mode=upsert")
			}
			if len(configStringSlice(n.Config["key_columns"])) == 0 {
				r.Errors = append(r.Errors, "partitioned migrate requires key_columns")
			}
			if partition, _, err := parseMigratePartitionConfig(n.Config["partition"]); err == nil && !containsStringFold(configStringSlice(n.Config["key_columns"]), partition.Column) {
				r.Errors = append(r.Errors, fmt.Sprintf("partition.column %q must be included in key_columns", partition.Column))
			}
			if create, _ := n.Config["create_table"].(bool); create {
				r.Errors = append(r.Errors, "partitioned migrate requires create_table=false")
			}
		}
	case models.NodeTypeBash:
		r.Errors = append(r.Errors, bashConfigErrors(n.Config)...)
	case models.NodeTypeTransform:
		// Check if rules exist
		if rules, ok := n.Config["rules"]; ok {
			if arr, ok := rules.([]interface{}); ok && len(arr) == 0 {
				r.Warnings = append(r.Warnings, "no transform rules defined")
			}
		} else {
			r.Warnings = append(r.Warnings, "no transform rules defined")
		}
		// A rule that cannot run under any input is an error, not a
		// warning: a warning leaves the pipeline saveable and the run
		// still doomed. The requirements are declared once and shared
		// with applyRule (transform_requirements.go), so this cannot
		// promise something execution does not enforce.
		r.Errors = append(r.Errors, transformRuleErrors(n)...)
	case models.NodeTypeContractGate:
		// Mirrors the save path (validateNodeConfig). Without it the
		// per-node detail view showed nothing for an invalid contract that
		// the save then refused -- the opposite drift from the transform
		// check, found by the parity test on its first run.
		if raw, ok := n.Config["contract"]; !ok {
			r.Errors = append(r.Errors, "'contract' is required for contract_gate")
		} else if _, err := contractgate.DecodeContract(raw); err != nil {
			r.Errors = append(r.Errors, fmt.Sprintf("invalid contract_gate contract: %s", err))
		}
	case models.NodeTypeJoin:
		if getStr(n.Config, "join_type") == "" {
			r.Warnings = append(r.Warnings, "'join_type' not set, defaults to inner")
		}
		r.Errors = append(r.Errors, joinCollisionPolicyErrors(n.Config)...)
	case models.NodeTypeUnion:
		if mode := getStr(n.Config, "mode"); mode != "" && mode != "union" {
			r.Errors = append(r.Errors, fmt.Sprintf("union only supports mode=\"union\" (got %q)", mode))
		}
	case models.NodeTypeDatasetMap:
		if msg := functionRefConfigError(n.Config, "dataset_map"); msg != "" {
			r.Errors = append(r.Errors, msg)
		}
	case models.NodeTypeDatasetFilter:
		if msg := functionRefConfigError(n.Config, "dataset_filter"); msg != "" {
			r.Errors = append(r.Errors, msg)
		}
	}
}
