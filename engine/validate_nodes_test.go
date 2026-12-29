package engine

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
)

// asked is an executor whose value cannot be a map key, which is allowed.
type asked struct {
	types    []string
	seen     *[]extensions.NodeConfig
	problems []extensions.NodeProblem
	err      error
}

func (asked) Name() string { return "asked" }
func (asked) Execute(extensions.ExecutionContext) (*extensions.ExecutionResult, error) {
	return nil, errors.New("validation must not run a node")
}
func (a asked) CanHandle(t string) bool {
	for _, own := range a.types {
		if own == t {
			return true
		}
	}
	return false
}
func (a asked) ValidatesNodes(t string) bool { return t != "acme_old" }
func (a asked) ValidateNodes(_ context.Context, nodes []extensions.NodeConfig) ([]extensions.NodeProblem, error) {
	*a.seen = append(*a.seen, nodes...)
	return a.problems, a.err
}

func TestNodesAreAskedAboutWhereTheyWouldRun(t *testing.T) {
	p := &models.Pipeline{Nodes: []models.Node{
		{ID: "a", Type: "acme_job", Name: "Load", Config: map[string]any{"job": "${param.job}"}},
		{ID: "old", Type: "acme_old", Name: "Old"},
		{ID: "g", Type: models.NodeTypeGroup, Name: "Each", Nodes: []models.Node{{ID: "in", Type: "acme_job", Name: "Inner"}}},
		{ID: "f", Type: "source_file", Name: "File"},
	}}
	var first, second []extensions.NodeConfig
	executors := []extensions.NodeExecutor{
		nil,
		asked{types: []string{"acme_job", "acme_old"}, seen: &first, err: errors.New("the plugin broke"), problems: []extensions.NodeProblem{
			{NodeID: "in", Message: "no such job"},
			{NodeID: "a", Message: "it is old", Warning: true},
			{NodeID: "who", Message: "about nothing we know"},
		}},
		asked{types: []string{"acme_job"}, seen: &second},
	}
	q := QuestionsAbout(p, executors...)
	if !q.Any() {
		t.Fatal("there is nothing to ask")
	}
	errs, warnings := q.Ask(t.Context())
	if want := []extensions.NodeConfig{
		{ID: "a", Name: "Load", Type: "acme_job", Config: map[string]any{"job": "${param.job}"}},
		{ID: "in", Name: "Inner", Type: "acme_job"},
	}; !reflect.DeepEqual(first, want) {
		t.Errorf("asked about %+v, want %+v", first, want)
	}
	if second != nil {
		t.Errorf("an executor that would not run them was asked about %+v", second)
	}
	if want := []string{`Node "Inner" (in): no such job`, "about nothing we know"}; !reflect.DeepEqual(errs, want) {
		t.Errorf("errors %q, want %q", errs, want)
	}
	if want := []string{`Node "Load" (a): it is old`, "Some nodes could not be validated: the plugin broke"}; !reflect.DeepEqual(warnings, want) {
		t.Errorf("warnings %q, want %q", warnings, want)
	}
	if QuestionsAbout(&models.Pipeline{Nodes: p.Nodes[1:2]}, executors...).Any() {
		t.Error("a type that cannot be validated is asked about")
	}
}
