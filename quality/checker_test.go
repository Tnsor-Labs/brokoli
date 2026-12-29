package quality

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// runCheck runs one check over a dataset.
func runCheck(check Check, ds *common.DataSet) CheckResult {
	checker := NewChecker([]Check{check}, 0)
	if err := checker.Add(ds.Rows); err != nil {
		return CheckResult{Check: check, Message: err.Error()}
	}
	return checker.Results()[0]
}

func testDataset() *common.DataSet {
	return &common.DataSet{
		Columns: []string{"id", "name", "amount", "email"},
		Rows: []common.DataRow{
			{"id": 1, "name": "Alice", "amount": 100.0, "email": "alice@example.com"},
			{"id": 2, "name": "Bob", "amount": 250.5, "email": "bob@example.com"},
			{"id": 3, "name": "", "amount": -10.0, "email": "invalid"},
			{"id": 4, "name": "Diana", "amount": 500.0, "email": "diana@example.com"},
		},
	}
}

func TestNotNull_Pass(t *testing.T) {
	ds := testDataset()
	check := Check{Column: "id", Rule: RuleNotNull}
	result := runCheck(check, ds)
	if !result.Passed {
		t.Errorf("expected pass for non-null column, got: %s", result.Message)
	}
}

func TestNotNull_Fail(t *testing.T) {
	ds := testDataset()
	check := Check{Column: "name", Rule: RuleNotNull}
	result := runCheck(check, ds)
	if result.Passed {
		t.Error("expected fail for column with empty string")
	}
}

func TestUnique_Pass(t *testing.T) {
	ds := testDataset()
	check := Check{Column: "id", Rule: RuleUnique}
	result := runCheck(check, ds)
	if !result.Passed {
		t.Errorf("expected pass for unique column, got: %s", result.Message)
	}
}

func TestUnique_Fail(t *testing.T) {
	ds := &common.DataSet{
		Columns: []string{"val"},
		Rows:    []common.DataRow{{"val": "a"}, {"val": "a"}, {"val": "b"}},
	}
	check := Check{Column: "val", Rule: RuleUnique}
	result := runCheck(check, ds)
	if result.Passed {
		t.Error("expected fail for duplicate values")
	}
}

func TestRange_Pass(t *testing.T) {
	ds := &common.DataSet{
		Columns: []string{"amount"},
		Rows:    []common.DataRow{{"amount": 50.0}, {"amount": 100.0}},
	}
	check := Check{Column: "amount", Rule: RuleRange, Params: map[string]any{"min": 0.0, "max": 200.0}}
	result := runCheck(check, ds)
	if !result.Passed {
		t.Errorf("expected pass for values in range, got: %s", result.Message)
	}
}

func TestRange_Fail(t *testing.T) {
	ds := testDataset()
	check := Check{Column: "amount", Rule: RuleRange, Params: map[string]any{"min": 0.0, "max": 1000.0}}
	result := runCheck(check, ds)
	if result.Passed {
		t.Error("expected fail for negative amount")
	}
}

func TestRegex_Pass(t *testing.T) {
	ds := &common.DataSet{
		Columns: []string{"email"},
		Rows:    []common.DataRow{{"email": "a@b.com"}, {"email": "c@d.org"}},
	}
	check := Check{Column: "email", Rule: RuleRegex, Params: map[string]any{"pattern": `.+@.+\..+`}}
	result := runCheck(check, ds)
	if !result.Passed {
		t.Errorf("expected pass for valid emails, got: %s", result.Message)
	}
}

func TestRegex_Fail(t *testing.T) {
	ds := testDataset()
	check := Check{Column: "email", Rule: RuleRegex, Params: map[string]any{"pattern": `.+@.+\..+`}}
	result := runCheck(check, ds)
	if result.Passed {
		t.Error("expected fail for 'invalid' email")
	}
}

func TestRowCount(t *testing.T) {
	ds := testDataset()

	// Min check
	check := Check{Rule: RuleRowCount, Params: map[string]any{"min": 1.0, "max": 10.0}}
	result := runCheck(check, ds)
	if !result.Passed {
		t.Errorf("expected pass for row count in range, got: %s", result.Message)
	}

	// Below min
	check = Check{Rule: RuleRowCount, Params: map[string]any{"min": 100.0}}
	result = runCheck(check, ds)
	if result.Passed {
		t.Error("expected fail for row count below min")
	}
}

// The checker sees the same rows whatever the batches they come in.
func TestCheckerCountsOverBatches(t *testing.T) {
	ds := testDataset()
	ds.Rows = append(ds.Rows, common.DataRow{"id": 1, "name": " ", "amount": "abc"}, common.DataRow{})
	checks := []Check{
		{Column: "id", Rule: RuleUnique},
		{Column: "name", Rule: RuleNotNull},
		{Column: "name", Rule: RuleNoBlank},
		{Column: "amount", Rule: RuleMin},
		{Column: "amount", Rule: RuleMax, Params: map[string]any{"max": 200}},
		{Column: "amount", Rule: RuleTypeCheck, Params: map[string]any{"expected_type": "float"}},
		{Column: "email", Rule: RuleRegex, Params: map[string]any{"pattern": "@"}},
		{Rule: RuleRowCount, Params: map[string]any{"min": 7}},
		{Column: "id", Rule: "sorted"},
	}
	want := []string{
		`column "id": 1 duplicate values found`,
		`column "name": 2 null values found`,
		`no_blank on "name": 3/6 values are non-blank`,
		`column "amount": 1 values below min 0.00`,
		`column "amount": 2 values above max 200.00`,
		`type_check(float) on "amount": 5/6 values are valid float`,
		`column "email": 3 values don't match pattern "@"`,
		`row count 6 below minimum 7`,
		`unknown rule: sorted`,
	}
	for size := 1; size <= len(ds.Rows); size++ {
		checker := NewChecker(checks, 0)
		for batch := range slices.Chunk(ds.Rows, size) {
			if err := checker.Add(batch); err != nil {
				t.Fatal(err)
			}
		}
		if checker.Rows() != len(ds.Rows) {
			t.Errorf("batches of %d: %d rows", size, checker.Rows())
		}
		for i, result := range checker.Results() {
			if result.Passed || result.Message != want[i] || result.Check.Rule != checks[i].Rule {
				t.Errorf("batches of %d: %+v, want it to fail with %q", size, result, want[i])
			}
		}
	}
}

func TestRowCountBounds(t *testing.T) {
	for _, c := range []struct {
		params map[string]any
		passes bool
		says   string
	}{
		{nil, true, "row count: 4"},
		{map[string]any{"min": 4}, true, "row count: 4"},
		{map[string]any{"min": 5}, false, "row count 4 below minimum 5"},
		{map[string]any{"max": 4}, true, "row count: 4"},
		{map[string]any{"max": 3}, false, "row count 4 exceeds maximum 3"},
		{map[string]any{"min": 5, "max": 3}, false, "row count 4 exceeds maximum 3"},
	} {
		result := runCheck(Check{Rule: RuleRowCount, Params: c.params}, testDataset())
		if result.Passed != c.passes || result.Message != c.says || result.Value != 4 {
			t.Errorf("%v: %+v, want passed=%v and %q", c.params, result, c.passes, c.says)
		}
	}
}

func TestCheckerReads(t *testing.T) {
	checker := NewChecker([]Check{{Column: "id", Rule: RuleUnique}, {Column: "name", Rule: RuleRowCount}, {Column: "email", Rule: RuleRegex}}, 0)
	for column, want := range map[string]bool{"id": true, "name": false, "email": false, "amount": false} {
		if got := checker.Reads(column); got != want {
			t.Errorf("the checks read %s: %v, want %v", column, got, want)
		}
	}
}

func TestTooManyUniqueValues(t *testing.T) {
	err := NewChecker([]Check{{Column: "id", Rule: RuleUnique}}, 100).Add(testDataset().Rows)
	if full := (*common.TooManyKeysError)(nil); !errors.As(err, &full) || !strings.Contains(err.Error(), "unique(id)") {
		t.Errorf("error %v", err)
	}
}

func TestOnlyFailedChecksWithBlockAreBlocking(t *testing.T) {
	checker := NewChecker([]Check{
		{Column: "name", Rule: RuleNotNull, OnFailure: "warn"},
		{Column: "id", Rule: RuleNotNull, OnFailure: "block"},
		{Column: "name", Rule: RuleNoBlank, OnFailure: "block"},
	}, 0)
	if err := checker.Add(testDataset().Rows); err != nil {
		t.Fatal(err)
	}
	if blocking := Blocking(checker.Results()); len(blocking) != 1 || blocking[0].Check.Rule != RuleNoBlank {
		t.Errorf("blocking: %+v", blocking)
	}
}

// The limit can be a number or text. It was the default when it was a number.
func TestFreshnessLimit(t *testing.T) {
	ds := &common.DataSet{Columns: []string{"at"}, Rows: []common.DataRow{{"at": time.Now().Add(-10 * time.Hour).UTC().Format(time.RFC3339)}}}
	for limit, want := range map[any]bool{"5": false, 5: false, 5.0: false, "20": true, 20: true, nil: true, 0: true, "soon": true} {
		result := runCheck(Check{Column: "at", Rule: RuleFreshness, Params: map[string]any{"max_hours": limit}}, ds)
		if result.Passed != want {
			t.Errorf("max_hours %#v: %+v, want passed=%v", limit, result, want)
		}
	}
}
