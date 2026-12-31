package models_test

// Validates every models.NodeTypeInterfaces entry against
// docs/schema/task-interface-v1.json (ADR-032). A typo in one of the
// JSON literals in models/node_interfaces.go fails here, not silently
// at deploy time -- these documents are exposed via GET
// /api/capabilities and consulted by engine/validate.go's assignability
// check, and are meant to be genuinely valid task interfaces, not
// merely well-formed JSON.
//
// compileTaskInterfaceSchema (task_interface_schema_test.go, same
// package) is reused here.

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestNodeTypeInterfacesValidateAgainstSchema(t *testing.T) {
	sch := compileTaskInterfaceSchema(t)
	if len(models.NodeTypeInterfaces) == 0 {
		t.Fatal("models.NodeTypeInterfaces is empty -- this contract check is running against nothing")
	}
	for nodeType, iface := range models.NodeTypeInterfaces {
		t.Run(string(nodeType), func(t *testing.T) {
			data, err := json.Marshal(iface)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("reparse: %v", err)
			}
			if err := sch.Validate(inst); err != nil {
				t.Errorf("NodeTypeInterfaces[%s] is not a valid task interface:\n%v", nodeType, err)
			}
		})
	}
}

// Every node type has an interface, or a reason in the comment on
// NodeTypeInterfaces why it has none. A new one that has neither fails here.
func TestEveryNodeTypeHasAnInterfaceOrAReason(t *testing.T) {
	excluded := []models.NodeType{
		models.NodeTypeSourceAPI, models.NodeTypeJoin, models.NodeTypeDBT,
		models.NodeTypeWait, models.NodeTypeSQLGenerate, models.NodeTypeCode,
		models.NodeTypeBash, models.NodeTypeTask, models.NodeTypeGroup,
		models.NodeTypeProject, models.NodeTypeAggregate, models.NodeTypeFilter,
		models.NodeTypeCall, models.NodeTypeApplyPipelines,
	}
	for _, nodeType := range models.AllNodeTypes {
		_, has := models.NodeTypeInterfaces[nodeType]
		if has == slices.Contains(excluded, nodeType) {
			t.Errorf("%s: has an interface: %v. It needs one, or a place in this list and a reason in models/node_interfaces.go, and not both", nodeType, has)
		}
	}
}
