package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// sortableRows has every type of cell that stays in its column, with values
// that are close to each other, equal, or missing.
func sortableRows(n int) *common.DataSet {
	r := rand.New(rand.NewPCG(7, 11))
	pick := func(values ...any) any { return values[r.IntN(len(values))] }
	ds := &common.DataSet{Columns: []string{"n", "whole", "big", "real", "text", "digits", "long", "flag", "raw"}}
	for i := range n {
		row := common.DataRow{
			"n":     int64(i),
			"whole": int64(r.IntN(40) - 20),
			"big":   pick(int64(1)<<60+int64(r.IntN(3)), -int64(1)<<60-int64(r.IntN(3)), int64(1)<<53, int64(1)<<53+1, int64(5), int64(math.MinInt64)),
			"real":  pick(0.0, math.Copysign(0, -1), 1.5, -1.5, 5e-324, 1e300, math.Inf(1), math.NaN(), float64(r.IntN(9)), 1.0000000000000002),
			"text":  pick("", "a", "a\x00", "ab", "city", "city of", "city of stars", "city of start", "é", "z"),
			"digits": pick("7", "07", "7.0", "10", "9", "1e1", "1e-400", "0", "-0", "9007199254740993", "9007199254740992", "x7", "Inf", "-inf", ".",
				"1e", "2026-01-02"),
			"long": strings.Repeat("s", r.IntN(150)) + pick("", "a", "b").(string),
			"flag": r.IntN(2) == 0,
			"raw":  common.Binary(pick("", "b", "9", "10").(string)),
		}
		for _, column := range ds.Columns[1:] {
			if r.IntN(8) == 0 {
				row[column] = nil
			}
		}
		ds.Rows = append(ds.Rows, row)
	}
	return ds
}

func TestASortOnColumnsGivesTheOrderOfOneOnRows(t *testing.T) {
	const rows = 3*streamBatchRows + 17
	outputs := streamOutputs(t)
	data := sortableRows(rows)
	var batches []*common.DataSet
	for chunk := range slices.Chunk(data.Rows, 700) {
		batches = append(batches, &common.DataSet{Columns: data.Columns, Rows: chunk})
	}
	input := storeRows(t, outputs, "", data.Columns, batches)

	if input.Format != artifact.FormatArrowIPC {
		t.Fatalf("the input is stored as %s", input.Format)
	}
	stored := readBack(t, outputs, input)

	keys := [][]string{{"text", "whole"}, {"flag", "digits", "real"}, {"whole", "long", "big"}, {"text", "text"}}
	for _, column := range data.Columns {
		keys = append(keys, []string{column})
	}
	for _, columns := range keys {
		for _, ascending := range []bool{true, false} {
			rule := TransformRule{Type: "sort", Columns: columns, Ascending: ascending}
			want := referenceOrder(stored, rule)
			for _, memory := range []int64{1 << 40, 150_000, 1} { // all in memory, a few runs, one for every batch
				name := fmt.Sprintf("%v ascending=%v memory=%d", columns, ascending, memory)
				ref, err := sortOnColumns(t.Context(), outputs, input, transformStreamPlan{sort: &rule}, memory)
				if err != nil || ref == nil {
					t.Fatalf("%s: reference %v, error %v", name, ref, err)
				}
				got := readBack(t, outputs, ref)
				if !slices.Equal(ref.Columns, data.Columns) || ref.RowCount != rows || len(got) != rows {
					t.Fatalf("%s: %d rows with columns %q", name, len(got), ref.Columns)
				}
				for i, row := range got {
					if row["n"] != want[i]["n"] {
						t.Fatalf("%s: row %d is %v, want %v", name, i, row, want[i])
					}
					for _, column := range data.Columns {
						if a, b := fmt.Sprintf("%T %v", row[column], row[column]), fmt.Sprintf("%T %v", want[i][column], want[i][column]); a != b {
							t.Fatalf("%s: row %d has %s %s, want %s", name, i, column, a, b)
						}
					}
				}
			}
		}
	}
}

// referenceOrder sorts by comparing whole keys, with every number exact.
func referenceOrder(rows []common.DataRow, rule TransformRule) []common.DataRow {
	compare := func(a, b any) int {
		classOf := func(v any) (int, *big.Float, string) {
			if v == nil {
				return 2, nil, ""
			}
			s := fmt.Sprintf("%v", v)
			if f, _, err := big.ParseFloat(s, 10, sortKeyPrecision, big.ToNearestEven); err == nil {
				return 0, f, ""
			}
			return 1, nil, s
		}
		ac, an, at := classOf(a)
		bc, bn, bt := classOf(b)
		if ac != bc {
			return ac - bc
		}
		if ac == 0 {
			return an.Cmp(bn)
		}
		return strings.Compare(at, bt)
	}
	sorted := slices.Clone(rows)
	slices.SortStableFunc(sorted, func(a, b common.DataRow) int {
		for _, column := range rule.Columns {
			if order := compare(a[column], b[column]); order != 0 {
				if rule.Ascending {
					return order
				}
				return -order
			}
		}
		return 0
	})
	return sorted
}

func TestRulesAfterASortOnColumns(t *testing.T) {
	outputs := streamOutputs(t)
	data := sortableRows(2500)
	input := storeRows(t, outputs, "", data.Columns, []*common.DataSet{data})
	rules := []TransformRule{
		{Type: "sort", Columns: []string{"whole"}, Ascending: true},
		{Type: "deduplicate", Columns: []string{"text"}},
		{Type: "sort", Columns: []string{"n"}},
		{Type: "drop_columns", Columns: []string{"raw", "real"}},
	}
	_, got, err := transformed(t, outputs, input, rules)
	if err != nil {
		t.Fatal(err)
	}
	want := &common.DataSet{Columns: slices.Clone(data.Columns), Rows: slices.Clone(data.Rows)}
	seen, first := map[any]bool{}, []common.DataRow(nil)
	for _, row := range referenceOrder(want.Rows, rules[0]) {
		if !seen[row["text"]] {
			seen[row["text"]] = true
			first = append(first, row)
		}
	}
	first = referenceOrder(first, rules[2])
	if len(got) != len(first) {
		t.Fatalf("%d rows, want %d", len(got), len(first))
	}
	for i := range got {
		_, raw := got[i]["raw"]
		if got[i]["n"] != first[i]["n"] || raw {
			t.Errorf("row %d is %v, want %v", i, got[i], first[i])
		}
	}
}

func TestASortThatNeedsRowsIsLeftToThem(t *testing.T) {
	outputs := streamOutputs(t)
	data := sortableRows(10)
	input := storeRows(t, outputs, "", data.Columns, []*common.DataSet{data})
	empty := storeRows(t, outputs, "", data.Columns, nil)
	sort := &TransformRule{Type: "sort", Columns: []string{"n"}}
	for name, c := range map[string]struct {
		plan  transformStreamPlan
		empty bool
	}{
		"no sort":        {plan: transformStreamPlan{}},
		"a rule before":  {plan: transformStreamPlan{sort: sort, prefix: []TransformRule{{Type: "drop_columns", Columns: []string{"raw"}}}}},
		"missing column": {plan: transformStreamPlan{sort: &TransformRule{Type: "sort", Columns: []string{"n", "other"}}}},
		"no columns":     {plan: transformStreamPlan{sort: &TransformRule{Type: "sort"}}},
		"no rows":        {plan: transformStreamPlan{sort: sort}, empty: true},
	} {
		ref := input
		if c.empty {
			ref = empty
		}
		if got, err := sortOnColumns(t.Context(), outputs, ref, c.plan, 1<<40); got != nil || err != nil {
			t.Errorf("%s: reference %v and error %v, want none", name, got, err)
		}
	}
}

func TestASortOnColumnsLeavesNoFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	outputs := streamOutputs(t)
	data := sortableRows(5000)
	var batches []*common.DataSet
	for chunk := range slices.Chunk(data.Rows, 500) {
		batches = append(batches, &common.DataSet{Columns: data.Columns, Rows: chunk})
	}
	input := storeRows(t, outputs, "", data.Columns, batches)
	rule := &TransformRule{Type: "sort", Columns: []string{"text"}}
	records, err := openJoinRecords(outputs, joinSide{ref: input}, input.Columns, math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	sorter := newColumnSorter(*rule, records, input.Columns, 1)
	sorter.runs.most = 3
	var last arrow.RecordBatch
	if err := records.each(t.Context(), func(sideColumns) error {
		last = records.Record()
		last.Retain()
		return sorter.add(t.Context(), last)
	}); err != nil {
		t.Fatal(err)
	}
	// Ten runs of level 0 are three of level 1, one of level 2 and one left.
	if files := tempFiles(t, sorter.runs.dir); len(files) != len(sorter.runs.runs) || len(files) >= 10 {
		t.Errorf("%d files for %d runs", len(files), len(sorter.runs.runs))
	}

	ctx, cancel := context.WithCancel(t.Context())
	seen := 0
	err = sorter.each(ctx, func(rowBatch) error { seen++; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || seen != 1 {
		t.Errorf("%d batches after the run was cancelled, error %v", seen, err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	inMemory := newColumnSorter(*rule, records, input.Columns, 1<<40)
	for range 3 {
		if err := inMemory.add(ctx, last); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	if err := inMemory.each(ctx, func(rowBatch) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled sort in memory ended with error %v", err)
	}

	// A run that lost its end is an error, not fewer rows: between two batches,
	// where Arrow sees nothing wrong, and within one.
	run := sorter.runs.runs[0].file
	run.rows++
	if err := sorter.each(t.Context(), func(rowBatch) error { return nil }); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a run without its last batch ended with error %v", err)
	}
	run.rows--
	info, err := run.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := run.file.Truncate(info.Size() / 2); err != nil {
		t.Fatal(err)
	}
	if err := sorter.each(t.Context(), func(rowBatch) error { return nil }); err == nil || !strings.Contains(err.Error(), "sort on disk: read sorted rows") {
		t.Errorf("a run that was cut ended with error %v", err)
	}
	sorter.discard()

	if _, err := sortOnColumns(t.Context(), outputs, input, transformStreamPlan{sort: rule}, 1); err != nil {
		t.Fatal(err)
	}
	if left := tempFiles(t, dir); len(left) > 0 {
		t.Errorf("left on disk: %q", left)
	}
}

func TestMayBeNumberRefusesNoNumber(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 5))
	const letters = "0019.+-eEpPiInNfFxX_ a"
	numbers := 0
	for range 300_000 {
		text := make([]byte, r.IntN(7))
		for i := range text {
			text[i] = letters[r.IntN(len(letters))]
		}
		_, _, err := big.ParseFloat(string(text), 10, sortKeyPrecision, big.ToNearestEven)
		if err == nil {
			numbers++
			if !mayBeNumber(string(text)) {
				t.Fatalf("%q is a number", text)
			}
		}
	}
	if numbers < 1000 {
		t.Errorf("only %d numbers were tried", numbers)
	}
}

// Each text starts with the whole one before it, which is the worst case for a
// sort that skips what texts have in common.
func TestSortOfTextsThatStartTheSame(t *testing.T) {
	const rows = 20_000
	long := strings.Repeat("a", rows)
	ds := &common.DataSet{Columns: []string{"k"}}
	for i := range rows {
		ds.Rows = append(ds.Rows, common.DataRow{"k": long[:(i*7919)%rows]})
	}
	if err := sortRows(TransformRule{Type: "sort", Columns: []string{"k"}, Ascending: true}, ds); err != nil {
		t.Fatal(err)
	}
	for i, row := range ds.Rows {
		if n := len(row["k"].(string)); n != i {
			t.Fatalf("row %d has %d letters", i, n)
		}
	}
}
