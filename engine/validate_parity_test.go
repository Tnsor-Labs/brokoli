package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A pipeline that cannot be saved must not look sound in the per-node view,
// and the other way round. Both go through checkNode. They had a list of
// checks each, and several of those below were missing from one of the two.
//
// There is a row for every check in checkNode.
func TestSavingAndThePerNodeViewRefuseTheSameConfigs(t *testing.T) {
	t.Setenv(DisabledNodeTypesEnv, "notify")
	type config = map[string]any
	mapped := config{"over": "src"}
	item := "${item.id}"

	for _, tc := range []struct {
		typ    models.NodeType
		config config
		want   string
	}{
		{models.NodeTypeNotify, config{}, "notify nodes are disabled"},
		{models.NodeTypeJoin, config{"map": mapped}, "'map' is not supported on join nodes"},
		{models.NodeTypeTransform, config{"schema": "text"}, "schema: "},

		{models.NodeTypeSourceFile, config{}, "'path' is required for source_file"},
		{models.NodeTypeSourceFile, config{"path": "a_*.csv", "pick": "best"}, "pick"},
		{models.NodeTypeSourceFile, config{"path": "a.csv", "after_read": "gone"}, "after_read"},
		{models.NodeTypeSourceAPI, config{}, "'url' is required for source_api"},
		{models.NodeTypeSourceAPI, config{"url": "https://x.test", "source_type": "gopher"}, `source_type "gopher" is not supported`},
		{models.NodeTypeSourceAPI, config{"url": "https://x.test", "execution": "fast"}, "'execution' must be an object"},
		{models.NodeTypeSourceAPI, config{"url": "https://x.test/" + item}, "only available in a node with a 'map' block"},
		{models.NodeTypeSourceDB, config{"query": "SELECT 1"}, "'uri' or 'conn_id' is required for source_db"},
		{models.NodeTypeSourceDB, config{"conn_id": "c"}, "'query' is required for source_db"},
		{models.NodeTypeSourceDB, config{"conn_id": "c", "query": "SELECT " + item}, "only available in a node with a 'map' block"},
		{models.NodeTypeSourceDB, config{"conn_id": "c", "query": "SELECT 'a ${param.x} b'"}, "'query': "},

		{models.NodeTypeMigrate, config{"dest_uri": "snowflake://u@a/d", "mode": "upsert"}, "Snowflake connections are query-only"},
		{models.NodeTypeMigrate, config{"source_query": "SELECT 'a ${param.x} b'"}, "'source_query': "},
		{models.NodeTypeMigrate, config{"partition": "id"}, "partition"},
		{models.NodeTypeMigrate, config{"incremental": true, "mode": "upsert", "key_columns": []any{"id"}}, "requires 'cursor_column'"},
		{models.NodeTypeMigrate, config{"incremental": true, "cursor_column": "a b"}, `cursor_column "a b" must be a simple column name`},
		{models.NodeTypeMigrate, config{"incremental": true, "cursor_column": "at", "key_columns": []any{"id"}}, "requires mode=upsert"},
		{models.NodeTypeMigrate, config{"incremental": true, "cursor_column": "at", "mode": "upsert"}, "requires key_columns"},

		{models.NodeTypeDBT, config{"command": "destroy"}, `unsupported command "destroy"`},
		{models.NodeTypeCode, config{}, "'script' is required for code"},
		{models.NodeTypeCode, config{"script": "x = 1", "timeout": -1.0}, "'timeout' must be a positive number"},
		{models.NodeTypeCode, config{"script": "x = '${param.x}'"}, "not substituted in code"},
		{models.NodeTypeCode, config{"script": "x = 1", "output_schema": "text"}, "output_schema: "},
		{models.NodeTypeCode, config{"script": "x = 1", "map": config{"over": ""}}, "over"},
		{models.NodeTypeTask, config{}, "requires 'task_bundle'"},
		{models.NodeTypeTask, config{"map": mapped}, "declares no input port"},
		{models.NodeTypeBash, config{}, "'command' is required"},
		{models.NodeTypeCall, config{}, "pipeline"},
		{models.NodeTypeGroup, config{"map": mapped}, "needs at least one inner node"},

		{models.NodeTypeTransform, config{"rules": []any{config{"type": "sort"}}}, "sort requires columns list"},
		{models.NodeTypeContractGate, config{}, "'contract' is required for contract_gate"},
		{models.NodeTypeContractGate, config{"contract": "text"}, "invalid contract_gate contract"},
		{models.NodeTypeJoin, config{"collision_policy": 1.0}, "'collision_policy' must be a string"},
		{models.NodeTypeUnion, config{"mode": "zip"}, `(got "zip")`},
		{models.NodeTypeDatasetMap, config{}, "'function' reference is required for dataset_map"},
		{models.NodeTypeDatasetFilter, config{}, "'function' reference is required for dataset_filter"},

		{models.NodeTypeSQLGenerate, config{}, "'table' is required for sql_generate"},
		{models.NodeTypeSinkFile, config{}, "'path' is required for sink_file"},
		{models.NodeTypeSinkFile, config{"path": "a", "format": "docx"}, `cannot write the format "docx"`},
		{models.NodeTypeSinkFile, config{"path": item}, "only available in a node with a 'map' block"},
		{models.NodeTypeSinkDB, config{}, "'uri' or 'conn_id' is required for sink_db"},
		{models.NodeTypeSinkDB, config{"uri": "snowflake://u@a/d", "mode": "upsert"}, "Snowflake connections are query-only"},
		{models.NodeTypeSinkDB, config{"conn_id": "c", "table": item}, "only available in a node with a 'map' block"},
		{models.NodeTypeSinkAPI, config{"url": "https://x.test", "body_template": config{"a": 1}}, "every row would be dropped"},
		{models.NodeTypeSinkAPI, config{"url": "https://x.test/" + item}, "only available in a node with a 'map' block"},
	} {
		t.Run(string(tc.typ)+": "+tc.want, func(t *testing.T) {
			node := models.Node{ID: "n", Type: tc.typ, Name: "N", Config: tc.config}
			pipe := &models.Pipeline{ID: "p", Name: "p", Nodes: []models.Node{
				{ID: "src", Type: models.NodeTypeSourceFile, Name: "Src", Config: config{"path": "rows.csv"}}, node},
				Edges: []models.Edge{{From: "src", To: "n"}}}

			names := func(text string) bool { return strings.Contains(text, tc.want) }
			if ve := ValidatePipeline(pipe); !slices.ContainsFunc(ve.Errors, func(text string) bool {
				return names(text) && strings.Contains(strings.ToLower(text), "node ")
			}) {
				t.Errorf("saving did not refuse it with %q, naming the node: %q", tc.want, ve.Errors)
			}
			if got := nodeErrors(t, node); !slices.ContainsFunc(got, names) {
				t.Errorf("the per-node view did not report %q: %q", tc.want, got)
			}
		})
	}
}

func TestNodeWarningsNameTheDefaultInUse(t *testing.T) {
	for _, tc := range []struct {
		typ         models.NodeType
		unset, set  map[string]any
		wantWarning string
	}{
		{models.NodeTypeSourceAPI, nil, map[string]any{"method": "POST"}, "'method' not set, defaults to GET"},
		{models.NodeTypeSQLGenerate, nil, map[string]any{"dialect": "mysql"}, "'dialect' not set, defaults to generic"},
		{models.NodeTypeJoin, nil, map[string]any{"join_type": "left"}, "'join_type' not set, defaults to inner"},
		{models.NodeTypeTransform, nil, map[string]any{"rules": []any{map[string]any{"type": "sort"}}}, "no transform rules defined"},
		{models.NodeTypeTransform, map[string]any{"rules": []any{}}, nil, "no transform rules defined"},
	} {
		if got := nodeWarnings(models.Node{Type: tc.typ, Config: tc.unset}); !slices.Equal(got, []string{tc.wantWarning}) {
			t.Errorf("%s with %v: %q, want %q", tc.typ, tc.unset, got, tc.wantWarning)
		}
		if tc.set == nil {
			continue
		}
		if got := nodeWarnings(models.Node{Type: tc.typ, Config: tc.set}); len(got) != 0 {
			t.Errorf("%s with %v: %q, want none", tc.typ, tc.set, got)
		}
	}
}
