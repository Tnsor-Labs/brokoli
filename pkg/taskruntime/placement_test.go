package taskruntime

import (
	"slices"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
)

func bundle(payloads ...taskbundlev2.Payload) *taskbundlev2.Manifest {
	return &taskbundlev2.Manifest{Payloads: payloads}
}

var (
	python   = taskbundlev2.Payload{Runtime: "python", OS: "any", Arch: "any"}
	python39 = taskbundlev2.Payload{Runtime: "python", OS: "any", Arch: "any", Requires: ">=3.9, <3.12"}
	node     = taskbundlev2.Payload{Runtime: "node", OS: "any", Arch: "any"}
	java21   = taskbundlev2.Payload{Runtime: "jvm", OS: "any", Arch: "any", Requires: ">=21"}
	pyARM    = taskbundlev2.Payload{Runtime: "python", OS: "linux", Arch: "arm64"}
	pyMac    = taskbundlev2.Payload{Runtime: "python", OS: "darwin", Arch: "any"}
)

func TestRequired(t *testing.T) {
	for name, tc := range map[string]struct {
		manifest *taskbundlev2.Manifest
		want     []string
	}{
		"unknown":             {nil, []string{"task-runtime-v1"}},
		"no payloads":         {bundle(), []string{"task-runtime-v1"}},
		"one runtime":         {bundle(python), []string{"task-runtime-v1", "task-runtime-v1:python"}},
		"no platform is any":  {bundle(taskbundlev2.Payload{Runtime: "node"}), []string{"task-runtime-v1", "task-runtime-v1:node"}},
		"a range of versions": {bundle(python39), []string{"task-runtime-v1", "task-runtime-v1:python", "task-payload:python>=3.9,<3.12@any/any"}},
		"a platform":          {bundle(python, pyARM), []string{"task-runtime-v1", "task-runtime-v1:python", "task-payload:python@any/any|python@linux/arm64"}},
		"a choice":            {bundle(python, node), []string{"task-runtime-v1", "task-payload:python@any/any|node@any/any"}},
	} {
		if got := Required(tc.manifest); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestOffered(t *testing.T) {
	got := Offered("linux", "amd64", map[string]string{"python": "Python 3.12.3", "node": "v20.20.2", "jvm": "a build of my own"})
	want := []string{"platform:linux/amd64", "task-runtime-v1", "task-runtime-v1:jvm",
		"task-runtime-v1:node", "task-runtime-v1:node=20.20.2", "task-runtime-v1:python", "task-runtime-v1:python=3.12.3"}
	if !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if got := Offered("linux", "amd64", nil); len(got) != 0 {
		t.Errorf("a machine without a runtime offers %q", got)
	}
}

func TestATaskGoesToAWorkerThatCanRunIt(t *testing.T) {
	amd := func(versions map[string]string) []string { return Offered("linux", "amd64", versions) }
	py312 := amd(map[string]string{"python": "Python 3.12.3"})
	py310 := amd(map[string]string{"python": "Python 3.10.1"})
	onlyNode := amd(map[string]string{"node": "v20.20.2"})
	tagsOnly := []string{"task-runtime-v1", "task-runtime-v1:python"} // a worker of an older version
	for name, tc := range map[string]struct {
		manifest *taskbundlev2.Manifest
		worker   []string
		runs     bool
	}{
		"its runtime":                       {bundle(python), py312, true},
		"another runtime":                   {bundle(python), onlyNode, false},
		"no runtime":                        {bundle(python), amd(nil), false},
		"a version in the range":            {bundle(python39), py310, true},
		"a version past the range":          {bundle(python39), py312, false},
		"an older Java":                     {bundle(java21), amd(map[string]string{"jvm": `openjdk version "17.0.9"`}), false},
		"a newer Java":                      {bundle(java21), amd(map[string]string{"jvm": `openjdk version "25"`}), true},
		"another architecture":              {bundle(pyARM), py312, false},
		"its architecture":                  {bundle(pyARM), Offered("linux", "arm64", map[string]string{"python": "Python 3.12.3"}), true},
		"another system":                    {bundle(pyMac), py312, false},
		"the second of a choice":            {bundle(python, node), onlyNode, true},
		"none of a choice":                  {bundle(python, node), amd(map[string]string{"jvm": "21"}), false},
		"a choice, neither quite":           {bundle(python39, pyARM), py312, false},
		"a version it does not say":         {bundle(python39), tagsOnly, true},
		"a platform it does not say":        {bundle(pyARM), tagsOnly, true},
		"a choice, on tags":                 {bundle(node, python39), tagsOnly, true},
		"a choice, not on tags":             {bundle(node, java21), tagsOnly, false},
		"a manifest that cannot be read":    {nil, py312, true},
		"a platform that looks like a tag":  {bundle(taskbundlev2.Payload{Runtime: "node", OS: "x|python@any", Arch: "any"}), py312, false},
		"a platform that looks like a list": {bundle(taskbundlev2.Payload{Runtime: "python", OS: "x|python@any", Arch: "any"}), py312, false},
	} {
		if missing := Missing(Required(tc.manifest), tc.worker); (len(missing) == 0) != tc.runs {
			t.Errorf("%s: missing %q", name, missing)
		}
	}
}

func TestMissingNamesEveryTag(t *testing.T) {
	required := append(Required(bundle(python39)), "gpu", "eu")
	if got := Missing(required, []string{"task-runtime-v1", "eu"}); !slices.Equal(got, []string{"task-runtime-v1:python", "task-payload:python>=3.9,<3.12@any/any", "gpu"}) {
		t.Errorf("missing %q", got)
	}
	if got := Missing(nil, nil); got != nil {
		t.Errorf("missing %q", got)
	}
}
