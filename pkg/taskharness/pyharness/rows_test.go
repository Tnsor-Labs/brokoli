package pyharness

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/taskharness"
)

// runOnRows runs a task on staged NDJSON and returns the NDJSON it answers
// with, or the message of its failure.
func runOnRows(t *testing.T, source, input string) (output, failure string) {
	t.Helper()
	root, module := buildFixtureBundle(t, source)
	harness, err := Materialize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	inputPath, invocation, out := filepath.Join(dir, "input.ndjson"), filepath.Join(dir, "invocation.json"), filepath.Join(dir, "out")
	if err := os.WriteFile(inputPath, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteInvocation(invocation, Invocation{
		SysPath: []string{root}, Module: module, Symbol: "run",
		Inputs:     []taskharness.InputFile{{Port: "input", Path: inputPath, Codec: "ndjson/v1", As: "rows"}},
		OutputKind: "dataset", InterfaceDigest: "sha256:" + strings.Repeat("0", 64),
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := taskharness.Run(ctx, taskharness.NewStartFrame(invocation, filepath.Join(dir, "result.json"), out),
		taskharness.Options{Command: Command(python3(t), harness)}, taskharness.Handlers{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Failure != nil {
		return "", res.Failure.Message
	}
	data, err := os.ReadFile(filepath.Join(out, "result.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data), ""
}

// manyRows are more than the harness parses at once.
func manyRows(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for i := range 40_000 {
		// U+2028 ends a line for some parsers, and not in NDJSON.
		fmt.Fprintf(&b, `{"id":%d,"name":"caf\u00e9 \u2028 %d","tags":["a,b","]"],"amount":%d.5,"none":null}`+"\n", int64(9007199254740993)+int64(i), i, i)
	}
	if b.Len() < 3<<20 {
		t.Fatalf("only %d bytes", b.Len())
	}
	return b.String()
}

func TestRowsArriveAndLeaveUnchanged(t *testing.T) {
	rows := manyRows(t)
	const echo = "def run(input):\n    return input\n"
	for name, input := range map[string]string{
		"as written":           rows,
		"raw characters":       strings.NewReplacer(`\u00e9`, "é", `\u2028`, "\u2028").Replace(rows),
		"no final line end":    strings.TrimSuffix(rows, "\n"),
		"with lines of spaces": "\n" + strings.Replace(rows, "}\n", "}\n  \n\n", 3) + "\n",
	} {
		if got, failure := runOnRows(t, echo, input); got != rows {
			t.Errorf("%s: %d bytes of %d came back, %s", name, len(got), len(rows), failure)
		}
	}
	if got, failure := runOnRows(t, echo, ""); got != "" || failure != "" {
		t.Errorf("no rows: %q, %s", got, failure)
	}
}

func TestALineThatIsNotOneRowIsRefused(t *testing.T) {
	for _, line := range []string{`{"id":1},{"id":2}`, `{"id":1`, `{"id":1}]`} {
		if got, failure := runOnRows(t, "def run(input):\n    return input\n", `{"id":0}`+"\n"+line+"\n"); failure == "" {
			t.Errorf("%s was read as %s", line, got)
		}
	}
}

func TestANonFiniteNumberIsNamedWhereverItIs(t *testing.T) {
	for value, want := range map[string]string{
		`{"score": 1.0, "more": [{"x": float("nan")}]}`: "result[2].more[0].x is NaN, expected a finite number",
		`{"score": float("-inf")}`:                      "result[2].score is -Infinity, expected a finite number",
		`{float("nan"): 1}`:                             "not JSON compliant",
		`{"score": {1, 2}}`:                             "not JSON serializable",
	} {
		source := "def run(input):\n    return [{'score': 1}, {'score': 2.5}, " + value + "]\n"
		if got, failure := runOnRows(t, source, ""); !strings.Contains(failure, want) {
			t.Errorf("%s: %q %q, want %q", value, got, failure, want)
		}
	}
}

// The rows of a list are encoded in groups, and it must not show.
func TestRowsWrittenInGroups(t *testing.T) {
	var want strings.Builder
	for i := range 250 {
		fmt.Fprintf(&want, `{"id":%d,"text":"a"}`+"\n", i)
	}
	plain := want.String()
	const rows = "[{'id': i, 'text': 'a'} for i in range(250)]"
	const oneByOne = "def run(input):\n    import __main__\n    __main__._ndjson_line = None\n    return "
	for name, tc := range map[string]struct{ source, want, failure string }{
		"a list, never row by row":  {oneByOne + rows, plain, ""},
		"a tuple, never row by row": {oneByOne + "tuple(" + rows + ")", plain, ""},
		"one object again and again": {"def run(input):\n    row = {}\n    for i in range(250):\n" +
			"        row['id'] = i\n        row['text'] = 'a'\n        yield row", plain, ""},
		"a separator in a text": {"def run(input):\n    rows = " + rows + "\n    rows[120]['text'] = 'x},{y'\n    return rows",
			strings.Replace(plain, `{"id":120,"text":"a"}`, `{"id":120,"text":"x},{y"}`, 1), ""},
		"objects in a list": {"def run(input):\n    rows = " + rows + "\n    rows[249]['text'] = [{}, {}]\n    return rows",
			strings.Replace(plain, `{"id":249,"text":"a"}`, `{"id":249,"text":[{},{}]}`, 1), ""},
		"empty objects": {"def run(input):\n    return [{}] * 101", strings.Repeat("{}\n", 101), ""},
		"a NaN":         {"def run(input):\n    rows = " + rows + "\n    rows[150]['text'] = float('nan')\n    return rows", "", "result[150].text is NaN, expected"},
		"no object":     {"def run(input):\n    rows = " + rows + "\n    rows[230] = [1]\n    return rows", "", "row 230 is list; every row"},
		"only a number": {"def run(input):\n    return [5]", "", "row 0 is int; every row"},
	} {
		got, failure := runOnRows(t, tc.source+"\n", "")
		if got != tc.want || !strings.Contains(failure, tc.failure) || (failure == "") != (tc.failure == "") {
			t.Errorf("%s: %d bytes, want %d; failure %q, want %q", name, len(got), len(tc.want), failure, tc.failure)
		}
	}
}
