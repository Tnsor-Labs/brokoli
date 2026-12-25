package engine

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// The bulk path must store what the statement path stores, or refuse the
// value: the server cuts a number that is too large, and moves a date to the
// first or the last one that there is.
func TestClickHouseBulkValuesMatchTheStatementPath(t *testing.T) {
	uri := clickhouseTestDSN(t)
	refuse := func(vs ...any) valueList {
		out := valueList{}
		for _, v := range vs {
			out = append(out, refusedValue{v})
		}
		return out
	}
	join := func(lists ...valueList) valueList {
		var out valueList
		for _, l := range lists {
			out = append(out, l...)
		}
		return out
	}
	numbers := valueList{"5", "", " 5 ", "2.50", "x", int64(0), int64(7), 2.5, 3.0, true, false,
		json.Number("7"), json.Number("12.50"), int(5), uint8(9)}
	instant := time.Date(2024, 2, 29, 23, 30, 0, 0, time.FixedZone("", -2*3600)) // March 1 in UTC
	compareWritePaths(t, writePaths{
		uri: uri, dialect: "clickhouse", create: "(v %s) ENGINE = Memory", clear: "TRUNCATE TABLE ",
		read: func(string) string { return "CAST(toString(v) AS Nullable(String))" },
	}, []valueCase{
		{[]string{"UInt8"}, join(numbers, valueList{"255", int64(255)}, refuse("-7", "256", int64(300), int64(-1), -1.0, 300.0, json.Number("1e3")))},
		{[]string{"Int8"}, join(numbers, valueList{"-128", int64(-128), -1.5}, refuse("128", int64(128), int64(-129)))},
		{[]string{"Int32"}, join(numbers, refuse(int64(math.MaxInt32+1), int64(math.MinInt32-1), 1e15))},
		{[]string{"UInt32"}, join(numbers, valueList{int64(math.MaxUint32)}, refuse(int64(math.MaxUint32+1), int64(-1)))},
		{[]string{"Int64"}, join(numbers, valueList{int64(math.MaxInt64), int64(math.MinInt64), "-9223372036854775808"}, refuse("9223372036854775808", uint64(math.MaxUint64), 1e21))},
		{[]string{"UInt64"}, join(numbers, valueList{"18446744073709551615", uint64(math.MaxUint64)}, refuse("18446744073709551616", int64(-1), "-1"))},
		{[]string{"Int128", "Int256"}, join(numbers, valueList{"-170141183460469231731687303715884105728", "170141183460469231731687303715884105727"})},
		{[]string{"Int128"}, refuse("170141183460469231731687303715884105728")},
		{[]string{"Float32", "Float64"}, join(numbers, valueList{"1e3", 0.5, -2.25})},
		{[]string{"Float32"}, refuse(1e300)},
		{[]string{"Bool"}, valueList{"true", "false", "1", "0", "x", true, false, int64(0), int64(7), 0.0, 0.5, json.Number("1")}},
		{[]string{"Decimal(10,2)", "Decimal(38,10)", "Decimal(18,4)"}, valueList{"2.50", "-2.345", ".5", "1e3", "1.5e-1", "", " 5 ", "x",
			int64(7), int64(-1), 2.5, 0.1, 1e6, 0.30000000000000004, true, json.Number("12.50"), "12345678901.5"}},
		{[]string{"Decimal(5,0)"}, join(valueList{"999999999"}, refuse("9999999999", int64(math.MaxInt64), 1e300, "1e30"))},
		{[]string{"String", "LowCardinality(String)", "LowCardinality(Nullable(String))"}, valueList{"", " a ", "é 東京", "it's", `a\b`, "a\x00b", int64(-1), int64(7),
			2.5, 1e6, true, false, instant, map[string]any{"a": int64(1)}, common.Binary("\x00\xff")}},
		{[]string{"FixedString(4)"}, valueList{"abcd", "ab", "abcde", int64(7), 2.5, true}},
		{[]string{"Date", "Date32"}, join(valueList{"2024-02-29", "20240229", "2024-02-29 01:02:03", "x", "", instant}, refuse("2024-02-30", "2300-01-01", "1850-01-01"))},
		{[]string{"DateTime", "DateTime('America/New_York')"}, join(valueList{"2024-02-29 01:02:03", "2024-07-01 12:00:00", "2024-02-29T01:02:03", "2024-02-29", "x", int64(1700000000)},
			refuse("1969-12-31 00:00:00", "2106-02-08 00:00:00", int64(-1), int64(math.MaxUint32+1)))},
		{[]string{"DateTime"}, valueList{time.Date(2024, 2, 29, 23, 30, 0, 0, time.UTC)}},
		{[]string{"DateTime64(3)", "DateTime64(6, 'Asia/Tokyo')"}, join(valueList{"2024-02-29 01:02:03.456", "2024-07-01 12:00:00", "1925-01-01 00:00:00", "2024-02-29"},
			refuse("2300-01-02", "1850-01-01"))},
		{[]string{"DateTime64(3)"}, valueList{instant, int64(1700000000000)}},
		{[]string{"DateTime64(9)"}, join(valueList{"2024-02-29 01:02:03.456789012"}, refuse("2290-01-01 00:00:00", "1650-01-01"))},
		// The server stores NULL for a text that it cannot read.
		{[]string{"Nullable(Int32)", "Nullable(Decimal(10,2))", "Nullable(DateTime('UTC'))"}, join(valueList{nil}, refuse("x"))},
		{[]string{"UUID"}, valueList{"9c858901-8a57-4791-81fe-4c455b099bc9", "x"}},
	})
}

// A date and time as text is in the zone of its column, wherever Brokoli runs.
func TestClickHouseTextTimeIsInTheZoneOfTheColumn(t *testing.T) {
	uri := clickhouseTestDSN(t)
	db := openFor(t, uri)
	local := time.Local
	time.Local = time.FixedZone("", 5*3600)
	t.Cleanup(func() { time.Local = local })
	const table = "brokoli_zones"
	db.Exec("DROP TABLE IF EXISTS " + table)
	if _, err := db.Exec("CREATE TABLE " + table + " (a DateTime('UTC'), b DateTime64(3, 'America/New_York')) ENGINE = Memory"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS " + table) })
	const clock = "2024-07-01 12:00:00"
	if _, err := bulkWriteRowsContext(context.Background(), appendBatchesToClickHouse, uri, SQLGenConfig{Table: table, Mode: ModeAppend, Dialect: "clickhouse"},
		&common.DataSet{Columns: []string{"a", "b"}, Rows: []common.DataRow{{"a": clock, "b": clock}}}); err != nil {
		t.Fatal(err)
	}
	var a, b int64
	if err := db.QueryRow("SELECT toUnixTimestamp(a), toUnixTimestamp(b) FROM "+table).Scan(&a, &b); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2024, 7, 1, 12, 0, 0, 0, time.UTC).Unix(); a != want || b != want+4*3600 {
		t.Errorf("stored %d and %d, want %d and %d", a, b, want, want+4*3600)
	}
}
