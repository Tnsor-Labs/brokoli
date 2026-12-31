package models

import (
	"reflect"
	"testing"
)

func TestTaskBundlesOfAPipeline(t *testing.T) {
	step := func(id string, bundle any, inner ...Node) Node {
		n := Node{ID: id, Nodes: inner, Config: map[string]any{}}
		if bundle != nil {
			n.Config["task_bundle"] = bundle
		}
		return n
	}
	ref := func(digest, format string) map[string]any { return map[string]any{"digest": digest, "format": format} }

	p := Pipeline{Nodes: []Node{
		step("script", nil),
		step("a", ref("sha256:a", "task-bundle/1")),
		step("again", ref("sha256:a", "task-bundle/1")),
		step("group", nil, step("other format", ref("sha256:a", "task-bundle/v2")), step("inner group", nil, step("b", ref("sha256:b", "task-bundle/v2")))),
		step("no object", "sha256:c"),
		{ID: "no config"},
	}}
	want := []TaskBundleRef{{"sha256:a", "task-bundle/1"}, {"sha256:a", "task-bundle/v2"}, {"sha256:b", "task-bundle/v2"}, {}}
	if got := p.TaskBundles(); !reflect.DeepEqual(got, want) {
		t.Errorf("bundles %v, want %v", got, want)
	}
}
