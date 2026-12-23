package engine

import (
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// A whole pipeline: a source took a path that refused BigQuery, which tests
// that called the query function themselves did not see.
func TestBigQuerySourceAndSinkInARun(t *testing.T) {
	if os.Getenv("BROKOLI_BIGQUERY_ENDPOINT") == "" {
		t.Skip("set BROKOLI_BIGQUERY_ENDPOINT to run the BigQuery emulator test")
	}
	t.Cleanup(netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true}))
	const uri = "bigquery://test/brokoli_test"
	const rows = 2*streamBatchRows + 500
	from, to := fmt.Sprintf("run_from_%d", time.Now().UnixNano()), fmt.Sprintf("run_to_%d", time.Now().UnixNano())
	config, auth := map[string]interface{}{}, googleAuth{}
	query := func(q string) *common.DataSet {
		t.Helper()
		ds, err := QueryBigQuery(t.Context(), uri, q, config, auth)
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	for _, table := range []string{from, to} {
		query(fmt.Sprintf("CREATE TABLE %s (id INT64, name STRING)", table))
	}
	data := &common.DataSet{Columns: []string{"id", "name"}}
	for i := range rows {
		data.Rows = append(data.Rows, common.DataRow{"id": int64(i), "name": fmt.Sprint("n", i)})
	}
	if err := LoadBigQuery(t.Context(), uri, from, ModeAppend, data, config, auth); err != nil {
		t.Fatal(err)
	}

	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := drainEngineOnCleanup(t, NewEngine(st))
	out := filepath.Join(t.TempDir(), "out.csv")
	now := time.Now().UTC()
	p := &models.Pipeline{ID: "bq-run", Name: "bq", Enabled: true, CreatedAt: now, UpdatedAt: now,
		Nodes: []models.Node{
			{ID: "Read-Orders", Type: models.NodeTypeSourceDB, Name: "read", Config: map[string]interface{}{
				"uri": uri, "query": "SELECT id, name FROM " + from + " ORDER BY id"}},
			{ID: "load", Type: models.NodeTypeSinkDB, Name: "load", Config: map[string]interface{}{"uri": uri, "table": to}},
			{ID: "file", Type: models.NodeTypeSinkFile, Name: "file", Config: map[string]interface{}{"path": out, "format": "csv"}},
		},
		Edges: []models.Edge{{From: "Read-Orders", To: "load"}, {From: "Read-Orders", To: "file"}},
	}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	if run := mustRun(t, eng, p.ID); run.Status != models.RunStatusSuccess {
		t.Fatalf("run: %s", run.Error)
	}
	if n := len(query("SELECT id FROM " + to).Rows); n != rows {
		t.Errorf("%d rows were loaded, want %d", n, rows)
	}
	text, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(text)), "\n")
	if len(lines) != rows+1 || lines[rows] != fmt.Sprintf("%d,n%d", rows-1, rows-1) {
		t.Errorf("%d lines ending %q", len(lines), lines[len(lines)-1])
	}
}

func TestBigQueryValues(t *testing.T) {
	rat := func(s string) *big.Rat {
		r, ok := new(big.Rat).SetString(s)
		if !ok {
			t.Fatal(s)
		}
		return r
	}
	field := func(typ bigquery.FieldType) *bigquery.FieldSchema { return &bigquery.FieldSchema{Name: "f", Type: typ} }
	day := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	record := &bigquery.FieldSchema{Name: "f", Type: bigquery.RecordFieldType, Repeated: true, Schema: bigquery.Schema{
		{Name: "sku", Type: bigquery.StringFieldType}, {Name: "price", Type: bigquery.NumericFieldType}}}

	for name, tc := range map[string]struct {
		in    bigquery.Value
		field *bigquery.FieldSchema
		want  interface{}
	}{
		"null":           {nil, field(bigquery.NumericFieldType), nil},
		"int":            {int64(1) << 60, field(bigquery.IntegerFieldType), int64(1) << 60},
		"decimal":        {rat("1.25"), field(bigquery.NumericFieldType), 1.25},
		"whole decimal":  {rat("1200"), field(bigquery.NumericFieldType), int64(1200)},
		"long decimal":   {rat("-12345678901234567890.123456789"), field(bigquery.NumericFieldType), "-12345678901234567890.123456789"},
		"smallest":       {rat("0.00000000000000000000000000000000000001"), field(bigquery.BigNumericFieldType), 1e-38},
		"date":           {civil.DateOf(day), field(bigquery.DateFieldType), day},
		"datetime":       {civil.DateTimeOf(day.Add(90 * time.Minute)), field(bigquery.DateTimeFieldType), day.Add(90 * time.Minute)},
		"time":           {civil.Time{Hour: 5, Minute: 6, Second: 7}, field(bigquery.TimeFieldType), "05:06:07"},
		"unbounded date": {&bigquery.RangeValue{Start: civil.DateOf(day)}, field(bigquery.RangeFieldType), map[string]interface{}{"start": day, "end": nil}},
		"array of records": {
			[]bigquery.Value{[]bigquery.Value{"a", rat("0.5")}, []bigquery.Value{"b", nil}}, record,
			[]interface{}{map[string]interface{}{"sku": "a", "price": 0.5}, map[string]interface{}{"sku": "b", "price": nil}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := bigQueryValue(tc.in, tc.field); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestBigQueryLabel(t *testing.T) {
	for in, want := range map[string]string{
		"read_orders-1":         "read_orders-1",
		"Read Orders":           "read-orders",
		"café":                  "caf-",
		strings.Repeat("a", 80): strings.Repeat("a", 63),
	} {
		if got := bigQueryLabel(in); got != want {
			t.Errorf("bigQueryLabel(%q) = %q, want %q", in, got, want)
		}
	}
}
