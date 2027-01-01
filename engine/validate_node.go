package engine

import (
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/fetchers"
	"github.com/Tnsor-Labs/brokoli/quality/contractgate"
)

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
		r := NodeValidationResult{NodeID: n.ID, NodeName: n.Name, Warnings: append(nodeWarnings(n), credentialWarnings(n)...)}
		for _, problem := range checkNode(n).problems {
			r.Errors = append(r.Errors, problem.text)
		}
		validateFileStorage(n, writtenHere, &r)
		if len(r.Errors) > 0 || len(r.Warnings) > 0 {
			results = append(results, r)
		}
	}
	return results
}

// nodeCheck collects what is wrong with one node on its own, whatever it is
// connected to. Saving a pipeline, starting a run and the per-node view all
// use it. They had a list of checks each, and a check added to one was
// missing from the other: a node could look sound until it was saved.
type nodeCheck struct {
	node     models.Node
	problems []nodeProblem
}

type nodeProblem struct {
	text string
	// named says that the text names the node already.
	named bool
}

// add takes problems that do not name the node.
func (c *nodeCheck) add(texts ...string) {
	for _, text := range texts {
		c.problems = append(c.problems, nodeProblem{text: text})
	}
}

// addNamed takes problems that name the node.
func (c *nodeCheck) addNamed(texts ...string) {
	for _, text := range texts {
		c.problems = append(c.problems, nodeProblem{text: text, named: true})
	}
}

func (c *nodeCheck) addError(err error) {
	if err != nil {
		c.add(err.Error())
	}
}

func (c *nodeCheck) addNamedError(err error) {
	if err != nil {
		c.addNamed(err.Error())
	}
}

// require takes the config keys the node needs one of.
func (c *nodeCheck) require(keys ...string) {
	for _, key := range keys {
		if getStr(c.node.Config, key) != "" {
			return
		}
	}
	c.add(fmt.Sprintf("'%s' is required for %s", strings.Join(keys, "' or '"), c.node.Type))
}

// schema checks a declared schema under key, if there is one.
func (c *nodeCheck) schema(key string) {
	if raw := c.node.Config[key]; raw != nil {
		for _, text := range datasetSchemaConfigErrors(raw) {
			c.add(key + ": " + text)
		}
	}
}

// addTo adds the problems to a pipeline's, where each names its node.
func (c *nodeCheck) addTo(ve *ValidationError) {
	for _, problem := range c.problems {
		if problem.named {
			ve.Add(problem.text)
			continue
		}
		ve.Add(fmt.Sprintf("Node %q: %s", c.node.Name, problem.text))
	}
}

func checkNode(n models.Node) *nodeCheck {
	c := &nodeCheck{node: n}
	c.addError(nodeTypeDisabledError(n.Type))
	c.addNamedError(mapUnsupportedError(n))
	c.schema("schema")

	switch n.Type {
	case models.NodeTypeSourceFile:
		c.require("path")
		c.add(filePickErrors(n)...)
		c.add(fileArchiveErrors(n)...)
	case models.NodeTypeSourceAPI:
		c.require("url")
		// Empty means "rest". Any other must be one this build can fetch.
		if st := getStr(n.Config, "source_type"); st != "" && !fetchers.SourceTypeSupported(st) {
			c.add(fmt.Sprintf("source_type %q is not supported; supported source types: %s", st, strings.Join(fetchers.SupportedSourceTypes(), ", ")))
		}
		c.add(executionProfileErrors(n.Config)...)
		c.addNamed(mappedAPIErrors(n)...)
	case models.NodeTypeSourceDB:
		c.require("uri", "conn_id")
		c.require("query")
		c.addNamed(mappedSourceErrors(n)...)
		c.positions("query")
	case models.NodeTypeMigrate:
		c.addError(earlyWriteRefusal(n))
		c.positions("source_query")
		c.add(migratePartitionErrors(n.Config)...)
		c.incrementalMigrate()
	case models.NodeTypeDBT:
		c.addError(dbtCommandError(getStr(withoutReferences(n).Config, "command")))
	case models.NodeTypeCode:
		if _, isBundle := n.Config["task_bundle"]; !isBundle {
			c.require("script")
		}
		c.add(codeExecutionKeyErrors(n.Config)...)
		if text := codeScriptParamError(n.Config); text != "" {
			c.add(text)
		}
		_, err := codeInputAs(n.Config)
		c.addNamedError(err)
		c.schema("output_schema")
		if nodeHasExpansion(n) {
			_, err := parseExpansionConfig(n)
			c.addNamedError(err)
		}
	case models.NodeTypeTask:
		_, err := taskBundleV2Reference(n.Config)
		c.addError(err)
		_, err = taskInputAs(n.Config)
		c.addNamedError(err)
		c.addNamed(mappedTaskErrors(n)...)
	case models.NodeTypeBash:
		c.add(bashConfigErrors(n.Config)...)
	case models.NodeTypeCall:
		c.addNamed(callNodeErrors(n)...)
	case models.NodeTypeGroup:
		c.addNamed(mappedGroupErrors(n)...)
	case models.NodeTypeTransform:
		c.add(transformRuleErrors(n)...)
	case models.NodeTypeContractGate:
		if raw, ok := n.Config["contract"]; !ok {
			c.add("'contract' is required for contract_gate")
		} else if _, err := contractgate.DecodeContract(raw); err != nil {
			c.add(fmt.Sprintf("invalid contract_gate contract: %s", err))
		}
	case models.NodeTypeJoin:
		c.add(joinCollisionPolicyErrors(n.Config)...)
	case models.NodeTypeUnion:
		if mode := getStr(n.Config, "mode"); mode != "" && mode != "union" {
			c.add(fmt.Sprintf("union only supports mode=\"union\" (got %q)", mode))
		}
	case models.NodeTypeDatasetMap, models.NodeTypeDatasetFilter:
		if text := functionRefConfigError(n.Config, string(n.Type)); text != "" {
			c.add(text)
		}
	case models.NodeTypeSQLGenerate:
		c.require("table")
	case models.NodeTypeSinkFile:
		c.require("path")
		c.addNamed(sinkFileErrors(withoutReferences(n))...)
		c.addNamed(mappedSinkErrors(n)...)
	case models.NodeTypeSinkDB:
		c.require("uri", "conn_id")
		c.addError(earlyWriteRefusal(n))
		c.addNamed(mappedSinkErrors(n)...)
	case models.NodeTypeSinkAPI:
		// The template would be sent without the rows.
		if body := n.Config["body_template"]; body != nil && !templateReferencesRows(body) {
			c.add(fmt.Sprintf("body_template does not reference %s, so every row would be dropped; put %s where the batch rows should go", sinkRowsPlaceholder, sinkRowsPlaceholder))
		}
		c.addNamed(mappedSinkErrors(n)...)
	}
	return c
}

// positions checks where the SQL under key refers to parameters.
func (c *nodeCheck) positions(key string) {
	for _, text := range sqlParamPositionErrors(getStr(c.node.Config, key)) {
		c.add(fmt.Sprintf("'%s': %s", key, text))
	}
}

func (c *nodeCheck) incrementalMigrate() {
	config := c.node.Config
	if !boolConfig(config["incremental"]) {
		return
	}
	switch cursor := getStr(config, "cursor_column"); {
	case cursor == "":
		c.add("incremental migrate requires 'cursor_column'")
	case !cursorIdentifier.MatchString(cursor):
		c.add(fmt.Sprintf("cursor_column %q must be a simple column name", cursor))
	}
	if !strings.EqualFold(getStr(config, "mode"), ModeUpsert) {
		c.add("incremental migrate requires mode=upsert so re-read rows are not duplicated")
	}
	if len(configStringSlice(config["key_columns"])) == 0 {
		c.add("incremental migrate requires key_columns")
	}
}

// nodeWarnings are the settings a node leaves to a default that its author
// may not expect. The pipeline runs.
func nodeWarnings(n models.Node) []string {
	unset := func(key, fallback string) []string {
		if getStr(n.Config, key) != "" {
			return nil
		}
		return []string{fmt.Sprintf("'%s' not set, defaults to %s", key, fallback)}
	}
	switch n.Type {
	case models.NodeTypeSourceAPI:
		return unset("method", "GET")
	case models.NodeTypeSQLGenerate:
		return unset("dialect", "generic")
	case models.NodeTypeJoin:
		return unset("join_type", "inner")
	case models.NodeTypeTransform:
		rules, isList := n.Config["rules"].([]any)
		if n.Config["rules"] == nil || isList && len(rules) == 0 {
			return []string{"no transform rules defined"}
		}
	}
	return nil
}
