package engine

import (
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundle"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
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

// ValidatePipeline checks a pipeline for structural and config issues, and
// reports all of them.
//
// executors is optional (variadic so existing callers compile unchanged).
// An external node type is executable only when a non-nil executor claims it
// through CanHandle. Node capabilities and NodeKindDeclarer affect structural
// validation only; they do not authorize execution.
func ValidatePipeline(p *models.Pipeline, executors ...extensions.NodeExecutor) *ValidationError {
	ve := &ValidationError{}
	validateSettings(p, ve)
	if len(p.Nodes) == 0 {
		ve.Add("Pipeline must have at least one node")
		return ve
	}
	validateNodeIDs(p, ve, executors)
	validateEdges(p, ve)
	for _, problem := range portProblems(p.Nodes, p.Edges) {
		ve.Add(problem)
	}
	validateEdgeSemantics(p.IRVersion, p.Nodes, p.Edges, ve, executors)
	if _, err := topoSort(p.Nodes, p.Edges); err != nil {
		ve.Add("Pipeline contains a cycle")
	}
	validateReach(p, ve, executors)
	for _, n := range p.Nodes {
		checkNode(n).addTo(ve)
		// A group's 'map'/'collect'/subgraph is a 2.3 construct; a
		// pipeline carrying one must declare at least that version, the
		// same way a conditional edge must declare at least 2.1.
		if n.Type == models.NodeTypeGroup && !models.IRVersionAtLeast(p.IRVersion, models.IRGroupsVersion) {
			ve.Add(fmt.Sprintf("Node %q is a group, which requires pipeline IR %s or later", n.Name, models.IRGroupsVersion))
		}
	}
	validateDeclaredJoinSchemas(p, ve)
	validateGenerator(p, ve)
	return ve
}

// validateSettings checks what belongs to the pipeline and not to a step.
func validateSettings(p *models.Pipeline, ve *ValidationError) {
	if p.Name == "" {
		ve.Add("Pipeline name is required")
	}

	// A schedule that cannot be parsed used to save cleanly and then fail
	// silently at registration: no run, no error, nothing in the editor to
	// say why (#552). The scheduler's own parser decides, so this can
	// never reject something that would have worked.
	if err := ValidateSchedule(p.Schedule, p.ScheduleTimezone); err != nil {
		ve.Add(fmt.Sprintf("Invalid schedule %q: %v", p.Schedule, err))
	}
	if !models.IsIRVersionSupported(p.IRVersion) {
		ve.Add(fmt.Sprintf("Unsupported pipeline IR version %q (supported: %s)", p.IRVersion, strings.Join(models.SupportedIRVersions, ", ")))
	}
	if err := ValidateOverlap(p.Overlap); err != nil {
		ve.Add(err.Error())
	}

	// The run-wide instance budget (ADR-050 phase 2c), if declared, must be
	// positive and within the server's ceiling.
	if p.MaxInstances < 0 {
		ve.Add(fmt.Sprintf("max_instances is %d; it must be a positive number of instances", p.MaxInstances))
	} else if p.MaxInstances > 0 {
		if err := currentMapLimits().runInstanceCeilingError("pipeline", p.MaxInstances); err != nil {
			ve.Add(err.Error())
		}
	}
}

// validateNodeIDs checks that every node has an id of its own and a type that
// this server can run.
func validateNodeIDs(p *models.Pipeline, ve *ValidationError, executors []extensions.NodeExecutor) {
	seen := make(map[string]bool, len(p.Nodes))
	for _, n := range p.Nodes {
		switch {
		case n.ID == "":
			ve.Add(fmt.Sprintf("Node %q has empty ID", n.Name))
		case seen[n.ID]:
			ve.Add(fmt.Sprintf("Duplicate node ID: %s", n.ID))
		}
		seen[n.ID] = true
		if !IsBuiltInNodeType(n.Type) && !executorCanHandle(n.Type, executors) {
			ve.Add(fmt.Sprintf("Node %q (%s) has unsupported type %q", n.Name, n.ID, n.Type))
		}
	}
}

// validateEdges checks that the edges lead from node to node, and that those
// of a condition, and no others, name their branch.
func validateEdges(p *models.Pipeline, ve *ValidationError) {
	types := make(map[string]models.NodeType, len(p.Nodes))
	for _, n := range p.Nodes {
		if n.ID != "" {
			types[n.ID] = n.Type
		}
	}
	branches := models.IRVersionAtLeast(p.IRVersion, models.ConditionalEdgesIRVersion)
	for _, e := range p.Edges {
		if _, ok := types[e.From]; !ok {
			ve.Add(fmt.Sprintf("Edge references unknown source node: %s", e.From))
		}
		if _, ok := types[e.To]; !ok {
			ve.Add(fmt.Sprintf("Edge references unknown target node: %s", e.To))
		}
		if e.From == e.To {
			ve.Add(fmt.Sprintf("Self-loop on node: %s", e.From))
		}
		fromCondition := types[e.From] == models.NodeTypeCondition
		if e.Condition != nil && !branches {
			ve.Add(fmt.Sprintf("Conditional edge %s -> %s requires pipeline IR %s or later", e.From, e.To, models.ConditionalEdgesIRVersion))
		}
		if e.Condition != nil && !fromCondition {
			ve.Add(fmt.Sprintf("Conditional edge %s -> %s must originate from a condition node", e.From, e.To))
		}
		if e.Condition == nil && fromCondition && branches {
			ve.Add(fmt.Sprintf("Condition node edge %s -> %s requires an explicit true or false branch", e.From, e.To))
		}
	}
}

// validateReach checks that the pipeline has a node to start with, and that no
// node is left out of it.
func validateReach(p *models.Pipeline, ve *ValidationError, executors []extensions.NodeExecutor) {
	hasInput := make(map[string]bool, len(p.Edges))
	connected := make(map[string]bool, len(p.Nodes))
	for _, e := range p.Edges {
		hasInput[e.To] = true
		connected[e.From], connected[e.To] = true, true
	}
	if !slices.ContainsFunc(p.Nodes, func(n models.Node) bool {
		return nodeIsSourceCapable(n, executors) || runsWithoutInput(n, executors) && !hasInput[n.ID]
	}) {
		ve.Add("Pipeline must start with a node that needs no input (source_file, source_api, source_db, dbt, migrate, call, task, code, bash or wait)")
	}
	if len(p.Nodes) == 1 {
		return
	}
	for _, n := range p.Nodes {
		if !connected[n.ID] && !standsAlone(n, executors) {
			ve.Add(fmt.Sprintf("Node %q (%s) is disconnected", n.Name, n.ID))
		}
	}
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
		models.NodeTypeWait, models.NodeTypeGroup, models.NodeTypeCall, models.NodeTypeApplyPipelines:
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

		// A task without the default input can still have the port that the
		// edge names, which portProblems checks.
		namedTaskInput := e.ToPort != "" && toNode.Type == models.NodeTypeTask
		if nodeIsSourceCapable(toNode, executors) && !mapOverEdge(toNode, e.From) && !namedTaskInput {
			ve.Add(fmt.Sprintf("Invalid connection: node %q (type %s) cannot receive incoming edges", e.To, toNode.Type))
		}

		validateEdgeAssignability(e, fromNode, toNode, ve)

		inputDegree[e.To]++
	}

	for _, n := range nodes {
		switch n.Type {
		case models.NodeTypeCondition:
			if models.IRVersionAtLeast(irVersion, models.ConditionalEdgesIRVersion) {
				if problem := inputCountProblem(n, inputDegree[n.ID]); problem != "" {
					ve.Add(problem)
				}
				expression, ok := n.Config["expression"].(string)
				if !ok || !models.IsConditionExpressionSupported(expression) {
					ve.Add(fmt.Sprintf("Node %q (condition) has an unsupported expression", n.Name))
				}
			}
		case models.NodeTypeJoin, models.NodeTypeProject, models.NodeTypeAggregate, models.NodeTypeFilter, models.NodeTypeContractGate:
			if problem := inputCountProblem(n, inputDegree[n.ID]); problem != "" {
				ve.Add(problem)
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
			// check. See runUnion for the
			// matching runtime pass-through.
			count := inputDegree[n.ID]
			if count < 2 && !(count == 1 && unionFedBySingleExpansion(n.ID, edges, nodesByID)) {
				ve.Add(fmt.Sprintf("Node %q (union) requires at least 2 incoming edges, got %d", n.Name, count))
			}
		}
	}
}

// exactInputs is how many inputs a node of these types reads. With fewer it
// cannot run, and with more it would run without the rows of the others.
var exactInputs = map[models.NodeType]int{
	models.NodeTypeJoin:         2,
	models.NodeTypeCondition:    1,
	models.NodeTypeProject:      1,
	models.NodeTypeAggregate:    1,
	models.NodeTypeFilter:       1,
	models.NodeTypeContractGate: 1,
}

// inputCountProblem says what is wrong with a node of n's type that has
// count inputs, or nothing.
func inputCountProblem(n models.Node, count int) string {
	want, exact := exactInputs[n.Type]
	if !exact || count == want {
		return ""
	}
	plural := "s"
	if want == 1 {
		plural = ""
	}
	return fmt.Sprintf("Node %q (%s) must have exactly %d input%s, got %d", n.Name, n.Type, want, plural, count)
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
func validateEdgeAssignability(e models.Edge, fromNode, toNode models.Node, ve *ValidationError) {
	producerIface := effectiveNodeInterface(fromNode)
	if producerIface == nil {
		return
	}
	consumerIface := effectiveNodeInterface(toNode)
	if consumerIface == nil {
		return
	}
	fromPort, toPort := edgePorts(e)
	producerPort, ok := portValueFromInterface(producerIface, "outputs", fromPort)
	if !ok {
		return
	}
	consumerPort, ok := portValueFromInterface(consumerIface, "inputs", toPort)
	if !ok {
		return
	}
	res := taskinterface.AssignPort(producerPort, consumerPort)
	if res.Verdict == taskinterface.Incompatible {
		ve.Add(fmt.Sprintf("Invalid connection: %s -> %s: %s: %s", fromNode.ID, toNode.ID, res.Path, res.Reason))
	}
}

// effectiveNodeInterface returns n's own declared ADR-032 interface if
// set, else the models.NodeTypeInterfaces reference entry for its type if
// known, else nil (genuinely unknown -- ADR-032 section 6: absence is
// honest, never a guess, and validateEdgeAssignability skips the check
// entirely rather than inventing a contract).
func effectiveNodeInterface(n models.Node) map[string]any {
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
func portValueFromInterface(iface map[string]any, group, portName string) (taskinterface.PortValue, bool) {
	groupMap, _ := iface[group].(map[string]any)
	portRaw, ok := groupMap[portName]
	if !ok {
		return taskinterface.PortValue{}, false
	}
	portMap, ok := portRaw.(map[string]any)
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
func functionRefConfigError(cfg map[string]any, kind string) string {
	raw, ok := cfg["function"]
	if !ok {
		return fmt.Sprintf("'function' reference is required for %s (e.g. {\"function\": {\"name\": \"my_func\"}})", kind)
	}
	fnRef, ok := raw.(map[string]any)
	if !ok {
		return fmt.Sprintf("'function' must be an object with a 'name' for %s", kind)
	}
	if getStr(fnRef, "name") == "" {
		return fmt.Sprintf("'function.name' is required for %s", kind)
	}
	return ""
}

// runsWithoutInput reports whether the node can run although no edge leads to
// it. It is not a source, which refuses such an edge.
func runsWithoutInput(n models.Node, executors []extensions.NodeExecutor) bool {
	switch n.Type {
	case models.NodeTypeCode, models.NodeTypeBash, models.NodeTypeWait, models.NodeTypeCall:
		return true
	case models.NodeTypeTask:
		return !taskDeclaresInput(n)
	}
	return isAction(n.Type, executors)
}

// standsAlone reports whether the node is complete without an edge: it needs no
// input, and does its work whether or not anything reads its output. Any other
// node without an edge is one that somebody forgot to connect.
func standsAlone(n models.Node, executors []extensions.NodeExecutor) bool {
	switch n.Type {
	case models.NodeTypeMigrate, models.NodeTypeCall, models.NodeTypeBash, models.NodeTypeDBT:
		return true
	}
	return isAction(n.Type, executors)
}

// isAction reports whether a plugin says of its node type that it does
// something elsewhere, such as to run a job on a cluster.
func isAction(nodeType models.NodeType, executors []extensions.NodeExecutor) bool {
	caps, _ := declaredCapabilities(nodeType, executors)
	return slices.Contains(caps, models.CapabilityAction)
}

// declaredCapabilities are what the executor of a node type says it is. It
// reports whether one knows the type.
func declaredCapabilities(nodeType models.NodeType, executors []extensions.NodeExecutor) ([]string, bool) {
	for _, exec := range executors {
		if declarer, ok := exec.(extensions.NodeKindDeclarer); ok {
			if caps, found := declarer.DeclaredCapabilities(string(nodeType)); found {
				return caps, true
			}
		}
	}
	return nil, false
}

// taskDeclaresInput reports whether the task's interface has the input port
// that an edge feeds. A task without an interface declares nothing.
func taskDeclaresInput(n models.Node) bool {
	_, ok := portValueFromInterface(effectiveNodeInterface(n), "inputs", "input")
	return ok
}

// withoutReferences returns the node without the settings whose value is known
// only when it runs, so that a save checks the others.
func withoutReferences(n models.Node) models.Node {
	config := make(map[string]any, len(n.Config))
	for key, value := range n.Config {
		if s, ok := value.(string); !ok || !strings.Contains(s, "${") {
			config[key] = value
		}
	}
	n.Config = config
	return n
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
	if n.Type == models.NodeTypeCall {
		// An edge into a call only orders it. The type decides, because the
		// SDKs declare a call as a source: it was one when they were released.
		return false
	}
	if len(n.Capabilities) > 0 {
		return slices.Contains(n.Capabilities, models.CapabilitySource)
	}
	if caps, found := declaredCapabilities(n.Type, executors); found {
		return slices.Contains(caps, models.CapabilitySource)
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
		return !taskDeclaresInput(n)
	case models.NodeTypeSourceFile, models.NodeTypeSourceAPI, models.NodeTypeSourceDB,
		models.NodeTypeDBT, models.NodeTypeMigrate:
		return true
	}
	return false
}

var datasetSchemaKinds = map[string]bool{
	"boolean": true, "int64": true, "float64": true, "decimal": true,
	"string": true, "bytes": true, "date": true, "timestamp": true,
	"duration": true, "json": true, "unknown": true, "enum": true,
	"array": true, "map": true, "record": true,
}

func datasetSchemaConfigErrors(raw any) []string {
	schema, ok := raw.(map[string]any)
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
	columns, ok := schema["columns"].([]any)
	if !ok {
		return append(errors, "dataset schema columns must be an array")
	}
	seen := map[string]bool{}
	for index, rawColumn := range columns {
		column, ok := rawColumn.(map[string]any)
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

func declaredSchemaColumns(raw any) ([]string, map[string]string, bool) {
	schema, ok := raw.(map[string]any)
	if !ok {
		return nil, nil, false
	}
	columns, ok := schema["columns"].([]any)
	if !ok {
		return nil, nil, false
	}
	names := make([]string, 0, len(columns))
	kinds := make(map[string]string, len(columns))
	for _, rawColumn := range columns {
		column, ok := rawColumn.(map[string]any)
		if !ok {
			return nil, nil, false
		}
		name, _ := column["name"].(string)
		typ, _ := column["type"].(map[string]any)
		kind, _ := typ["kind"].(string)
		if name == "" || kind == "" {
			return nil, nil, false
		}
		names = append(names, name)
		kinds[name] = kind
	}
	return names, kinds, true
}

func datasetTypeErrors(raw any, path string) []string {
	typ, ok := raw.(map[string]any)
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
		fields, ok := typ["fields"].([]any)
		if !ok {
			return []string{path + ".fields must be an array"}
		}
		var errors []string
		for index, rawField := range fields {
			field, ok := rawField.(map[string]any)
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

func decimalTypeErrors(typ map[string]any, path string) []string {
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

func schemaInteger(value any) (int, bool) {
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

func joinCollisionPolicyErrors(config map[string]any) []string {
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
func codeExecutionKeyErrors(config map[string]any) []string {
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
		tb, isMap := raw.(map[string]any)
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

func getStr(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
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
