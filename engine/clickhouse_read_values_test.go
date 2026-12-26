package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestClickHouseValuesLeaveAsTheyAre(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_CLICKHOUSE_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_CLICKHOUSE_URL not set")
	}
	const most = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	columns := []struct{ name, typ, value, asJSON string }{
		{"wide", "Int128", "-5", `-5`},
		{"widest", "UInt256", "'" + most + "'", `"` + most + `"`},
		{"maybe", "Nullable(Int256)", "NULL", `null`},
		{"wides", "Array(Nullable(UInt256))", "[5, NULL, toUInt256('" + most + "')]", `[5,null,"` + most + `"]`},
		{"small", "Array(UInt8)", "[1, 200]", `[1,200]`},
		{"none", "Array(UInt8)", "[]", `[]`},
		{"gaps", "Array(Nullable(UInt8))", "[1, NULL]", `[1,null]`},
		{"nested", "Array(Array(UInt8))", "[[1], [2, 3]]", `[[1],[2,3]]`},
		{"bykey", "Map(String, Array(UInt8))", "map('k', [1])", `{"k":[1]}`},
		{"ip4", "IPv4", "'10.0.0.1'", `"10.0.0.1"`},
		{"ip6", "Nullable(IPv6)", "'2001:db8::1'", `"2001:db8::1"`},
		{"ips", "Array(IPv4)", "['10.0.0.1']", `["10.0.0.1"]`},
		{"others", "Array(UInt16)", "[7]", `[7]`},
		{"texts", "Array(LowCardinality(String))", "['a', '']", `["a",""]`},
		{"days", "Array(Date)", "['2020-01-02']", `["2020-01-02T00:00:00Z"]`},
		{"prices", "Array(Decimal(9, 2))", "[2.55]", `["2.55"]`},
		{"byname", "Map(LowCardinality(String), Float64)", "map('a', 1.5)", `{"a":1.5}`},
		{"bynumber", "Map(UInt16, String)", "map(7, 'x')", `{"7":"x"}`},
		{"empty", "Map(String, UInt8)", "map()", `{}`},
	}
	var types, values []string
	for _, c := range columns {
		types, values = append(types, c.name+" "+c.typ), append(values, c.value)
	}
	db, err := sql.Open("clickhouse", uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	exec := func(statement string) {
		t.Helper()
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	for _, table := range []string{"brokoli_values", "brokoli_values_copy"} {
		exec("DROP TABLE IF EXISTS " + table)
		t.Cleanup(func() { exec("DROP TABLE IF EXISTS " + table) })
		exec("CREATE TABLE " + table + " (" + strings.Join(types, ", ") + ") ENGINE = MergeTree ORDER BY tuple()")
	}
	exec("INSERT INTO brokoli_values VALUES (" + strings.Join(values, ", ") + ")")

	check := func(t *testing.T, table string) {
		t.Helper()
		ds, err := QueryDatabase(uri, "SELECT * FROM "+table)
		if err != nil || len(ds.Rows) != 1 {
			t.Fatalf("read %s: %v, %v", table, ds, err)
		}
		for _, c := range columns {
			v := ds.Rows[0][c.name]
			raw, err := json.Marshal(v)
			if err != nil || string(raw) != c.asJSON {
				t.Errorf("%s: a %s is %s (%T), want %s (%v)", table, c.typ, raw, v, c.asJSON, err)
			}
			if want := strings.Trim(c.asJSON, `"`); v != nil && valueText(v) != want {
				t.Errorf("%s: a %s has the text %s, want %s", table, c.typ, valueText(v), want)
			}
		}
	}
	check(t, "brokoli_values")

	for _, plane := range []string{"", "interpreted"} {
		t.Run("a copy "+plane, func(t *testing.T) {
			t.Setenv("BROKOLI_DATA_PLANE", plane)
			exec("TRUNCATE TABLE brokoli_values_copy")
			eng, st := newExecCtxTestEngine(t)
			p := &models.Pipeline{ID: "chvalues", Name: "Values", Enabled: true, Nodes: []models.Node{
				{ID: "src", Type: models.NodeTypeSourceDB, Name: "From", Config: map[string]any{"uri": uri, "query": "SELECT * FROM brokoli_values"}},
				{ID: "code", Type: models.NodeTypeCode, Name: "Same", Config: map[string]any{"script": "output_data = {'columns': columns, 'rows': rows}"}},
				{ID: "dst", Type: models.NodeTypeSinkDB, Name: "To", Config: map[string]any{"uri": uri, "table": "brokoli_values_copy", "mode": "append"}},
			}, Edges: []models.Edge{{From: "src", To: "code"}, {From: "code", To: "dst"}}}
			if err := st.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			if r, err := eng.RunPipeline(p.ID); err != nil || r.Status != models.RunStatusSuccess {
				t.Fatalf("run: %+v, %v", r, err)
			}
			check(t, "brokoli_values_copy")
		})
	}

	for _, e := range []string{"map('k', toInt256(5))", "map('k', toNullable(toUInt128(5)))", "map(toInt128(5), 'x')", "tuple(toInt128(5), 'x')", "[tuple('x', toUInt256(5))]"} {
		_, err := QueryDatabase(uri, "SELECT "+e+" AS v")
		if err == nil || !strings.Contains(err.Error(), "toString(v)") {
			t.Errorf("%s: %v, want it refused with what to do", e, err)
		}
	}
	if _, err := QueryDatabase(uri, "SELECT map('k', 5) AS a, tuple(1, 'x') AS b, map('k', [toInt128(5)]) AS c"); err != nil {
		t.Errorf("a map and a tuple the driver can read: %v", err)
	}
}

func TestClickHouseConvertsEachOfAList(t *testing.T) {
	for _, c := range []struct {
		typ   string
		value any
		want  string // as JSON, or the error when it has no JSON
	}{
		{"Array(UInt8)", []any{int64(1), "2"}, `[1,2]`},
		{"Array(UInt8)", "[1, 2]", `[1,2]`},
		{"Array(UInt8)", common.Binary("\x01\x02"), `"AQI="`},
		{"Array(UInt8)", nil, `null`},
		{"Array(UInt8)", []any{int64(300)}, "it is out of range"},
		{"Array(Array(UInt8))", []any{[]any{int64(-1)}}, "it is out of range"},
		{"Array(UInt8)", "hello", "it is not JSON"},
		{"Array(UInt8)", "null", "it is not JSON"},
		{"Array(UInt8)", "5", "it is of another kind"},
		{"Array(UInt8)", map[string]any{"a": int64(1)}, "it is of another kind"},
		{"Map(String, UInt8)", []any{int64(1)}, "it is of another kind"},
		{"Map(String, UInt8)", map[string]any{"a": int64(300)}, "it is out of range"},
		{"Map(UInt8, UInt8)", `{"7": 8, "9": null}`, `"map[7:8 9:\u003cnil\u003e]"`},
		{"Map(UInt8, String)", map[string]any{"300": "a"}, "it is out of range"},
	} {
		got, err := newClickHouseColumn(c.typ, nil).converter()(c.value)
		if err != nil {
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v for a %s: %v, want %s", c.value, c.typ, err, c.want)
			}
			continue
		}
		if m, ok := got.(clickhouseMap); ok {
			got = fmt.Sprint(m)
		}
		if raw, err := json.Marshal(got); err != nil || string(raw) != c.want {
			t.Errorf("%v for a %s is %s, want %s (%v)", c.value, c.typ, raw, c.want, err)
		}
	}
}
