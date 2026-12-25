package plugins

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

var acmeClean = NodeTypeDecl{Type: "acme_clean", Kind: KindTransform}

func transformNode(input *common.DataSet) extensions.ExecutionContext {
	ctx := acmeNode("acme_clean", "r1")
	ctx.Config = map[string]any{"keep": "eu"}
	if input != nil {
		ctx.InputData = input
	}
	return ctx
}

func TestATransformGetsItsConfigAndMakesNewRecords(t *testing.T) {
	mgr := scriptManager(t, `
[ "$1" = transform ] || exit 9
read -r header; echo "config: $header" >&2
sed 's/"zone":"eu"/"zone":"EU","seen":true/'`, acmeClean)
	if !mgr.CanHandle("acme_clean") {
		t.Fatal("the transform is not run")
	}
	if caps, ok := mgr.DeclaredCapabilities("acme_clean"); !ok || !reflect.DeepEqual(caps, []string{"compute"}) {
		t.Errorf("capabilities %v, %v", caps, ok)
	}

	res, err := mgr.Execute(transformNode(&common.DataSet{
		Columns: []string{"zone", "id", "a \"b\""},
		Rows:    []common.DataRow{{"zone": "eu", "id": int64(pastFloat), "a \"b\"": nil}, {"zone": "us", "id": 0.5}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := &common.DataSet{
		Columns: []string{"zone", "seen", "id", "a \"b\""},
		Rows: []common.DataRow{
			{"zone": "EU", "seen": true, "id": int64(pastFloat), "a \"b\"": nil},
			{"zone": "us", "id": 0.5, "a \"b\"": nil},
		},
	}
	if !reflect.DeepEqual(res.OutputData, want) {
		t.Errorf("output %#v", res.OutputData)
	}
	if res.RowCount != 2 {
		t.Errorf("row count %d", res.RowCount)
	}
	if got := strings.Join(res.Logs, "\n"); !strings.Contains(got, `config: {"config":{"keep":"eu"}}`) {
		t.Errorf("log %s", got)
	}
}

// A plugin that passes a cell of bytes on returns the same bytes.
func TestATransformGetsBytes(t *testing.T) {
	mgr := scriptManager(t, `
[ "$1" = transform ] || exit 9
read -r header
while read -r line; do echo "got $line" >&2; echo "$line"; done
echo '{"type":"record","data":{"v":{"$brokoli:bytes":"/w=="},"o":{"$brokoli:bytes":"/w==","more":1}}}'`, acmeClean)
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	input := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": common.Binary(all)}, {"v": common.Binary("")}, {"v": "text"}, {"v": nil}}}
	res, err := mgr.Execute(transformNode(input))
	if err != nil {
		t.Fatal(err)
	}
	want := []common.DataRow{{"v": common.Binary(all)}, {"v": common.Binary("")}, {"v": "text"}, {"v": nil},
		{"v": common.Binary("\xff"), "o": map[string]any{"$brokoli:bytes": "/w==", "more": int64(1)}}}
	for i, row := range want {
		if got := res.OutputData.(*common.DataSet).Rows[i]; !reflect.DeepEqual(got["v"], row["v"]) || !reflect.DeepEqual(got["o"], row["o"]) {
			t.Errorf("row %d: %#v", i, got)
		}
	}
	if got := strings.Join(res.Logs, "\n"); !strings.Contains(got, `{"v":{"$brokoli:bytes":""}}`) {
		t.Errorf("the plugin got %.300s", got)
	}

	mgr = scriptManager(t, `cat >/dev/null; echo '{"type":"record","data":{"v":{"$brokoli:bytes":"no base64"}}}'`, acmeClean)
	if _, err := mgr.Execute(transformNode(input)); err == nil || !strings.Contains(err.Error(), `column "v": illegal base64`) {
		t.Errorf("wrong base64: %v", err)
	}
}

// The input is several times what the pipes hold. A plugin that answers each
// record blocks unless the host reads while it writes.
func TestATransformOfMoreThanAPipeHolds(t *testing.T) {
	input := &common.DataSet{Columns: []string{"id", "text"}}
	for i := range 20_000 {
		input.Rows = append(input.Rows, common.DataRow{"id": int64(i), "text": strings.Repeat("x", 100)})
	}
	for name, script := range map[string]string{
		"each record as it comes": `read -r header; exec cat`,
		"all at the end":          `read -r header; exec sort -r`,
	} {
		t.Run(name, func(t *testing.T) {
			res, err := scriptManager(t, script, acmeClean).Execute(transformNode(input))
			if err != nil {
				t.Fatal(err)
			}
			if res.RowCount != len(input.Rows) {
				t.Errorf("%d rows, want %d", res.RowCount, len(input.Rows))
			}
		})
	}
}

func TestAFailedTransformSaysWhy(t *testing.T) {
	many := &common.DataSet{Columns: []string{"id"}}
	for i := range 50_000 {
		many.Rows = append(many.Rows, common.DataRow{"id": int64(i)})
	}
	for name, c := range map[string]struct {
		script string
		input  *common.DataSet
		want   string
	}{
		"its own error":          {`echo '{"type":"error","message":"no such zone"}'; exit 1`, many, "plugin acme transform: no such zone"},
		"an error status":        {`cat >/dev/null; echo '{"type":"status","status":"error","message":"half done"}'`, many, "plugin acme transform: half done"},
		"a crash":                {`exit 3`, many, "exit status 3"},
		"input that is not read": {`head -n 5`, many, "it ended before it had read all its records"},
		"no input":               {`cat`, nil, `transform node "acme_clean" requires input data`},
		"an older plugin":        {`echo "{\"type\":\"error\",\"message\":\"unknown command $1\"}"; exit 1`, many, "unknown command transform"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := scriptManager(t, c.script, acmeClean).Execute(transformNode(c.input))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want %q", err, c.want)
			}
			if res != nil && res.OutputData != nil {
				t.Errorf("a failed transform returned %v", res.OutputData)
			}
		})
	}
}

func TestATransformWithoutRows(t *testing.T) {
	res, err := scriptManager(t, `read -r header; exec cat`, acmeClean).Execute(transformNode(&common.DataSet{Columns: []string{"id"}}))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(res.RowCount, len(res.OutputData.(*common.DataSet).Rows)); got != "0 0" {
		t.Errorf("rows %s", got)
	}
}
