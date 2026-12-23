package engine

import (
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// joinPlan is a join whose columns are settled. leftNulls is set for the
// joins that keep a left row without a match, rightNulls for those that keep
// a right one.
type joinPlan struct {
	leftColumns, rightColumns []string
	leftKey, rightKey         string
	leftNulls, rightNulls     bool

	// columns is the output, and rightNames maps a right column to its name
	// there. A key both sides share is one column, taken from the left.
	columns    []string
	rightNames map[string]string
	sharedKey  bool
}

func newJoinPlan(leftColumns, rightColumns []string, leftKey, rightKey string, joinType JoinType, options JoinOptions) (*joinPlan, error) {
	columns, names, err := planJoinColumns(leftColumns, rightColumns, leftKey, rightKey, options)
	if err != nil {
		return nil, err
	}
	return &joinPlan{
		leftColumns: leftColumns, rightColumns: rightColumns,
		leftKey: leftKey, rightKey: rightKey,
		leftNulls:  joinType == JoinLeft || joinType == JoinFull,
		rightNulls: joinType == JoinRight || joinType == JoinFull,
		columns:    columns, rightNames: names, sharedKey: leftKey == rightKey,
	}, nil
}

// merge builds an output row. A nil side fills its columns with null.
func (p *joinPlan) merge(left, right common.DataRow) common.DataRow {
	out := make(common.DataRow, len(p.columns))
	if left == nil {
		for _, c := range p.leftColumns {
			out[c] = nil
		}
		if p.sharedKey {
			out[p.leftKey] = right[p.rightKey]
		}
	} else {
		for c, v := range left {
			out[c] = v
		}
	}
	for _, c := range p.rightColumns {
		if name, kept := p.rightNames[c]; kept {
			out[name] = right[c]
		}
	}
	return out
}

// joinInput is one input row. ordinal is its position in its side, which the
// output order follows. A row without a key (null) matches nothing.
type joinInput struct {
	ordinal int64
	key     string
	hasKey  bool
	row     common.DataRow
}

// joinIndex is the right side of a join, held in memory.
type joinIndex struct {
	plan   *joinPlan
	groups map[string]*joinGroup
	// rows is every right row in order, kept only when unmatched ones are
	// part of the output.
	rows []indexedRow
}

type joinGroup struct {
	rows    []common.DataRow
	matched bool
}

type indexedRow struct {
	ordinal int64
	row     common.DataRow
	group   *joinGroup // nil without a key
}

func newJoinIndex(plan *joinPlan) *joinIndex {
	return &joinIndex{plan: plan, groups: make(map[string]*joinGroup)}
}

func (x *joinIndex) add(in joinInput) {
	var group *joinGroup
	if in.hasKey {
		if group = x.groups[in.key]; group == nil {
			group = &joinGroup{}
			x.groups[in.key] = group
		}
		group.rows = append(group.rows, in.row)
	}
	if x.plan.rightNulls {
		x.rows = append(x.rows, indexedRow{in.ordinal, in.row, group})
	}
}

// probe emits the output of one left row, matches in the right side's order.
func (x *joinIndex) probe(in joinInput, emit func(ordinal int64, row common.DataRow) error) error {
	if group := x.groups[in.key]; group != nil { // no group has the empty key of a row without one
		group.matched = true
		for _, right := range group.rows {
			if err := emit(in.ordinal, x.plan.merge(in.row, right)); err != nil {
				return err
			}
		}
		return nil
	}
	if x.plan.leftNulls {
		return emit(in.ordinal, x.plan.merge(in.row, nil))
	}
	return nil
}

// unmatched emits the right rows that no left row matched, once every left
// row has been probed.
func (x *joinIndex) unmatched(emit func(ordinal int64, row common.DataRow) error) error {
	for _, r := range x.rows {
		if r.group != nil && r.group.matched {
			continue
		}
		if err := emit(r.ordinal, x.plan.merge(nil, r.row)); err != nil {
			return err
		}
	}
	return nil
}
