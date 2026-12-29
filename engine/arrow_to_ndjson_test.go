package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// randomArrowStreams calls test with streams of every column type, with the
// values that are hard to write as text among them.
func randomArrowStreams(t *testing.T, test func(round int, stream []byte)) {
	t.Helper()
	texts := []string{"", "plain", "a\"b\\c", "a < b", "a > b", "a & b", "line\nend\ttab\x01\x7f", "\u00e9\u4e2d\U0001F600",
		"\u2028 and \u2029", "\u20ac 5", "not \xff valid", "cut \xe2\x80", "\xc3\xa9", strings.Repeat("long ", 300), "a,b", "a\rb", `\.`, " lead", "\u00a0lead", "\"", "\"\"a\"", "tail "}
	floats := []float64{0, math.Copysign(0, -1), 1.5, -2, 1e-7, 1.25e-7, 1e-6, 9.99e-7, 1e-300, 1e20, 1e21, 1.5e300, 1e100, 1 << 53,
		math.MaxFloat64, math.SmallestNonzeroFloat64, 1 << 62, 1 << 63, -(1 << 63), math.NaN(), math.Inf(1), math.Inf(-1), 0.1 + 0.2, 123456.789}
	rng := rand.New(rand.NewPCG(1, 2))
	pick := func(b array.Builder) {
		n := rng.Int64()
		switch b := b.(type) {
		case *array.StringBuilder:
			b.Append(texts[rng.IntN(len(texts))])
		case *array.LargeStringBuilder:
			b.Append(texts[rng.IntN(len(texts))])
		case *array.Float64Builder:
			if n%2 == 0 {
				b.Append(math.Float64frombits(rng.Uint64()))
			} else {
				b.Append(floats[rng.IntN(len(floats))])
			}
		case *array.Float32Builder:
			b.Append(float32(floats[rng.IntN(len(floats))]))
		case *array.Int64Builder:
			b.Append([]int64{n, -n, 0, math.MaxInt64, math.MinInt64}[rng.IntN(5)])
		case *array.Int16Builder:
			b.Append(int16(n))
		case *array.Uint64Builder:
			b.Append(uint64(n))
		case *array.BooleanBuilder:
			b.Append(n%2 == 0)
		case *array.BinaryBuilder:
			b.Append([]byte(texts[rng.IntN(len(texts))]))
		case *array.Date32Builder:
			b.Append(arrow.Date32(n % 30000))
		case *array.TimestampBuilder:
			b.Append(arrow.Timestamp(n % 2_000_000_000_000_000))
		case *array.Decimal128Builder:
			b.Append(decimal128.FromI64(n))
		default:
			t.Fatalf("no values for %T", b)
		}
	}
	types := []arrow.DataType{arrow.BinaryTypes.String, arrow.BinaryTypes.LargeString, arrow.PrimitiveTypes.Float64,
		arrow.PrimitiveTypes.Float32, arrow.PrimitiveTypes.Int64, arrow.PrimitiveTypes.Int16, arrow.PrimitiveTypes.Uint64,
		arrow.FixedWidthTypes.Boolean, arrow.BinaryTypes.Binary, arrow.FixedWidthTypes.Date32,
		&arrow.TimestampType{Unit: arrow.Microsecond}, &arrow.Decimal128Type{Precision: 38, Scale: 4}}
	names := []string{"id", "Id", "a \"name\"", "<b>", "\u00e9", "", "z", "id"}

	for round := range 60 {
		fields := make([]arrow.Field, 1+rng.IntN(8))
		for i := range fields {
			fields[i] = arrow.Field{Name: names[rng.IntN(len(names))], Type: types[(round+i*5)%len(types)], Nullable: true}
		}
		schema := arrow.NewSchema(fields, nil)
		var stream bytes.Buffer
		w := ipc.NewWriter(&stream, ipc.WithSchema(schema))
		for range rng.IntN(4) {
			b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
			for range rng.IntN(40) { // a batch can be empty
				for _, f := range b.Fields() {
					if rng.IntN(5) == 0 {
						f.AppendNull()
					} else {
						pick(f)
					}
				}
			}
			if err := w.Write(b.NewRecordBatch()); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}

		test(round, stream.Bytes())
	}
}

// arrowRows reads a stream as rows, which is what the writers without rows are
// held against.
func arrowRows(t *testing.T, stream []byte) *common.DataSet {
	t.Helper()
	r, err := NewArrowBatchReader(bytes.NewReader(stream), nil)
	if err != nil {
		t.Fatal(err)
	}
	ds := &common.DataSet{Columns: r.Columns()}
	for {
		batch, err := r.Next()
		if err == io.EOF {
			return ds
		}
		if err != nil {
			t.Fatal(err)
		}
		ds.Rows = append(ds.Rows, batch.Rows...)
	}
}

func sameLines(t *testing.T, round int, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			t.Fatalf("round %d, line %d\n got %s\nwant %s", round, i, g[i], w[i])
		}
	}
	t.Fatalf("round %d: %d lines, want %d", round, len(g), len(w))
}

// Without rows in between, the lines must be the ones that encoding the rows
// gives.
func TestArrowBecomesTheNDJSONOfItsRows(t *testing.T) {
	randomArrowStreams(t, func(round int, stream []byte) {
		var want, got bytes.Buffer
		encode := json.NewEncoder(&want).Encode
		for _, row := range arrowRows(t, stream).Rows {
			row, _ = common.MarkBytes(row)
			if err := common.WriteJSON(row, encode); err != nil {
				t.Fatal(err)
			}
		}
		ref := &artifact.DatasetRef{Format: artifact.FormatArrowIPC}
		if err := writeRefAsNDJSON(ref, bytes.NewReader(stream), &got); err != nil {
			t.Fatal(err)
		}
		sameLines(t, round, got.String(), want.String())
	})
}

func TestArrowThatHasNoNDJSONIsRefused(t *testing.T) {
	stream := func(b array.Builder, fill func()) []byte {
		fill()
		schema := arrow.NewSchema([]arrow.Field{{Name: "v", Type: b.Type()}}, nil)
		column := b.NewArray()
		var out bytes.Buffer
		w := ipc.NewWriter(&out, ipc.WithSchema(schema))
		if err := w.Write(array.NewRecordBatch(schema, []arrow.Array{column}, int64(column.Len()))); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	large := array.NewUint64Builder(memory.DefaultAllocator)
	times := array.NewTime32Builder(memory.DefaultAllocator, &arrow.Time32Type{Unit: arrow.Second})
	whole := stream(large, func() { large.AppendValues([]uint64{1, 2, 3}, nil) })
	for name, c := range map[string]struct {
		stream []byte
		format string
		want   string
	}{
		"a number past int64":   {stream(large, func() { large.Append(math.MaxUint64) }), artifact.FormatArrowIPC, `column "v": arrow uint64 value`},
		"a type with no JSON":   {stream(times, func() { times.Append(1) }), artifact.FormatArrowIPC, `column "v": arrow column type time32`},
		"a stream that was cut": {whole[:len(whole)-60], artifact.FormatArrowIPC, "arrow batch decode"},
		"no stream":             {[]byte("{}\n"), artifact.FormatArrowIPC, "not a readable arrow ipc stream"},
		"an unknown format":     {nil, "parquet", `format "parquet"`},
	} {
		err := writeRefAsNDJSON(&artifact.DatasetRef{Format: c.format}, bytes.NewReader(c.stream), io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func BenchmarkArrowToNDJSON(b *testing.B) {
	ds := &common.DataSet{Columns: []string{"id", "name", "amount", "active", "note"}}
	for i := range 20_000 {
		ds.Rows = append(ds.Rows, common.DataRow{"id": int64(i), "name": fmt.Sprintf("customer-%d", i), "amount": float64(i%997) + .5,
			"active": i%3 == 0, "note": "a short note representative of a text column"})
	}
	var stream bytes.Buffer
	if err := EncodeArrowIPC(&stream, ds); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		r, err := NewArrowBatchReader(bytes.NewReader(stream.Bytes()), nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := r.WriteNDJSON(io.Discard); err != nil {
			b.Fatal(err)
		}
		r.Release()
	}
}
