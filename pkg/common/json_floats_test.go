package common

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
)

func TestMarshalJSONWritesANaNAsText(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	for want, v := range map[string]any{
		`{"a":"NaN","b":1.5,"c":null,"d":"x"}`:               DataRow{"a": nan, "b": 1.5, "c": nil, "d": "x"},
		`[{"a":"+Inf"},{"a":"-Inf"},null]`:                   []DataRow{{"a": inf}, {"a": -inf}, nil},
		`{"a":[1,"NaN"],"b":[["NaN"]]}`:                      map[string]any{"a": []float64{1, nan}, "b": [][]float32{{float32(nan)}}},
		`{"a":{"k":"NaN"},"b":[1],"c":null}`:                 map[string]any{"a": map[string]float64{"k": nan}, "b": []int{1}, "c": []float64(nil)},
		`{"a":"NaN","b":{"$brokoli:bytes":"/w=="},"c":null}`: WireRow{"a": nan, "b": Binary("\xff"), "c": nil},
		`[{"a":"NaN","b":{"$brokoli:bytes":"/w=="}},{}]`:     []WireRow{{"a": nan, "b": Binary("\xff")}, {}},
		`"NaN"`:     nan,
		`{"a":1.5}`: DataRow{"a": 1.5},
	} {
		if got, err := MarshalJSON(v); err != nil || string(got) != want {
			t.Errorf("%v is written as %s, %v; want %s", v, got, err, want)
		}
	}
	row := DataRow{"a": nan, "list": []any{nan}}
	if _, err := MarshalJSON(row); err != nil {
		t.Fatal(err)
	}
	if _, still := row["a"].(float64); !still || reflect.TypeOf(row["list"].([]any)[0]).Kind() != reflect.Float64 {
		t.Errorf("the row itself was changed: %v", row)
	}
}

func TestFloatsAsTextCopiesOnlyWhatChanges(t *testing.T) {
	row := DataRow{"a": 1.5, "b": "x", "c": nil, "d": int64(1), "e": float32(2)}
	if got := FloatsAsText(row).(DataRow); !reflect.DeepEqual(got, row) {
		t.Errorf("got %#v", got)
	}
	plain := map[string]any{"a": 1.5, "b": "x"}
	if n := testing.AllocsPerRun(10, func() { rowFloatsAsText(plain) }); n != 0 {
		t.Errorf("a row without such a value costs %v allocations", n)
	}
	if got := FloatsAsText(map[string]any{"a": float32(math.Inf(1))}); !reflect.DeepEqual(got, map[string]any{"a": "+Inf"}) {
		t.Errorf("got %#v", got)
	}
}

func TestMarshalJSONRefusesWhatItCannotWrite(t *testing.T) {
	loop := map[string]any{}
	loop["self"] = loop
	for name, v := range map[string]any{"a channel": map[string]any{"a": make(chan int)}, "a loop": loop} {
		if got, err := MarshalJSON(v); err == nil {
			t.Errorf("%s was written as %s", name, got)
		}
	}
}

func BenchmarkMarshalJSONRow(b *testing.B) {
	row := DataRow{"id": int64(1), "name": "x", "v": 1.5}
	for name, marshal := range map[string]func(any) ([]byte, error){"plain": json.Marshal, "by way of WriteJSON": MarshalJSON} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := marshal(row); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
