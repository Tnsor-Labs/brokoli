package quality

import (
	"fmt"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Checker runs quality checks over rows that it gets a batch at a time. It
// keeps counts, and no rows.
type Checker struct {
	running []*measure
	rows    int
}

// NewChecker starts the checks. keyMemory is how many bytes of memory the keys
// of one "unique" check may take, and 0 is no limit.
func NewChecker(checks []Check, keyMemory int64) *Checker {
	c := &Checker{running: make([]*measure, len(checks))}
	for i, check := range checks {
		c.running[i] = newMeasure(check, keyMemory)
	}
	return c
}

// Reads reports whether a check looks at the values of a column.
func (c *Checker) Reads(column string) bool {
	for _, m := range c.running {
		if m.violates != nil && m.check.Column == column {
			return true
		}
	}
	return false
}

// Add runs the checks over more rows.
func (c *Checker) Add(rows []common.DataRow) error {
	c.rows += len(rows)
	for _, m := range c.running {
		if m.violates == nil {
			continue
		}
		for _, row := range rows {
			bad, err := m.violates(row[m.check.Column])
			if err != nil {
				return fmt.Errorf("%s(%s): %w", m.check.Rule, m.check.Column, err)
			}
			if bad {
				m.violations++
			}
		}
	}
	return nil
}

// Rows is how many rows the checks have run over.
func (c *Checker) Rows() int { return c.rows }

// Results are the outcomes of the checks over the rows so far, in the order of
// the checks.
func (c *Checker) Results() []CheckResult {
	results := make([]CheckResult, len(c.running))
	for i, m := range c.running {
		results[i] = m.result(c.rows)
	}
	return results
}

// Blocking returns the failed checks with on_failure="block": the ones that
// fail the node. The others only warn.
func Blocking(results []CheckResult) []CheckResult {
	var out []CheckResult
	for _, cr := range results {
		if !cr.Passed && cr.Check.OnFailure == "block" {
			out = append(out, cr)
		}
	}
	return out
}
