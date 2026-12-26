package engine

import "fmt"

const executionProfileVersion = 1

// executionProfileErrors validates the language-neutral marker carried beside
// the already-expanded execution values. It deliberately does not prescribe
// profile names: SDKs may define organization-specific profiles as long as
// they emit the same versioned shape and explicit values.
func executionProfileErrors(config map[string]any) []string {
	raw, present := config["execution"]
	if !present {
		return nil
	}
	execution, ok := raw.(map[string]any)
	if !ok {
		return []string{"'execution' must be an object"}
	}
	markerRaw, present := execution["profile"]
	if !present {
		return nil
	}
	marker, ok := markerRaw.(map[string]any)
	if !ok {
		return []string{"'execution.profile' must be an object"}
	}
	var errors []string
	if version, ok := numericInt(marker["version"]); !ok || version != executionProfileVersion {
		errors = append(errors, fmt.Sprintf("'execution.profile.version' must be %d", executionProfileVersion))
	}
	if name, ok := marker["name"].(string); !ok || name == "" {
		errors = append(errors, "'execution.profile.name' is required")
	}
	if strict, present := marker["strict"]; present {
		if _, ok := strict.(bool); !ok {
			errors = append(errors, "'execution.profile.strict' must be boolean")
		}
		if strictExecution(config) {
			// Every run would fail on these.
			if idle := idleConcurrency(config); idle != "" {
				errors = append(errors, "strict execution profile sets "+idle)
			}
			_, paginated := config["pagination"].(map[string]any)
			if every, ok := execConfigInt(execution, "checkpoint_every"); ok && every > 0 && !paginated {
				errors = append(errors, fmt.Sprintf("strict execution profile sets checkpoint_every=%d, which has no effect without a pagination", every))
			}
		}
	}
	// A profile is only portable when it carries the complete effective policy.
	for _, key := range []string{"max_concurrency", "requests_per_second", "retry_scope", "checkpoint_every", "page_max_retries", "page_retry_backoff"} {
		if _, present := execution[key]; !present {
			errors = append(errors, fmt.Sprintf("profile must expand execution.%s explicitly", key))
		}
	}
	for _, key := range []string{"timeout", "max_retries", "retry_backoff", "retry_delay"} {
		if _, present := config[key]; !present {
			errors = append(errors, fmt.Sprintf("profile must expand %s explicitly", key))
		}
	}
	return errors
}

func numericInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), v == float64(int(v))
	default:
		return 0, false
	}
}

// idleConcurrency says why the max_concurrency of a source_api has no effect,
// and is empty when it has one. Only "offset" and "numbered" pages are fetched
// several at once: the other strategies find the next request in the response
// before it. A concurrency of one is what they do.
func idleConcurrency(config map[string]any) string {
	execution, _ := config["execution"].(map[string]any)
	n, ok := execConfigInt(execution, "max_concurrency")
	if !ok || n <= 1 {
		return ""
	}
	pagination, ok := config["pagination"].(map[string]any)
	if !ok {
		return fmt.Sprintf("max_concurrency=%d, which has no effect without a pagination", n)
	}
	switch strategy, _ := pagination["strategy"].(string); strategy {
	case "cursor", "next_link", "link_header":
		return fmt.Sprintf("max_concurrency=%d, which has no effect with the pagination strategy %q: each request needs the response before it", n, strategy)
	}
	return ""
}

func strictExecution(config map[string]any) bool {
	execution, _ := config["execution"].(map[string]any)
	marker, _ := execution["profile"].(map[string]any)
	strict, _ := marker["strict"].(bool)
	return strict
}
