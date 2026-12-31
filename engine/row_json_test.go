package engine

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"math/rand/v2"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A row has the same values as encoding/json gives it, and its cells are in the
// order of the columns.
func TestARowIsWrittenInTheOrderOfItsColumns(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 30))
	cells := []any{nil, true, false, "", "text", "\u00e9 \n\t\"\\\u2028", "<&>", "\xff", int64(0), int64(-5), int64(math.MaxInt64), uint64(math.MaxUint64), 7,
		0.0, 1.5, 3.0, 1e300, -1e-9, 1e21, math.NaN(), math.Inf(-1), []any{int64(1), math.NaN()}, map[string]any{"k": 0.5}, common.Binary("\x00\xff"), common.Binary("")}
	names := []string{"z", "a", "m \"q\"", "\u00e9", "B", "b"}
	w := rowJSON{spell: markBytes}
	for range 3000 {
		rng.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
		columns := append(slices.Clone(names[:rng.IntN(len(names))]), names[0]) // which is there twice
		row := common.DataRow{}
		for _, name := range names {
			if rng.IntN(4) > 0 {
				row[name] = cells[rng.IntN(len(cells))]
			}
		}
		got, err := w.append(nil, columns, row)
		if err != nil {
			t.Fatal(err)
		}
		marked, _ := common.MarkBytes(row)
		want, err := common.MarshalJSON(marked)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded(t, got), decoded(t, want)) {
			t.Fatalf("got  %s\nwant %s", got, want)
		}

		var order []string
		for _, column := range columns {
			if _, ok := row[column]; ok && !slices.Contains(order, column) {
				order = append(order, column)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(row)) {
			if !slices.Contains(order, name) {
				order = append(order, name)
			}
		}
		if keys := writtenKeys(t, got); !slices.Equal(keys, order) {
			t.Fatalf("the keys are %q, want %q, in %s", keys, order, got)
		}
	}
	if _, err := w.append(nil, []string{"f"}, common.DataRow{"f": func() {}}); err == nil {
		t.Error("a value that has no JSON was written")
	}
}

func decoded(t *testing.T, text []byte) (v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	return v
}

// writtenKeys returns the keys of an object as they are written.
func writtenKeys(t *testing.T, object []byte) (keys []string) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(object))
	_, _ = dec.Token()
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key.(string))
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// A script gets the cells of a row in the order of the columns, and what it
// makes of a row has them in that order: a file that is written from it, for one.
func TestAScriptGetsACellWhereItsColumnIs(t *testing.T) {
	for name, n := range map[string]int{"a few rows": 3, "a file": fileModeThreshold} {
		for pool, on := range map[string]string{"pooled": "1", "by itself": "0"} {
			t.Run(name+"/"+pool, func(t *testing.T) {
				t.Setenv("BROKOLI_CODE_POOL", on)
				ds := &common.DataSet{Columns: []string{"zone", "id", "amount", "city"}}
				for i := range n {
					ds.Rows = append(ds.Rows, common.DataRow{"zone": "z", "id": int64(i), "amount": 0.5, "city": "Maputo"})
				}
				for script, want := range map[string]string{
					"for row in rows:\n    emit(row)":                                                             "zone id amount city",
					"for row in rows:\n    emit({**row, 'added': 1})":                                             "zone id amount city added",
					"for row in rows:\n    emit({'id': row['id'], 'city': row['city'], 'amount': row['amount']})": "id city amount",
				} {
					out, _, err := ExecuteCodeNodeContext(t.Context(), script, ds, map[string]any{"language": "python"}, nil, nil, 60)
					if err != nil {
						t.Fatal(err)
					}
					if got := strings.Join(out.Columns, " "); got != want || len(out.Rows) != n {
						t.Errorf("%d rows with the columns %q, want %d with %q", len(out.Rows), got, n, want)
					}
				}
			})
		}
	}
}

// emit works for a few rows as it does for many: what it was given counts, also
// if the script changes the row afterwards, and no row at all is a result.
func TestAScriptEmitsAFewRows(t *testing.T) {
	ds := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": int64(1)}, {"v": int64(2)}}}
	for _, on := range []string{"1", "0"} {
		t.Setenv("BROKOLI_CODE_POOL", on)
		for script, want := range map[string]*common.DataSet{
			"row = {}\nfor r in rows:\n    row['v'] = r['v'] * 10\n    row['b'] = bytes([255])\n    row['t'] = '\\u2028'\n    emit(row)\nprint('done')": {
				Columns: []string{"v", "b", "t"},
				Rows:    []common.DataRow{{"v": int64(10), "b": common.Binary("\xff"), "t": "\u2028"}, {"v": int64(20), "b": common.Binary("\xff"), "t": "\u2028"}},
			},
			"begin_emit(['x'])":                            {Columns: []string{"x"}, Rows: []common.DataRow{}},
			"begin_emit(['x'])\nemit({'x': float('nan')})": {Columns: []string{"x"}, Rows: []common.DataRow{{"x": "NaN"}}},
		} {
			got, _, err := ExecuteCodeNodeContext(t.Context(), script, ds, map[string]any{"language": "python"}, nil, nil, 60)
			if err != nil {
				t.Errorf("pool %s, %q: %v", on, script, err)
			} else if !reflect.DeepEqual(got, want) {
				t.Errorf("pool %s, %q: got %#v, want %#v", on, script, got, want)
			}
		}
	}
}

func TestANodeScriptGetsACellWhereItsColumnIs(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	for _, n := range []int{3, fileModeThreshold} {
		ds := &common.DataSet{Columns: []string{"zone", "id", "city"}}
		for i := range n {
			ds.Rows = append(ds.Rows, common.DataRow{"zone": "z", "id": int64(i), "city": "Maputo"})
		}
		out, _, err := ExecuteCodeNodeContext(t.Context(), "for await (const row of rows) emit({...row, added: 1});", ds, map[string]any{"language": "typescript"}, nil, nil, 60)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(out.Columns, " "); got != "zone id city added" || len(out.Rows) != n {
			t.Errorf("%d rows with the columns %q, want %d", len(out.Rows), got, n)
		}
	}
}

func TestATaskGetsACellWhereItsColumnIs(t *testing.T) {
	ds := &common.DataSet{Columns: []string{"zone", "raw", "city"}, Rows: []common.DataRow{{"city": "Maputo", "raw": common.Binary("a"), "zone": "z"}}}
	var out bytes.Buffer
	if err := inputInMemory(ds).encode(t.Context(), &out, nil); err != nil {
		t.Fatal(err)
	}
	if want := `{"zone":"z","raw":{"$bptd":"bytes","value":"YQ=="},"city":"Maputo"}` + "\n"; out.String() != want {
		t.Errorf("got  %swant %s", out.String(), want)
	}
}
