package engine

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// ADR-019 Milestone 2: streaming hash aggregation. An aggregate rule used
// to be a hard barrier — one `aggregate` anywhere in a transform's rule
// list forced the whole node onto the batch path, materializing its full
// input. But aggregation state is small (one accumulator per group per
// field), so the common ETL shape — row-local filtering/derivation into a
// group-by — streams naturally: the row-local prefix runs per batch, the
// aggregate folds each batch into group state, and everything AFTER the
// aggregate (even sort) runs on the grouped output, which is small by
// construction.

// transformStreamPlan is how a transform node's rule list executes under
// streaming: prefix rules stream per batch; agg (if any) folds batches
// into group state; suffix rules apply to the materialized aggregate
// output.
type transformStreamPlan struct {
	prefix []TransformRule
	agg    *TransformRule
	suffix []TransformRule
}

// planTransformRules classifies a rule list for streaming. ok is false
// when the list cannot stream: a blocking rule (sort/dedup) appearing
// BEFORE any aggregation still needs the whole dataset at once and keeps
// the batch path, exactly as before. Rules after the aggregate may be
// anything — including sort — because they operate on the grouped output.
func planTransformRules(rules []TransformRule) (transformStreamPlan, bool) {
	var plan transformStreamPlan
	for i, rule := range rules {
		switch rule.Type {
		case "rename_columns", "rename",
			"add_column",
			"filter_rows", "filter", "filter_native",
			"apply_function", "function",
			"replace_values", "replace",
			"drop_columns", "drop":
			plan.prefix = append(plan.prefix, rule)
		case "aggregate", "agg":
			r := rule
			plan.agg = &r
			plan.suffix = append(plan.suffix, rules[i+1:]...)
			return plan, true
		default:
			return transformStreamPlan{}, false
		}
	}
	return plan, true
}

// aggregator folds one column of one group into one value.
type aggregator interface {
	add(v any)
	result() any
}

// newAggregator returns the aggregator of a function. One it does not know
// gives nil for every group.
func newAggregator(function string) aggregator {
	switch strings.ToLower(function) {
	case "count":
		return new(countAggregator)
	case "count_distinct":
		return distinctAggregator{}
	case "sum":
		return new(sumAggregator)
	case "avg":
		return new(avgAggregator)
	case "min":
		return &extremeAggregator{sign: -1}
	case "max":
		return &extremeAggregator{sign: 1}
	default:
		return noAggregator{}
	}
}

type noAggregator struct{}

func (noAggregator) add(any)     {}
func (noAggregator) result() any { return nil }

// countAggregator counts the group's rows, whatever the column holds.
type countAggregator int

func (a *countAggregator) add(any)     { *a++ }
func (a *countAggregator) result() any { return int(*a) }

// distinctAggregator counts the values that differ, without null.
type distinctAggregator map[string]struct{}

func (a distinctAggregator) add(v any) {
	if v != nil {
		a[valueKey(v)] = struct{}{}
	}
}
func (a distinctAggregator) result() any { return len(a) }

// sumAggregator adds the values that are numbers. A group without any gives 0.
type sumAggregator struct{ sum exactSum }

func (a *sumAggregator) add(v any)   { a.sum.add(v) }
func (a *sumAggregator) result() any { return a.sum.float() }

// avgAggregator averages the values that are numbers. A group without any
// gives 0.
type avgAggregator struct {
	sum   exactSum
	count int
}

func (a *avgAggregator) add(v any) {
	if a.sum.add(v) {
		a.count++
	}
}

func (a *avgAggregator) result() any {
	if a.count == 0 {
		return 0.0
	}
	return a.sum.float() / float64(a.count)
}

// extremeAggregator is min (sign -1) and max (sign 1). It compares the values
// that are numbers and skips the others. When a group has no number but does
// have values (dates, timestamps, words), it orders those as the sort
// transform does and returns the value itself. A group with no value gives 0.
type extremeAggregator struct {
	sign      int
	number    float64
	hasNumber bool
	other     any // the extreme of the non-null values while none is a number
}

func (a *extremeAggregator) add(v any) {
	if v == nil {
		return
	}
	if f, ok := toFloat(v); ok {
		if !a.hasNumber || (a.sign < 0 && f < a.number) || (a.sign > 0 && f > a.number) {
			a.number = f
		}
		a.hasNumber, a.other = true, nil
		return
	}
	if !a.hasNumber && (a.other == nil || compareAggValues(v, a.other)*a.sign > 0) {
		a.other = v
	}
}

func (a *extremeAggregator) result() any {
	if a.other != nil {
		return a.other
	}
	return a.number
}

// compareAggValues orders two non-null values for min and max: instants
// by time, so zones do not matter, and everything else as the sort
// transform orders it (numbers by value before text, text by bytes, which
// puts ISO dates in date order).
func compareAggValues(a, b any) int {
	if ta, ok := a.(time.Time); ok {
		if tb, ok := b.(time.Time); ok {
			return ta.Compare(tb)
		}
	}
	return compareSortKeys(sortKeyOf(a), sortKeyOf(b))
}

// streamAggState folds rows into groups, for a dataset held in memory as
// well as for a stream of batches. Groups come out in the order their first
// row arrived. "aggregations" is accepted for agg_fields.
type streamAggState struct {
	rule   TransformRule
	fields []AggField
	groups map[string]*streamAggGroup
	order  []string
}

type streamAggGroup struct {
	key  []any        // its values of the group_by columns
	aggs []aggregator // one per field, same index order as fields
}

func newStreamAggState(rule TransformRule) (*streamAggState, error) {
	if len(rule.GroupBy) == 0 {
		return nil, fmt.Errorf("aggregate requires group_by columns")
	}
	fields := rule.AggFields
	if len(fields) == 0 && len(rule.Aggregations) > 0 {
		fields = rule.Aggregations
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("aggregate requires at least one aggregation (e.g. sum, count, avg) — add aggregation fields in the transform config")
	}
	return &streamAggState{
		rule:   rule,
		fields: fields,
		groups: make(map[string]*streamAggGroup),
	}, nil
}

func (s *streamAggState) fold(batch *common.DataSet) {
	for _, row := range batch.Rows {
		key := groupKey(row, s.rule.GroupBy)
		g, ok := s.groups[key]
		if !ok {
			g = &streamAggGroup{key: make([]any, len(s.rule.GroupBy)), aggs: make([]aggregator, len(s.fields))}
			for i, col := range s.rule.GroupBy {
				g.key[i] = row[col]
			}
			for i, af := range s.fields {
				g.aggs[i] = newAggregator(af.Function)
			}
			s.groups[key] = g
			s.order = append(s.order, key)
		}
		for i, af := range s.fields {
			g.aggs[i].add(row[af.Column])
		}
	}
}

// groupKey identifies a row's group by its values' valueKey, the identity
// dedup and join use: null is not the text "<nil>", and 1 is not "1". Each
// value's length goes first, so no two lists of values share a key.
func groupKey(row common.DataRow, columns []string) string {
	var b strings.Builder
	for _, col := range columns {
		k := valueKey(row[col])
		b.WriteString(strconv.Itoa(len(k)))
		b.WriteByte(':')
		b.WriteString(k)
	}
	return b.String()
}

func (s *streamAggState) finalize() *common.DataSet {
	outCols := append([]string{}, s.rule.GroupBy...)
	for _, af := range s.fields {
		name := af.Alias
		if name == "" {
			name = af.Function + "_" + af.Column
		}
		outCols = append(outCols, name)
	}
	out := &common.DataSet{Columns: outCols}
	for _, key := range s.order {
		g := s.groups[key]
		row := make(common.DataRow)
		for i, col := range s.rule.GroupBy {
			row[col] = g.key[i]
		}
		for i, af := range s.fields {
			name := af.Alias
			if name == "" {
				name = af.Function + "_" + af.Column
			}
			row[name] = g.aggs[i].result()
		}
		out.Rows = append(out.Rows, row)
	}
	return out
}
