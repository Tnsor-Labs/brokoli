package taskinterface

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
)

// ParameterDeclaration is a parsed parameter_declaration
// (docs/schema/task-interface-v1.json#/$defs/parameter_declaration).
type ParameterDeclaration struct {
	Type        Type
	Required    bool
	Default     any // nil means "no default declared" -- distinct from an explicit JSON null default
	HasDefault  bool
	Description string
	Sensitive   bool
}

// ParseParameterDeclaration decodes a parameter_declaration JSON object.
func ParseParameterDeclaration(raw any) (ParameterDeclaration, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return ParameterDeclaration{}, fmt.Errorf("taskinterface: parameter declaration is not an object: %T", raw)
	}
	typeRaw, ok := m["type"]
	if !ok {
		return ParameterDeclaration{}, fmt.Errorf("taskinterface: parameter declaration missing 'type'")
	}
	t, err := ParseType(typeRaw)
	if err != nil {
		return ParameterDeclaration{}, fmt.Errorf("taskinterface: parameter type: %w", err)
	}
	pd := ParameterDeclaration{Type: t}
	if required, ok := m["required"].(bool); ok {
		pd.Required = required
	}
	if def, ok := m["default"]; ok {
		pd.Default = def
		pd.HasDefault = true
	}
	pd.Description, _ = m["description"].(string)
	pd.Sensitive, _ = m["sensitive"].(bool)
	return pd, nil
}

var parameterNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func parseParameters(declarations map[string]any) (map[string]ParameterDeclaration, error) {
	parsed := make(map[string]ParameterDeclaration, len(declarations))
	for _, name := range slices.Sorted(maps.Keys(declarations)) {
		if !parameterNamePattern.MatchString(name) {
			return nil, fmt.Errorf("parameter %q: invalid name (ADR-032 section 3 rule 1)", name)
		}
		pd, err := ParseParameterDeclaration(declarations[name])
		if err != nil {
			return nil, fmt.Errorf("parameter %q: %w", name, err)
		}
		if pd.Required && pd.HasDefault {
			return nil, fmt.Errorf("parameter %q: required:true and default are mutually exclusive (ADR-032 section 3 rule 2)", name)
		}
		parsed[name] = pd
	}
	return parsed, nil
}

// ValidateParameters checks the declarations of a pipeline that is saved, and
// that each default is a value of its type. A default of null says that the
// parameter may be left out, so every type may have it.
func ValidateParameters(declarations map[string]any) error {
	parsed, err := parseParameters(declarations)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(parsed)) {
		pd := parsed[name]
		if pd.Default == nil {
			continue
		}
		if err := ValidateValue(pd.Default, pd.Type, "$."+name); err != nil {
			if pd.Sensitive {
				return fmt.Errorf("parameter %q: the default is not a valid %s", name, pd.Type.Kind)
			}
			return fmt.Errorf("parameter %q: the default does not fit its type: %w", name, err)
		}
	}
	return nil
}

// ResolveParameters implements ADR-032 section 3 rule 4/5: given a
// pipeline's raw 'parameters' declarations (as stored on
// models.Pipeline.Parameters or a task interface's local 'parameters')
// and a submitted run-request value object, it validates each submitted
// value against its declared type, applies declared defaults for
// parameters the caller omitted, and rejects both unknown submitted
// parameter names and missing required parameters -- all before a run is
// created, per that rule. The returned map has the declared parameters
// that have a value. A default is taken as it is: ValidateParameters
// checked it when the pipeline was saved, and one that was saved before
// that check must not stop a pipeline that runs.
//
// declarations is a raw map[string]any of parameter_declaration
// objects (the shape Pipeline.Parameters/Node.Interface already store);
// submitted is the run request's own JSON object of parameter values.
func ResolveParameters(declarations map[string]any, submitted map[string]any) (map[string]any, error) {
	parsed, err := parseParameters(declarations)
	if err != nil {
		return nil, err
	}

	for name := range submitted {
		if _, ok := parsed[name]; !ok {
			return nil, fmt.Errorf("unknown parameter %q", name)
		}
	}

	resolved := map[string]any{}
	for name, pd := range parsed {
		value, ok := submitted[name]
		if !ok {
			if pd.Required {
				return nil, fmt.Errorf("missing required parameter %q", name)
			}
			if pd.HasDefault {
				resolved[name] = pd.Default
			}
			continue
		}
		if err := ValidateValue(value, pd.Type, "$."+name); err != nil {
			return nil, fmt.Errorf("parameter %q: %w", name, err)
		}
		resolved[name] = value
	}
	return resolved, nil
}
