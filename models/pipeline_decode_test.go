package models

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// A whole number that a float64 cannot hold stays what it is in the config of a
// step, and every other number is a float64, which the code that reads a config
// expects.
func TestAConfigKeepsALargeWholeNumber(t *testing.T) {
	const doc = `{"id":"g","type":"group","config":{"big":9007199254740993,"edge":9007199254740991,"n":5,"list":[{"id":-1234567890123456789}],"top":18446744073709551615,"f":1.5,"e":1e300},
		"nodes":[{"id":"a","type":"code","config":{"id":1234567890123456789}}]}`
	var n Node
	if err := json.Unmarshal([]byte(doc), &n); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"big": int64(9007199254740993), "edge": 9007199254740991.0, "n": 5.0, "list": []any{map[string]any{"id": int64(-1234567890123456789)}},
		"top": uint64(18446744073709551615), "f": 1.5, "e": 1e300}
	if !reflect.DeepEqual(n.Config, want) {
		t.Errorf("config %#v\nwant   %#v", n.Config, want)
	}
	if got := n.Nodes[0].Config["id"]; got != int64(1234567890123456789) {
		t.Errorf("in the step of a group the id is %v (%T)", got, got)
	}
	if n.ID != "g" || n.Type != NodeTypeGroup || n.Nodes[0].ID != "a" {
		t.Errorf("the rest of the step is lost: %+v", n)
	}
	out, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"big":9007199254740993`) {
		t.Errorf("written as %s", out)
	}

	if err := json.Unmarshal([]byte(`{"id":"a","config":{"n":1e999,"id":9007199254740993}}`), &n); err == nil {
		t.Error("a number that no float64 holds is accepted")
	}
}

func TestDecodePipelineStrictRefuses(t *testing.T) {
	for doc, want := range map[string]string{
		`{"name":"p","nodez":[]}`:                                                        `unknown field "nodez"`,
		`{"name":"p","nodes":[{"id":"a","colour":"red"}]}`:                               `unknown field "colour"`,
		`{"name":"p","nodes":[{"id":"a","position":{"z":1}}]}`:                           `unknown field "z"`,
		`{"name":"p","nodes":[{"id":"g","nodes":[{"id":"a","nodes":[{"colour":1}]}]}]}`:  `unknown field "colour"`,
		`{"name":"p","nodes":[{"id":"g","edges":[{"from":"a","to":"b","colour":"x"}]}]}`: `unknown field "colour"`,
		`{"name":"p","nodes":[{"id":"a","config":"text"}]}`:                              `cannot be a string`,
		`{"name":"p","nodes":[{"id":5}]}`:                                                `field "nodes.id" cannot be a number`,
		`{"name":"p","nodes":`:                                                           `invalid JSON`,
	} {
		if _, err := DecodePipelineStrict(strings.NewReader(doc)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s\n got %v\nwant %s", doc, err, want)
		}
	}
	p, err := DecodePipelineStrict(strings.NewReader(`{"name":"p","extensions":{"x":1},"nodes":[{"id":"a","type":"code","name":"n","config":{"anything":1},"position":{"x":1,"y":2}}],"edges":[]}`))
	if err != nil || p.Nodes[0].Position.Y != 2 || p.Nodes[0].Config["anything"] != 1.0 {
		t.Errorf("%+v, %v", p, err)
	}
}
