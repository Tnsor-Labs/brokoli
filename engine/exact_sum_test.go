package engine

import (
	"math"
	"math/big"
	"math/rand/v2"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func sumOf(values ...any) float64 {
	var s exactSum
	for _, v := range values {
		s.add(v)
	}
	return s.float()
}

func TestAnExactSumHasNoOrder(t *testing.T) {
	inf := math.Inf(1)
	for name, tc := range map[string]struct {
		values []any
		want   float64
	}{
		"nothing":                   {nil, 0},
		"small beside large":        {[]any{1e16, 1.0, -1e16, 1.0}, 2},
		"tenths":                    {[]any{.1, .1, .1, .1, .1, .1, .1, .1, .1, .1}, 1},
		"half to even, then nudged": {[]any{1.0, 0x1p-53, 0x1p-105}, 1 + 0x1p-52},
		"overflow on the way":       {[]any{math.MaxFloat64, math.MaxFloat64, -math.MaxFloat64, 1.0}, math.MaxFloat64},
		"a rest kept through it":    {[]any{1.0, math.MaxFloat64, math.MaxFloat64, -math.MaxFloat64, -math.MaxFloat64}, 1},
		"overflow":                  {[]any{math.MaxFloat64, math.MaxFloat64}, inf},
		"infinity":                  {[]any{1.0, inf, -5.0}, inf},
		"large integers":            {[]any{int64(1<<53 + 1), int64(1<<53 + 1), 1}, 1<<54 + 4},
		"large integers as text":    {[]any{"9007199254740993", "9007199254740993", "-18014398509481986"}, 0},
		"smallest integer":          {[]any{int64(math.MinInt64), int64(math.MaxInt64)}, -1},
		"text and null are skipped": {[]any{"2.5", nil, "n/a", true, 1}, 3.5},
	} {
		t.Run(name, func(t *testing.T) {
			for range 50 {
				rand.Shuffle(len(tc.values), func(i, j int) { tc.values[i], tc.values[j] = tc.values[j], tc.values[i] })
				if got := sumOf(tc.values...); got != tc.want {
					t.Fatalf("%v adds up to %v, want %v", tc.values, got, tc.want)
				}
			}
		})
	}
	if got := sumOf(inf, 1.0, -inf); !math.IsNaN(got) {
		t.Errorf("both infinities add up to %v, want NaN", got)
	}
}

// Random values of every size, against arithmetic wide enough not to round.
func TestAnExactSumRoundsOnce(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 20000 {
		spread := []int{4, 60, 300, 2000}[i%4]
		var s exactSum
		exact := new(big.Float).SetPrec(wideSumBits)
		for range 2 + r.IntN(12) {
			f := math.Ldexp(r.Float64()*2-1, r.IntN(spread)-spread/2)
			if r.IntN(3) == 0 { // few bits, so ties happen
				f = math.Ldexp(float64(r.IntN(5)-2), r.IntN(spread)-spread/2)
			}
			s.addFloat(f)
			exact.Add(exact, new(big.Float).SetFloat64(f))
		}
		if want, _ := exact.Float64(); s.float() != want {
			t.Fatalf("round %d: got %v, want %v (parts %v)", i, s.float(), want, s.parts)
		}
	}
}

// The batch path and the streaming path once built different keys: the
// stream put null with the text "<nil>" and 1 with "1".
func TestGroupsAreTheSameInABatchAndAStream(t *testing.T) {
	rows := []common.DataRow{
		{"a": nil, "b": "x"}, {"a": "<nil>", "b": "x"},
		{"a": int64(1), "b": "x"}, {"a": 1.0, "b": "x"}, {"a": "1", "b": "x"},
		{"a": "p\x00q", "b": "r"}, {"a": "p", "b": "q\x00r"},
	}
	rule := TransformRule{Type: "aggregate", GroupBy: []string{"a", "b"}, AggFields: []AggField{{Function: "count", Column: "a", Alias: "n"}}}

	batch := &common.DataSet{Columns: []string{"a", "b"}, Rows: rows}
	if err := ApplyTransforms([]TransformRule{rule}, batch); err != nil {
		t.Fatal(err)
	}
	state, err := newStreamAggState(rule)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows { // one row to a batch
		state.fold(&common.DataSet{Rows: rows[i : i+1]})
	}
	for path, out := range map[string]*common.DataSet{"batch": batch, "stream": state.finalize()} {
		var counts []any
		for _, r := range out.Rows {
			counts = append(counts, r["n"])
		}
		if len(counts) != 6 || counts[2] != 2 {
			t.Errorf("%s: group sizes %v, want 6 groups, the third (1 and 1.0) of 2", path, counts)
		}
	}
}

// One number is enough for min and max to compare numbers only, wherever in
// the group it is.
func TestMinAndMaxPreferNumbersInAnyOrder(t *testing.T) {
	for _, values := range [][]any{{"n/a", 5, "zz"}, {5, "n/a", "zz"}, {"n/a", "zz", 5}} {
		for _, fn := range []string{"min", "max"} {
			agg := newAggregator(fn)
			for _, v := range values {
				agg.add(v)
			}
			if got := agg.result(); got != 5.0 {
				t.Errorf("%s of %v = %v, want 5", fn, values, got)
			}
		}
	}
}

func BenchmarkAggregateSum(b *testing.B) {
	batch := &common.DataSet{Columns: []string{"g", "v"}}
	for i := range 100_000 {
		batch.Rows = append(batch.Rows, common.DataRow{"g": "k" + string(rune('a'+i%20)), "v": float64(i) * 1.37})
	}
	rule := TransformRule{GroupBy: []string{"g"}, AggFields: []AggField{{Function: "sum", Column: "v"}, {Function: "avg", Column: "v"}}}
	b.ReportAllocs()
	for b.Loop() {
		s, _ := newStreamAggState(rule)
		s.fold(batch)
		s.finalize()
	}
}
