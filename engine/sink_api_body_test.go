package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestSinkBody_SubstituteRowsBuildsTheRequestBody(t *testing.T) {
	tmpl := map[string]interface{}{
		"records": "{{rows}}",
		"wrap":    map[string]interface{}{"inner": "{{rows}}"},
		"const":   "keep",
		"list":    []interface{}{"{{rows}}", "x"},
	}
	rows := []common.DataRow{{"id": float64(1)}, {"id": float64(2)}}

	got, err := json.Marshal(substituteSinkRows(tmpl, rows))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// json.Marshal sorts map keys, so this is deterministic.
	want := `{"const":"keep","list":[[{"id":1},{"id":2}],"x"],"records":[{"id":1},{"id":2}],"wrap":{"inner":[{"id":1},{"id":2}]}}`
	if string(got) != want {
		t.Fatalf("templated body =\n  %s\nwant\n  %s", got, want)
	}

	// With no template, the config path marshals the rows array directly;
	// substituteSinkRows is not involved, but confirm it leaves a plain value.
	if s := substituteSinkRows("plain", rows); s != "plain" {
		t.Fatalf("a non-placeholder string was changed: %v", s)
	}
}

func TestSinkBody_TemplateReferencesRows(t *testing.T) {
	yes := []interface{}{
		"{{rows}}",
		map[string]interface{}{"a": map[string]interface{}{"b": "{{rows}}"}},
		[]interface{}{"x", "{{rows}}"},
	}
	for _, tmpl := range yes {
		if !templateReferencesRows(tmpl) {
			t.Fatalf("templateReferencesRows(%v) = false, want true", tmpl)
		}
	}
	no := []interface{}{
		"rows",
		map[string]interface{}{"a": "static", "n": float64(3)},
		[]interface{}{"x", "y"},
	}
	for _, tmpl := range no {
		if templateReferencesRows(tmpl) {
			t.Fatalf("templateReferencesRows(%v) = true, want false", tmpl)
		}
	}
}

func TestSinkBody_ConfigReadsBodyTemplate(t *testing.T) {
	tmpl := map[string]interface{}{"records": "{{rows}}"}
	cfg, err := apiSinkConfigFrom(sinkNode("https://api.example.com", tmpl))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	if cfg.bodyTemplate == nil {
		t.Fatalf("body_template was not read into the sink config")
	}
	// Absent body_template leaves it nil (rows sent directly).
	cfg2, _ := apiSinkConfigFrom(sinkNode("https://api.example.com", nil))
	if cfg2.bodyTemplate != nil {
		t.Fatalf("absent body_template should leave bodyTemplate nil, got %v", cfg2.bodyTemplate)
	}
}

func TestValidate_SinkAPIBodyTemplateMustReferenceRows(t *testing.T) {
	// A template that never names the rows placeholder is refused.
	ve := ValidatePipeline(sinkAPIPipeline(map[string]interface{}{"meta": "static"}))
	if !strings.Contains(strings.Join(ve.Errors, "; "), "body_template does not reference") {
		t.Fatalf("expected a body_template refusal, got %v", ve.Errors)
	}
	// A template that references rows, and no template at all, are accepted.
	for _, tmpl := range []interface{}{map[string]interface{}{"records": "{{rows}}"}, nil} {
		ve := ValidatePipeline(sinkAPIPipeline(tmpl))
		for _, e := range ve.Errors {
			if strings.Contains(e, "body_template") {
				t.Fatalf("template %v should be accepted, got %q", tmpl, e)
			}
		}
	}
}
