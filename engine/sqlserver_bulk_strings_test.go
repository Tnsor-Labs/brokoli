package engine

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestSQLServerBulkValueConvertsStringsLikeTheServer(t *testing.T) {
	for _, tc := range []struct {
		in, typ string
		want    any // nil means refused
	}{
		{"42", "int", int64(42)},
		{" -7 ", "bigint", int64(-7)},
		{"+3", "smallint", int64(3)},
		{"", "int", int64(0)},
		{"1.5", "int", nil},
		{"x", "bigint", nil},
		{"300", "tinyint", nil},
		{"-1", "tinyint", nil},
		{"2147483648", "int", nil},
		{"9223372036854775808", "bigint", nil},
		{"2.5", "float", 2.5},
		{" 1e3 ", "real", 1000.0},
		{"", "float", 0.0},
		{"NaN", "float", nil},
		{"TRUE", "bit", true},
		{"0", "bit", false},
		{"", "bit", false},
		{"-1", "bit", true},
		{"42", "bit", true},
		{"yes", "bit", nil},
		// Other columns take the string as it is.
		{"2026-10-31", "datetime2", time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)},
		{" padded ", "nvarchar", " padded "},
		{"12.30", "decimal", "12.30"},
	} {
		got, err := sqlServerColumn{typ: tc.typ, precision: 10, scale: 2}.converter()(tc.in)
		if tc.want == nil {
			if err == nil {
				t.Errorf("%q into %s = %v, want refused", tc.in, tc.typ, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q into %s = %v (%v), want %v", tc.in, tc.typ, got, err, tc.want)
		}
	}
	// Numbers bound for an integer column are range-checked: the driver
	// truncated their bytes, storing 300 in a tinyint as 44.
	for _, tc := range []struct {
		in   any
		typ  string
		want any
	}{
		{int64(300), "tinyint", nil},
		{int64(255), "tinyint", int64(255)},
		{int64(1) << 40, "int", nil},
		{int64(1) << 40, "bigint", int64(1) << 40},
		{uint64(1) << 63, "bigint", nil},
		{2.9, "int", int64(2)},
		{1e10, "int", nil},
		{1e19, "bigint", nil},
		{int64(300), "bit", true},
		{int64(0), "bit", false},
		{0.5, "bit", true},
		{true, "bit", true},
	} {
		got, err := sqlServerColumn{typ: tc.typ, precision: 10, scale: 2}.converter()(tc.in)
		if tc.want == nil {
			if err == nil {
				t.Errorf("%v into %s = %v, want refused", tc.in, tc.typ, got)
			}
		} else if err != nil || got != tc.want {
			t.Errorf("%v into %s = %v (%v), want %v", tc.in, tc.typ, got, err, tc.want)
		}
	}
}

// The bulk path must store what the statement path stores, or refuse the
// value: the server turns some into another one, and those are marked.
func TestSQLServerBulkValuesMatchTheStatementPath(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_SQLSERVER_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_SQLSERVER_URL not set")
	}
	offset := time.Date(2024, 2, 29, 1, 2, 3, 456789000, time.FixedZone("", 2*3600))
	numbers := valueList{"42", " 42 ", "+42", "-1", "1.5", "1e3", " 2.50 ", "x",
		"9223372036854775807", "true", "FALSE", "1", "0", " true ", "yes", "300", "2147483648",
		int64(300), int64(-1), int64(1) << 40, int64(32768), 2.5, 1e10, int64(7), true, false,
		json.Number("7"), json.Number("12.50"), json.Number("1e3"), uint8(9)}
	decimals := append(valueList{refusedValue{" "}, refusedValue{"1,000"}, "2.345", "-2.345", "0.005", "-0.004", ".5", "12345678901.5", "00000000000001.10",
		2.345, -0.005, 0.1, 1e15, 1e21, 1e300, int64(math.MaxInt64), uint64(math.MaxUint64), float32(0.5)}, numbers...)
	// A blank text is 0 in a money column, and an error in a decimal one.
	moneys := append(valueList{"", " ", "214748.3647", "214748.36475", "214748.3648", "-214748.3648", "-214748.3649",
		"922337203685477.5807", "922337203685477.5808", "-922337203685477.5808", "-922337203685477.5809"}, decimals[1:]...)
	texts := valueList{"", " a ", "it's", `a\b`, "5", "é", "ñandú", "a\x00b", "123456789", int64(-1), int64(7), 2.5, 0.1, true, false,
		json.Number("12.50"), map[string]any{"a": int64(1)}, refusedValue{common.Binary("\x00\xff")}}
	foreign := valueList{"Привет", "東京", "ł"}
	refuse := func(vs valueList) valueList {
		out := valueList{}
		for _, v := range vs {
			out = append(out, refusedValue{v})
		}
		return out
	}
	times := valueList{refusedValue{""}, "2024-02-29", "20240229", "2024-02-29 01:02", "2024-02-29T01:02:03", "2024-02-29T01:02:03Z",
		"2024-02-29 01:02:03.45", "2024-02-30", "x", "29/02/2024",
		"2024-02-29 23:59:59", "1752-12-31", "1899-12-31", "2079-06-06", "2079-06-07",
		time.Date(2024, 12, 31, 23, 59, 59, 0, time.UTC), time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC)}

	compareWritePaths(t, writePaths{
		uri: uri, dialect: "sqlserver", create: "(v %s)", clear: "DELETE FROM ",
		read: func(typ string) string {
			style := ""
			switch {
			case strings.HasPrefix(typ, "date"), typ == "smalldatetime":
				style = ", 121"
			case typ == "float", typ == "real":
				style = ", 3"
			case typ == "money", typ == "smallmoney":
				style = ", 2"
			}
			return "CONVERT(nvarchar(100), v" + style + ")"
		},
	}, []valueCase{
		{[]string{"int", "bigint", "smallint", "tinyint", "float", "real", "bit"}, append(valueList{"", "1,000"}, numbers...)},
		{[]string{"decimal(10,2)", "decimal(38,10)", "numeric(5,0)"}, decimals},
		{[]string{"money", "smallmoney"}, moneys},
		{[]string{"varchar(20)", "char(8)"}, append(refuse(foreign), texts...)},
		{[]string{"nvarchar(20)", "nchar(8)", "nvarchar(max)"}, append(append(valueList{}, foreign...), texts...)},
		{[]string{"varchar(20) collate Latin1_General_100_CI_AS_SC_UTF8"}, append(append(valueList{}, foreign...), texts...)},
		{[]string{"varchar(20) collate Cyrillic_General_CI_AS", "varchar(20) collate Japanese_CI_AS"}, append(refuse(foreign), "abc")},
		{[]string{"date", "datetime", "datetime2", "smalldatetime"}, append(valueList{refusedValue{"13:45"}}, times...)},
		{[]string{"date", "datetime2", "time", "nvarchar(40)"}, valueList{offset, "2024-02-29T01:02:03.456789+02:00"}},
		{[]string{"datetimeoffset"}, append(valueList{"2024-02-29T01:02:03.45+02:00"}, times...)},
		{[]string{"time"}, valueList{"13:45", "13:45:01.5", "2024-02-29 13:45:01", "25:00", "x"}},
		{[]string{"uniqueidentifier"}, valueList{"9c858901-8a57-4791-81fe-4c455b099bc9", "x"}},
		{[]string{"xml"}, valueList{"<a>é</a>", "<a>東京</a>", "x"}},
	})
}

// Text goes into a varchar column in the encoding of its database.
func TestSQLServerBulkTextInTheEncodingOfTheDatabase(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_SQLSERVER_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_SQLSERVER_URL not set")
	}
	db := openFor(t, uri)
	const name = "brokoli_encoding"
	for collation, text := range map[string]string{
		"Cyrillic_General_CI_AS":           "Привет",
		"Greek_CI_AS":                      "Γειά",
		"Japanese_CI_AS":                   "東京ｱ",
		"Chinese_PRC_CI_AS":                "北京",
		"Korean_Wansung_CI_AS":             "서울",
		"Chinese_Taiwan_Stroke_CI_AS":      "臺北",
		"Latin1_General_100_CI_AS_SC_UTF8": "é 東京 Привет",
		"SQL_Latin1_General_CP1_CI_AS":     "€ é ñ",
		"SQL_Latin1_General_CP850_CI_AS":   "é ñ",
		"Vietnamese_CI_AS":                 "đ",
		"Thai_CI_AS":                       "ไทย",
	} {
		drop := "IF DB_ID('" + name + "') IS NOT NULL BEGIN ALTER DATABASE " + name + " SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE " + name + " END"
		if _, err := db.Exec(drop + "; CREATE DATABASE " + name + " COLLATE " + collation); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE " + name + ".dbo.v (v varchar(40))"); err != nil {
			t.Fatal(err)
		}
		_, err := bulkWriteRowsContext(context.Background(), copyBatchesToSQLServer, strings.Replace(uri, "database=master", "database="+name, 1),
			SQLGenConfig{Table: "v", Mode: ModeAppend, Dialect: "sqlserver"},
			&common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": text}}})
		if err != nil {
			t.Errorf("%s: %v", collation, err)
		} else {
			var got string
			if err := db.QueryRow("SELECT CONVERT(nvarchar(40), v) FROM " + name + ".dbo.v").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != text {
				t.Errorf("%s: stored %q, want %q", collation, got, text)
			}
		}
		if _, err := db.Exec(drop); err != nil {
			t.Fatal(err)
		}
	}
}
