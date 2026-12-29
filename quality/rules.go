package quality

import (
	"fmt"
	"math"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// RuleType identifies the kind of quality check.
type RuleType string

const (
	RuleNotNull   RuleType = "not_null"
	RuleUnique    RuleType = "unique"
	RuleMin       RuleType = "min"
	RuleMax       RuleType = "max"
	RuleRange     RuleType = "range"
	RuleRegex     RuleType = "regex"
	RuleRowCount  RuleType = "row_count"
	RuleTypeCheck RuleType = "type_check" // verify values parse as int/float/date/email
	RuleFreshness RuleType = "freshness"  // date column has values within N hours of now
	RuleNoBlank   RuleType = "no_blank"   // no empty strings (stricter than not_null)
)

// Check defines a single data quality assertion.
type Check struct {
	Column    string         `json:"column"`
	Rule      RuleType       `json:"rule"`
	Params    map[string]any `json:"params"`
	OnFailure string         `json:"on_failure"` // "block" or "warn"
}

// CheckResult contains the outcome of a single check.
type CheckResult struct {
	Check   Check  `json:"check"`
	Passed  bool   `json:"passed"`
	Message string `json:"message"`
	Value   any    `json:"value,omitempty"` // actual measured value
}

// measure is a check under way.
type measure struct {
	check Check
	// violates reports whether a value of the column breaks the rule. It is
	// nil for a check that looks at no values.
	violates   func(value any) (bool, error)
	violations int
	// message describes the outcome. Set it on every measure.
	message func(violations, rows int) string
	// invalid is a check that cannot run, and so does not pass.
	invalid bool
}

func (m *measure) result(rows int) CheckResult {
	result := CheckResult{Check: m.check, Message: m.message(m.violations, rows)}
	switch {
	case m.invalid:
	case m.check.Rule == RuleRowCount:
		result.Passed, result.Value = rowCountPasses(m.check, rows), rows
	default:
		result.Passed, result.Value = m.violations == 0, m.violations
	}
	return result
}

// newMeasure starts a check. See NewChecker for keyMemory.
func newMeasure(check Check, keyMemory int64) *measure {
	switch check.Rule {
	case RuleNotNull:
		return counted(check, "null values found", func(v any) bool { return v == nil || v == "" })
	case RuleUnique:
		return checkUnique(check, keyMemory)
	case RuleMin:
		low := getParamFloat(check.Params, "min", 0)
		return counted(check, fmt.Sprintf("values below min %.2f", low), func(v any) bool {
			f, ok := toFloat(v)
			return ok && f < low
		})
	case RuleMax:
		high := getParamFloat(check.Params, "max", 0)
		return counted(check, fmt.Sprintf("values above max %.2f", high), func(v any) bool {
			f, ok := toFloat(v)
			return ok && f > high
		})
	case RuleRange:
		return checkRange(check)
	case RuleRegex:
		return checkRegex(check)
	case RuleRowCount:
		return &measure{check: check, message: func(_, rows int) string { return rowCountMessage(check, rows) }}
	case RuleTypeCheck:
		return checkTypeCheck(check)
	case RuleFreshness:
		return checkFreshness(check)
	case RuleNoBlank:
		return checkNoBlank(check)
	default:
		return invalid(check, "unknown rule: %s", check.Rule)
	}
}

// invalid is a check that cannot run. A gate that can never fail is a mistake
// in the check and not a pass.
func invalid(check Check, format string, args ...any) *measure {
	message := fmt.Sprintf(format, args...)
	return &measure{check: check, invalid: true, message: func(int, int) string { return message }}
}

// counted is a check that no value breaks the rule. what is said of those that
// do.
func counted(check Check, what string, violates func(any) bool) *measure {
	return &measure{
		check:    check,
		violates: func(v any) (bool, error) { return violates(v), nil },
		message: func(violations, _ int) string {
			return fmt.Sprintf("column %q: %d %s", check.Column, violations, what)
		},
	}
}

func checkUnique(check Check, keyMemory int64) *measure {
	m := counted(check, "duplicate values found", nil)
	seen := common.NewKeySet(keyMemory)
	m.violates = func(v any) (bool, error) {
		added, err := seen.Add(fmt.Sprintf("%v", v))
		return !added, err
	}
	return m
}

func checkRange(check Check) *measure {
	// An omitted bound means "unbounded on that side", not zero. Both
	// used to default to 0, which quietly inverted every one-sided
	// check: {"rule":"range","params":{"min":0}} on a revenue column
	// read as [0, 0] and flagged every positive row as a violation. A
	// quality gate that reports the opposite of what it was asked is
	// worse than no gate, so the bounds are now explicit.
	_, hasMin := check.Params["min"]
	_, hasMax := check.Params["max"]
	if !hasMin && !hasMax {
		return invalid(check, "range check requires a 'min' and/or 'max' param")
	}
	low := getParamFloat(check.Params, "min", math.Inf(-1))
	high := getParamFloat(check.Params, "max", math.Inf(1))
	return counted(check, "values outside range "+describeBounds(low, high), func(v any) bool {
		f, ok := toFloat(v)
		return ok && (f < low || f > high)
	})
}

// describeBounds renders a range for humans, leaving an unbounded side
// open rather than printing an infinity.
func describeBounds(minVal, maxVal float64) string {
	switch {
	case math.IsInf(minVal, -1) && math.IsInf(maxVal, 1):
		return "(unbounded)"
	case math.IsInf(minVal, -1):
		return fmt.Sprintf("<= %.2f", maxVal)
	case math.IsInf(maxVal, 1):
		return fmt.Sprintf(">= %.2f", minVal)
	default:
		return fmt.Sprintf("[%.2f, %.2f]", minVal, maxVal)
	}
}

func checkRegex(check Check) *measure {
	pattern, _ := check.Params["pattern"].(string)
	if pattern == "" {
		return invalid(check, "regex check requires 'pattern' param")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return invalid(check, "invalid regex: %v", err)
	}
	return counted(check, fmt.Sprintf("values don't match pattern %q", pattern), func(v any) bool {
		return !re.MatchString(fmt.Sprintf("%v", v))
	})
}

// rowCountBounds are the bounds of a row_count check. 0 is no bound.
func rowCountBounds(check Check) (low, high int) {
	return int(getParamFloat(check.Params, "min", 0)), int(getParamFloat(check.Params, "max", 0))
}

func rowCountPasses(check Check, rows int) bool {
	low, high := rowCountBounds(check)
	return rows >= low && (high <= 0 || rows <= high)
}

func rowCountMessage(check Check, rows int) string {
	low, high := rowCountBounds(check)
	switch {
	case high > 0 && rows > high:
		return fmt.Sprintf("row count %d exceeds maximum %d", rows, high)
	case rows < low:
		return fmt.Sprintf("row count %d below minimum %d", rows, low)
	default:
		return fmt.Sprintf("row count: %d", rows)
	}
}

// checkTypeCheck checks that the values of a column parse as the type in the
// param "expected_type": "int", "float", "date" or "email". Nulls and empty
// values pass: not_null is there for those.
func checkTypeCheck(check Check) *measure {
	expected, _ := check.Params["expected_type"].(string)
	if expected == "" {
		expected = "int"
	}
	m := counted(check, "", func(v any) bool {
		if v == nil {
			return false
		}
		s := fmt.Sprintf("%v", v)
		if s == "" {
			return false
		}
		var err error
		switch expected {
		case "int", "integer":
			_, err = strconv.Atoi(s)
		case "float", "number":
			_, err = strconv.ParseFloat(s, 64)
		case "date":
			_, ok := parseTime(s, dateLayouts)
			return !ok
		case "email":
			_, err = mail.ParseAddress(s)
		}
		return err != nil
	})
	m.message = func(violations, rows int) string {
		return fmt.Sprintf("type_check(%s) on %q: %d/%d values are valid %s", expected, check.Column, rows-violations, rows, expected)
	}
	return m
}

var (
	dateLayouts      = []string{time.RFC3339, "2006-01-02", "2006-01-02T15:04:05", "01/02/2006", "02-Jan-2006"}
	freshnessLayouts = []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02", "2006-01-02 15:04:05"}
)

func parseTime(s string, layouts []string) (time.Time, bool) {
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// checkFreshness checks that no date of a column is older than the param
// "max_hours", which is 24 when it is not given.
func checkFreshness(check Check) *measure {
	maxHours := getParamFloat(check.Params, "max_hours", 24)
	if !(maxHours > 0) {
		maxHours = 24
	}
	now, latest := time.Now(), time.Time{}
	m := counted(check, "", func(v any) bool {
		if v == nil {
			return false
		}
		t, ok := parseTime(fmt.Sprintf("%v", v), freshnessLayouts)
		if !ok {
			return false
		}
		if t.After(latest) {
			latest = t
		}
		return now.Sub(t).Hours() > maxHours
	})
	m.message = func(stale, _ int) string {
		newest := "none"
		if !latest.IsZero() {
			newest = latest.Format(time.RFC3339)
		}
		return fmt.Sprintf("freshness(%s, max %.0fh) on %q: %d stale values, latest=%s", check.Column, maxHours, check.Column, stale, newest)
	}
	return m
}

// checkNoBlank checks that no value is null or only spaces, which is stricter
// than not_null.
func checkNoBlank(check Check) *measure {
	m := counted(check, "", func(v any) bool {
		return v == nil || strings.TrimSpace(fmt.Sprintf("%v", v)) == ""
	})
	m.message = func(blank, rows int) string {
		return fmt.Sprintf("no_blank on %q: %d/%d values are non-blank", check.Column, rows-blank, rows)
	}
	return m
}

func getParamFloat(params map[string]any, key string, defaultVal float64) float64 {
	if v, ok := params[key]; ok {
		if f, ok := toFloat(v); ok {
			return f
		}
	}
	return defaultVal
}

func toFloat(v any) (float64, bool) {
	if text, ok := v.(string); ok {
		f, err := strconv.ParseFloat(text, 64)
		return f, err == nil
	}
	return common.Float64(v)
}
