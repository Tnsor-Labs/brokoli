package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
)

// bundleFile writes a bundle with one payload whose module is source.
func bundleFile(t *testing.T, runtime, source string) string {
	t.Helper()
	return bundleFileFor(t, runtime, "", source)
}

// bundleFileFor is bundleFile for a payload that requires some versions.
func bundleFileFor(t *testing.T, runtime, requires, source string) string {
	t.Helper()
	digest := "sha256:" + strings.Repeat("0", 62) + "aa"
	archive, err := taskbundlev2.Assemble(map[string]string{"job.py": source}, &taskbundlev2.Manifest{
		Format: taskbundlev2.Format, Name: "job", InterfaceDigest: digest, SourceDigest: digest,
		Payloads: []taskbundlev2.Payload{{
			ID: runtime + "-any", Runtime: runtime, Requires: requires, OS: "any", Arch: "any", Effects: taskbundlev2.EffectIdempotentWithKey,
			Entrypoint: taskbundlev2.Entrypoint{Module: "job", Symbol: "run"}, PayloadDigest: digest,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tempFile(t, "job.tar.gz", string(archive))
}

func tempFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func execute(t *testing.T, cmd *cobra.Command, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return out.String(), errOut.String(), err
}

func needPython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
}

func TestBundleInspect(t *testing.T) {
	needPython(t)
	path := bundleFile(t, taskbundlev2.RuntimePython, "def run(): return 1\n")
	archive, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := execute(t, newBundleInspectCmd(), "", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"digest: " + taskbundlev2.DigestOf(archive), "files:  1, 20 bytes", "job#run", "idempotent_with_key",
		"This machine runs python-any with Python 3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}

	out, _, err = execute(t, newBundleInspectCmd(), "", path, "--json")
	var manifest taskbundlev2.Manifest
	if err != nil || json.Unmarshal([]byte(out), &manifest) != nil || manifest.Name != "job" {
		t.Errorf("--json: %v\n%s", err, out)
	}

	out, _, err = execute(t, newBundleInspectCmd(), "", bundleFile(t, taskbundlev2.RuntimeWASI, ""))
	if err != nil || !strings.Contains(out, `This machine cannot run it: `) || !strings.Contains(out, `runtime "wasi"`) {
		t.Errorf("a runtime that is not supported: %v\n%s", err, out)
	}

	const why = "requires python >=99, and this machine has 3."
	future := bundleFileFor(t, taskbundlev2.RuntimePython, ">=99", "def run(): return 1\n")
	out, _, err = execute(t, newBundleInspectCmd(), "", future)
	if err != nil || !strings.Contains(out, "python >=99 ") || !strings.Contains(out, why) {
		t.Errorf("a version that is not here: %v\n%s", err, out)
	}
	if _, _, err := execute(t, newBundleRunCmd(), "", future); err == nil || !strings.Contains(err.Error(), why) {
		t.Errorf("ran it: %v", err)
	}

	cut := tempFile(t, "cut.tar.gz", string(archive[:len(archive)/2]))
	if out, _, err := execute(t, newBundleInspectCmd(), "", cut); err == nil || out != "" {
		t.Errorf("half a bundle: %v\n%s", err, out)
	}
}

// pipelineFile is a pipeline with a task that takes rows with a whole number n.
func pipelineFile(t *testing.T, parameters string) string {
	t.Helper()
	return tempFile(t, "pipeline.yaml", `
ir_version: "2.2"
name: p
`+parameters+`
nodes:
  - {id: other, type: code, name: Other, config: {script: "x = 1"}}
  - id: job
    type: task
    name: Job
    config:
      timeout: 1
      max_memory_mb: 777
      task_bundle: {format: brokoli.task-bundle/v2, digest: "sha256:`+strings.Repeat("0", 64)+`"}
    interface:
      contract: brokoli.task-interface/v1
      inputs: {input: {value: {kind: dataset, row: {kind: struct, fields: [{name: n, type: {kind: int64}}]}}}}
      outputs: {result: {value: {kind: dataset}}}
edges: []
`)
}

func TestBundleRun(t *testing.T) {
	needPython(t)
	const show = "import os\ndef run(**kw):\n    print('hello')\n    key = os.environ.pop('BROKOLI_EFFECT_IDEMPOTENCY_KEY')\n" +
		"    assert len(key) > 20\n    return "
	rows := `{"n":9007199254740993,"b":{"$bptd":"bytes","value":"AP8="}}` + "\n" + `{"n":2,"b":null}` + "\n"
	echo := bundleFile(t, taskbundlev2.RuntimePython, show+"kw['input']\n")
	arguments := bundleFile(t, taskbundlev2.RuntimePython, show+"[{'got': repr(sorted((k, v) for k, v in kw.items() if k != 'input'))}]\n")
	plain := pipelineFile(t, "params: {region: emea, day: monday}")
	typed := pipelineFile(t, "parameters:\n  size: {type: {kind: int64}, default: 3}\n  name: {type: {kind: string}, required: true}")

	raw, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	twoTasks := tempFile(t, "two.yaml", strings.Replace(string(raw), "edges: []", "  - {id: last, type: task, name: Last, config: {}}\nedges: []", 1))

	for name, c := range map[string]struct {
		args        []string
		stdin       string
		want, wrong string
	}{
		"rows keep their values":           {[]string{echo, "--input", tempFile(t, "r", rows)}, "", `{"b":{"$bptd":"bytes","value":"AP8="},"n":9007199254740993}` + "\n" + `{"b":null,"n":2}` + "\n", ""},
		"rows in a list from stdin":        {[]string{echo, "--input", "-"}, `[{"n":1},{"n":2}] {"n":3}`, `{"n":1}` + "\n" + `{"n":2}` + "\n" + `{"n":3}` + "\n", ""},
		"a value without an input":         {[]string{bundleFile(t, "python", show+"7\n")}, "", `{"result":7}` + "\n", ""},
		"rows without an input":            {[]string{bundleFile(t, "python", show+"[{'a': 1}]\n"), "--returns", "dataset"}, "", `{"a":1}` + "\n", ""},
		"parameters are text":              {[]string{arguments, "--returns", "dataset", "--param", "a=1", "--param", "b=x=y"}, "", `{"got":"[('a', '1'), ('b', 'x=y')]"}` + "\n", ""},
		"the pipeline's parameters":        {[]string{arguments, "--pipeline", plain, "--param", "day=friday"}, "", `{"got":"[('day', 'friday'), ('region', 'emea')]"}` + "\n", ""},
		"declared parameters have a type":  {[]string{arguments, "--pipeline", typed, "--param", "size=5", "--param", "name=x y"}, "", `{"got":"[('name', 'x y'), ('size', 5)]"}` + "\n", ""},
		"a text of several numbers":        {[]string{arguments, "--pipeline", typed, "--param", "name=5 6"}, "", `{"got":"[('name', '5 6'), ('size', 3)]"}` + "\n", ""},
		"the pipeline's limits":            {[]string{bundleFile(t, "python", "import os\nprint('hello')\ndef run(**kw): return [{'mb': os.environ['BROKED_LIMIT_MEMORY_MB']}]\n"), "--pipeline", plain, "--timeout", "9s"}, "", `{"mb":"777"}` + "\n", ""},
		"declared parameters have default": {[]string{arguments, "--pipeline", typed, "--node", "job", "--param", `name="5"`}, "", `{"got":"[('name', '5'), ('size', 3)]"}` + "\n", ""},

		"a parameter is missing":         {[]string{arguments, "--pipeline", typed}, "", "", `"name"`},
		"a row breaks the contract":      {[]string{echo, "--pipeline", plain, "--input", "-"}, `{"n":"x"}`, "", "input violates its declared contract"},
		"the pipeline's timeout":         {[]string{bundleFile(t, "python", "import time\ndef run(**kw): time.sleep(20)\n"), "--pipeline", plain}, "", "", "did not finish within its timeout of 1s"},
		"--timeout":                      {[]string{bundleFile(t, "python", "import time\ndef run(**kw): time.sleep(20)\n"), "--timeout", "300ms"}, "", "", "did not finish within its timeout of 1s"},
		"the task fails":                 {[]string{bundleFile(t, "python", "def run(): raise ValueError('no good')\n")}, "", "", "ValueError: no good"},
		"which of two tasks":             {[]string{echo, "--pipeline", twoTasks}, "", "", "name one with --node: job, last"},
		"no such node":                   {[]string{echo, "--pipeline", plain, "--node", "other"}, "", "", `no task "other"; its tasks are job`},
		"a node of no pipeline":          {[]string{echo, "--node", "job"}, "", "", "needs --pipeline"},
		"two that say what it returns":   {[]string{echo, "--pipeline", plain, "--returns", "scalar"}, "", "", "give one of them"},
		"it returns nothing that exists": {[]string{echo, "--returns", "rows"}, "", "", "one of [dataset scalar artifact collection]"},
		"not a parameter":                {[]string{echo, "--param", "x"}, "", "", "name=value"},
		"a row that is no object":        {[]string{echo, "--input", "-"}, `{"n":1} [2]`, "", "row 2 is not a JSON object"},
		"a row that is cut":              {[]string{echo, "--input", "-"}, `{"n":1} {"n"`, "", "after 1 row(s)"},
		"a file and nowhere to keep it":  {[]string{bundleFile(t, "python", show+"b'xy'\n"), "--returns", "artifact"}, "", "", "no artifact blob store"},
	} {
		t.Run(name, func(t *testing.T) {
			out, said, err := execute(t, newBundleRunCmd(), c.stdin, c.args...)
			if c.wrong != "" {
				if err == nil || !strings.Contains(err.Error(), c.wrong) {
					t.Errorf("error %v, want one with %q", err, c.wrong)
				}
				return
			}
			if err != nil || out != c.want {
				t.Errorf("%v, output\n%swant\n%s", err, out, c.want)
			}
			if !strings.Contains(said, "hello\n") || !strings.Contains(said, "done for real") {
				t.Errorf("standard error:\n%s", said)
			}
		})
	}
}

// A JDK describes itself in three lines.
func TestBundleInspectNamesTheRuntimeInALine(t *testing.T) {
	jdk(t)
	out, _, err := execute(t, newBundleInspectCmd(), "", bundleFile(t, taskbundlev2.RuntimeJVM, ""))
	_, runs, found := strings.Cut(out, "This machine runs jvm-any with ")
	if err != nil || !found || strings.Count(runs, "\n") != 1 {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestBundleRunWritesFiles(t *testing.T) {
	needPython(t)
	files, out := t.TempDir(), filepath.Join(t.TempDir(), "out.ndjson")
	path := bundleFile(t, taskbundlev2.RuntimePython, "def run(): return b'xy'\n")
	if stdout, _, err := execute(t, newBundleRunCmd(), "", path, "--returns", "artifact", "--files", files, "--out", out); err != nil || stdout != "" {
		t.Fatalf("%v, output %q", err, stdout)
	}
	kept, _ := filepath.Glob(filepath.Join(files, "*", "*.blob"))
	if len(kept) != 1 {
		t.Fatalf("files %v, want one", kept)
	}
	if content, err := os.ReadFile(kept[0]); err != nil || string(content) != "xy" {
		t.Errorf("file %q, %v", content, err)
	}
	if row, err := os.ReadFile(out); err != nil || !strings.Contains(string(row), "size_bytes\":2") {
		t.Errorf("output %s, %v", row, err)
	}
}

// Rows for a task that takes none would be left out without a word.
func TestBundleRunRefusesRowsNobodyReads(t *testing.T) {
	pipeline := pipelineFile(t, "")
	raw, err := os.ReadFile(pipeline)
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(raw), "      inputs:")
	pipeline = tempFile(t, "p.yaml", head+"      inputs: {}\n      outputs: {result: {value: {kind: dataset}}}\nedges: []\n")
	_, _, err = execute(t, newBundleRunCmd(), `{"n":1}`, bundleFile(t, "python", "def run(): return []\n"), "--pipeline", pipeline, "--input", "-")
	if err == nil || !strings.Contains(err.Error(), "declares no input") {
		t.Errorf("error %v", err)
	}
}
