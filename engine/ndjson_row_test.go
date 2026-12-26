package engine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// decodedAsAStream is how NDJSONBatchReader read its input before it looked at
// lines, and what it must still give.
func decodedAsAStream(r io.Reader) (rows []common.DataRow, err error) {
	br := bufio.NewReader(r)
	head, err := br.Peek(2)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if string(head) == "[]" {
		_, _ = br.Discard(2)
	}
	dec := json.NewDecoder(br)
	for {
		var row common.DataRow
		if err := decodeRow(dec, &row); err == io.EOF {
			return rows, nil
		} else if err != nil {
			return rows, fmt.Errorf("row %d: %w", len(rows)+1, err)
		}
		rows = append(rows, row)
	}
}

func readByLine(r io.Reader) (rows []common.DataRow, err error) {
	b := NewNDJSONBatchReader(r, nil, 0)
	for {
		row, err := b.row()
		if err == io.EOF {
			return rows, nil
		}
		if err != nil {
			if _, again := b.row(); again != err {
				return rows, fmt.Errorf("the next call gives %w, not %w", again, err)
			}
			return rows, err
		}
		rows = append(rows, row)
	}
}

func compareNDJSONReaders(t *testing.T, input []byte) {
	t.Helper()
	broken := errors.New("the connection was lost")
	for name, reader := range map[string]func() io.Reader{
		"whole":        func() io.Reader { return bytes.NewReader(input) },
		"byte by byte": func() io.Reader { return iotest.OneByteReader(bytes.NewReader(input)) },
		"broken once": func() io.Reader {
			return io.MultiReader(bytes.NewReader(input), &failsOnce{err: broken}, strings.NewReader("{\"after\":1}\n"))
		},
		"broken": func() io.Reader { return io.MultiReader(bytes.NewReader(input), iotest.ErrReader(broken)) },
	} {
		want, wantErr := decodedAsAStream(reader())
		got, gotErr := readByLine(reader())
		if !reflect.DeepEqual(got, want) || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
			t.Fatalf("%s: %.300q\n got %.500q, %v\nwant %.500q, %v", name, input, fmt.Sprintf("%#v", got), gotErr, fmt.Sprintf("%#v", want), wantErr)
		}
	}
}

var ndjsonSeeds = []string{
	"", "\f", "{}\n\v\n", "{}\u00a0\n", "[]", "[]\n", "\n\n", "{}", "{}\n{}\n", "null\n{\"a\":1}\n", "[1]\n", "5\n", "\"a\"\n", "{\"a\":1}",
	"{\"a\":1}\n\n  \n{\"a\":2}\n", "{\"a\":1}{\"a\":2}\n{\"a\":3}", "{\"a\":1} {\"a\":\n2}\n{\"a\":3}\n", "{\"a\":\n1}\n{\"a\":2}\n",
	"{\"a\":1,\"a\":2}\n", "{\"a\":1,\"b\":2}\n{\"b\":3,\"a\":4}\n{\"b\":5}\n{\"b\":6,\"a\":7,\"c\":8}\n",
	`{ "a" : true , "b" : false , "c" : null , "d" : "x" }` + "\r\n", "{\"a\":\"\\u00e9 \\n \\\" \\\\ \\ud83d\\ude00 \\ud83d\"}\n",
	`{"a":"\" \\ \/ \b\f\n\r\t \u0000\uFFFF\ufffd\u20aC"}` + "\n", `{"a":"\ud83d\ude00\ud83d\u0041\ude00\ud83d\ud83d\ude00\ud83dx\ud83d\n\ud83d\uZZZZ"}`, `{"a":"\ud83d\ud83d\u00e9\ud83d\"\ud83d"}`,
	`{"a":"\u"}`, `{"a":"\u00e"}`, `{"a":"\ud83d\u12"}`, `{"a":"\ud83dxyde00"}`, `{"\\u0061":1}` + "\n" + `{"\u0061":2}`, `{"a":"\ud800\udcX0"}`, `{"a":"\uD83D\uDE0"}`, `{"a":"\'"}`, `{"a":"\U00e9"}`, "{\"a\":\"\\n\xff\\u00e9\"}\n",
	"{\"\\u0061\":1,\"\u00e9\":\"\u00e9\u4e2d\"}\n", "{\"a\":\"\xff\",\"\xff\":1}\n", "{\"a\":\"tab\there\"}\n", "{\"a\":\"\\x\"}\n", "{\"a\":\"\\u12g4\"}\n",
	"{\"a\":0,\"b\":-0,\"c\":0.0,\"d\":-0.0,\"e\":1e3,\"f\":1E-2,\"g\":1.5e+300,\"h\":100}\n", "{\"a\":01}\n", "{\"a\":1.}\n", "{\"a\":.5}\n",
	"{\"a\":+1}\n", "{\"a\":-}\n", "{\"a\":1e}\n", "{\"a\":1_0}\n", "{\"a\":0x1}\n", "{\"a\":NaN}\n", "{\"a\":1e999}\n", "{\"a\":1e-999}\n",
	"{\"a\":9223372036854775807,\"b\":9223372036854775808,\"c\":18446744073709551615,\"d\":18446744073709551616,\"e\":-9223372036854775809}\n",
	"{\"a\":[1,2.5,{\"b\":3}],\"b\":{\"c\":1}}\n{\"a\":1}\n", "{\"a\":1}\n{\"a\":tru}\n{\"a\":2}\n", "{\"a\":1}\n{\"a\":\"cut", "{\"a\":1}\n{\"a\":1}}\n",
	"{\"a\":1,}\n", "{,}\n", "{\"a\"}\n", "{\"a\":}\n", "{\"a\":1 \"b\":2}\n", "{1:2}\n", "{\"a\":1}x\n", "{\"a\":truefalse}\n", "{\"a\":1}\n[]\n",
	"{\"a\":{\"b\":1,\"b\":{}},\"a\":[[],[1,[2]],{}]}\n", "{\"a\":[1,]}\n", "{\"a\":[,1]}\n", "{\"a\":[1 2]}\n", "{\"a\":[1}\n", "{\"a\":{\"b\":1]}\n", "{\"a\":{\"b\"}}\n", "\xef\xbb\xbf{\"a\":1}\n",
	"{\"$brokoli:bytes\":\"YQ==\"}\n{\"a\":{\"$brokoli:bytes\":\"YQ==\"}}\n",
}

func TestReadingLinesGivesWhatReadingAStreamGives(t *testing.T) {
	long := `{"a":"` + strings.Repeat("x", encodeBufferSize) + `"}` + "\n"
	deep := func(n int) string {
		return `{"a":` + strings.Repeat(`[{"b":`, n) + "1" + strings.Repeat("}]", n) + "}\n"
	}
	for _, input := range append(ndjsonSeeds, deep(maxRowDepth/2), deep(maxRowDepth/2+1), deep(6000), long, `{"a":1}`+"\n"+long+`{"a":2}`+"\n"+long[:len(long)-9], strings.Repeat(" ", encodeBufferSize)+"\n"+`{"a":1}`) {
		compareNDJSONReaders(t, []byte(input))
	}

	// Rows as they are written, and the same with a byte changed.
	rng := rand.New(rand.NewPCG(1, 2))
	cells := []any{nil, true, false, "", "text", "\u00e9 \n\t\"\\", "<&>", int64(0), int64(-5), int64(math.MaxInt64), uint64(math.MaxUint64),
		1.5, 1e300, -1e-9, 1e21, []any{int64(1), "x"}, map[string]any{"k": 0.5}, common.Binary("\x00\xff")}
	const noise = "{}[]\":,\\ \n\te.-+019tfnul\xffu"
	for range 3000 {
		ds := &common.DataSet{Columns: []string{"a"}}
		for range rng.IntN(5) {
			row := common.DataRow{}
			for _, name := range []string{"a", "b", "c d", "\u00e9"}[:rng.IntN(5)] {
				row[name] = cells[rng.IntN(len(cells))]
			}
			ds.Rows = append(ds.Rows, row)
		}
		var out bytes.Buffer
		if _, err := encodeNDJSON(&out, ds); err != nil {
			t.Fatal(err)
		}
		compareNDJSONReaders(t, out.Bytes())
		if input := out.Bytes(); len(input) > 0 {
			input[rng.IntN(len(input))] = noise[rng.IntN(len(noise))]
			compareNDJSONReaders(t, input)
			compareNDJSONReaders(t, input[:rng.IntN(len(input))])
		}
	}
}

// A line the parser leaves to encoding/json is read correctly too, only not
// fast, so the other tests cannot tell.
func TestARowIsParsedWithoutEncodingJSON(t *testing.T) {
	input := `{ "a" : -0.5E+3 , "b" : [ ] , "c" : { } , "d" : "a \"quote\" \\ \/" , "e" : [ [ 1 ] , { "f" : null } ] }` + "\r\n\n" +
		`{"caf\u00e9":true,"b":false,"c":0,"d":1e5}` + "\n{}"
	b := NewNDJSONBatchReader(strings.NewReader(input), nil, 0)
	ds, err := b.Next()
	if err != nil || len(ds.Rows) != 3 || b.dec != nil {
		t.Errorf("%d rows, error %v, encoding/json used: %v", len(ds.Rows), err, b.dec != nil)
	}

	// The names of the columns are not made again for every row.
	var p rowParser
	line := []byte(`{"a column":{"x":{"y":1}},"another column":{},"a third column":{}}`)
	first := testing.AllocsPerRun(1, func() { p = rowParser{}; p.parse(line) })
	if again := testing.AllocsPerRun(1, func() { p.parse(line) }); again > first-4 {
		t.Errorf("%v allocations for the first row, and %v for the same one again", first, again)
	}
}

func FuzzNDJSONReader(f *testing.F) {
	for _, seed := range ndjsonSeeds {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, input []byte) { compareNDJSONReaders(t, input) })
}

// A nested row and one with an escape cost more than a plain one, and must not
// cost more than they did.
func BenchmarkNDJSONRows(b *testing.B) {
	for name, line := range map[string]string{
		"plain":   `{"id": %d, "name": "customer-5", "amount": 5.5, "active": true, "category": "alpha", "note": "a short note representative of a text column"}`,
		"escaped": `{"id": %d, "name": "Jos\u00e9", "amount": 5.5, "active": true, "category": "alpha", "note": "a short note\nof two lines, as of a text column"}`,
		"nested":  `{"id": %d, "name": "customer-5", "amount": 5.5, "tags": ["a", "b"], "category": {"name": "alpha"}, "note": "a short note representative of a text column"}`,
	} {
		var in bytes.Buffer
		for i := range 10_000 {
			fmt.Fprintf(&in, line+"\n", i)
		}
		for way, read := range map[string]func(io.Reader) ([]common.DataRow, error){"lines": readByLine, "stream": decodedAsAStream} {
			b.Run(name+"/"+way, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if rows, err := read(bytes.NewReader(in.Bytes())); err != nil || len(rows) != 10_000 {
						b.Fatal(len(rows), err)
					}
				}
			})
		}
	}
}
