package taskinterface

import (
	"strings"
	"testing"
)

func mustParamDecls(t *testing.T, doc string) map[string]any {
	return mustJSON(t, doc).(map[string]any)
}

func TestResolveParameters_AppliesDefaultForOmittedOptional(t *testing.T) {
	decls := mustParamDecls(t, `{
		"threshold": {"type": {"kind": "float64"}, "required": false, "default": 0.5}
	}`)
	resolved, err := ResolveParameters(decls, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved["threshold"] != 0.5 {
		t.Errorf("expected default 0.5, got %v", resolved["threshold"])
	}
}

func TestResolveParameters_SubmittedValueOverridesDefault(t *testing.T) {
	decls := mustParamDecls(t, `{
		"threshold": {"type": {"kind": "float64"}, "required": false, "default": 0.5}
	}`)
	resolved, err := ResolveParameters(decls, map[string]any{"threshold": 0.9})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved["threshold"] != 0.9 {
		t.Errorf("expected submitted 0.9 to override default, got %v", resolved["threshold"])
	}
}

func TestResolveParameters_MissingRequired_Errors(t *testing.T) {
	decls := mustParamDecls(t, `{
		"region": {"type": {"kind": "string"}, "required": true}
	}`)
	if _, err := ResolveParameters(decls, map[string]any{}); err == nil {
		t.Fatal("expected an error for a missing required parameter")
	}
}

func TestResolveParameters_UnknownSubmittedParameter_Errors(t *testing.T) {
	decls := mustParamDecls(t, `{
		"region": {"type": {"kind": "string"}, "required": true}
	}`)
	_, err := ResolveParameters(decls, map[string]any{"region": "us-east", "surprise": true})
	if err == nil {
		t.Fatal("expected an error for an unknown submitted parameter")
	}
}

func TestResolveParameters_SubmittedValueFailsTypeValidation_Errors(t *testing.T) {
	decls := mustParamDecls(t, `{
		"threshold": {"type": {"kind": "float64"}, "required": true}
	}`)
	_, err := ResolveParameters(decls, map[string]any{"threshold": "not a number"})
	if err == nil {
		t.Fatal("expected an error for a value that fails type validation")
	}
}

func TestResolveParameters_RequiredAndDefault_RejectedAtDeclarationTime(t *testing.T) {
	decls := mustParamDecls(t, `{
		"threshold": {"type": {"kind": "float64"}, "required": true, "default": 0.5}
	}`)
	_, err := ResolveParameters(decls, map[string]any{"threshold": 0.5})
	if err == nil {
		t.Fatal("expected required:true + default to be rejected (ADR-032 section 3 rule 2)")
	}
}

func TestResolveParameters_InvalidParameterName_Rejected(t *testing.T) {
	decls := mustParamDecls(t, `{
		"1-not-an-identifier": {"type": {"kind": "string"}, "required": false}
	}`)
	if _, err := ResolveParameters(decls, map[string]any{}); err == nil {
		t.Fatal("expected an invalid parameter name to be rejected")
	}
}

func TestResolveParameters_OptionalWithNoDefaultAndNotSubmitted_Omitted(t *testing.T) {
	decls := mustParamDecls(t, `{
		"nickname": {"type": {"kind": "string"}, "required": false}
	}`)
	resolved, err := ResolveParameters(decls, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, present := resolved["nickname"]; present {
		t.Errorf("expected an optional parameter with no default and no submission to be entirely absent, got %v", resolved["nickname"])
	}
}

func TestResolveParameters_EmptyDeclarations_EmptySubmission_Fine(t *testing.T) {
	resolved, err := ResolveParameters(map[string]any{}, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resolved) != 0 {
		t.Errorf("expected an empty resolved map, got %v", resolved)
	}
}

func TestValidateParameters(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"none":              {`{}`, ""},
		"no default":        {`{"n": {"type": {"kind": "int64"}, "required": true}}`, ""},
		"fits":              {`{"n": {"type": {"kind": "int64"}, "default": 3}}`, ""},
		"whole number":      {`{"n": {"type": {"kind": "float64"}, "default": 1}}`, ""},
		"tagged":            {`{"n": {"type": {"kind": "decimal"}, "default": {"$bptd": "decimal", "value": "1.5"}}}`, ""},
		"null":              {`{"n": {"type": {"kind": "int64"}, "default": null}}`, ""},
		"text for a number": {`{"n": {"type": {"kind": "int64"}, "default": "x"}}`, `parameter "n": the default does not fit its type: $.n: expected`},
		"fraction":          {`{"n": {"type": {"kind": "int64"}, "default": 1.5}}`, `parameter "n": the default does not fit its type`},
		"largest":           {`{"n": {"type": {"kind": "int64"}, "default": {"$bptd": "int64", "value": "9223372036854775807"}}}`, ""},
		"too large":         {`{"n": {"type": {"kind": "int64"}, "default": {"$bptd": "int64", "value": "9223372036854775808"}}}`, `does not fit in 64 bits`},
		"in a list":         {`{"n": {"type": {"kind": "array", "items": {"kind": "int64"}}, "default": [1, "x"]}}`, `$.n[1]`},
		"out of range":      {`{"n": {"type": {"kind": "float64", "maximum": 1}, "default": 2}}`, `does not satisfy`},
		"first by name":     {`{"h": {"type": {"kind": "int64"}, "default": "x"}, "g": {"type": {"kind": "int64"}, "default": "x"}, "f": {"type": {"kind": "int64"}, "default": "x"}, "e": {"type": {"kind": "int64"}, "default": "x"}, "d": {"type": {"kind": "int64"}, "default": "x"}, "c": {"type": {"kind": "int64"}, "default": "x"}, "b": {"type": {"kind": "int64"}, "default": "x"}, "a": {"type": {"kind": "int64"}, "default": "x"}}`, `parameter "a"`},
		"no type":           {`{"n": {"default": 1}}`, `parameter "n"`},
		"unknown type":      {`{"n": {"type": {"kind": "integer"}, "default": 1}}`, `unrecognized type kind`},
		"name":              {`{"a b": {"type": {"kind": "int64"}}}`, `invalid name`},
		"secret":            {`{"n": {"type": {"kind": "enum", "values": ["a"]}, "sensitive": true, "default": "hunter2"}}`, `parameter "n": the default is not a valid enum`},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateParameters(mustParamDecls(t, tc.doc))
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the default of a sensitive parameter is in the error: %v", err)
			}
		})
	}
}

func TestResolveParameters_StoredDefaultIsNotChecked(t *testing.T) {
	got, err := ResolveParameters(mustParamDecls(t, `{"n": {"type": {"kind": "int64"}, "default": "x"}}`), nil)
	if err != nil || got["n"] != "x" {
		t.Fatalf("a pipeline that was saved with such a default no longer runs: %v, %v", got, err)
	}
}
