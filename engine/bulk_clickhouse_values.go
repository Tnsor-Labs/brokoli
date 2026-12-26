package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// clickhouseColumn is what decides how a value is stored in a column: the
// name of its type without Nullable and LowCardinality, the arguments of the
// type, and the zone of a date and time that does not name one.
type clickhouseColumn struct {
	typ  string
	args []string
	// item converts for one of a list or a value of a map, and key for a key.
	item, key func(any) (any, error)
	zone      func() (*time.Location, error)
}

// clickhouseConverters returns, for each column, what makes a value fit for it.
//
// The driver converts by Go's rules, which cut what does not fit: 300 is 44 in
// a UInt8, and the text -7, once parsed, 249. It reads a date and time without
// a zone in the zone of the machine that Brokoli runs on, where the server
// takes the zone of the column. And it refuses text for a number, which is all
// that a CSV file has, and a number for a Decimal. So each value is handed over
// in the one form that the driver writes right, and one that the column cannot
// hold is refused by name. The server itself cuts a number that is too large;
// a write that stores another number than it got is not one to repeat.
//
// Text is not trimmed: the server refuses ' 42 ' for an Int64.
func clickhouseConverters(ctx context.Context, db *sql.DB, d dialect, table string, columns []string) ([]func(any) (any, error), error) {
	// #nosec G202 -- the only concatenated part is the table name, which
	// the caller validated with validateIdentifier before any query, and
	// which the dialect quotes here; no value reaches this string.
	rows, err := db.QueryContext(ctx, "SELECT * FROM "+d.quoteIdent(table)+" LIMIT 0")
	if err != nil {
		return nil, fmt.Errorf("read the columns of %s: %w", table, err)
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("read the columns of %s: %w", table, err)
	}
	declared := make(map[string]string, len(types))
	for _, t := range types {
		declared[t.Name()] = t.DatabaseTypeName()
	}
	serverZone := func() (*time.Location, error) {
		var name string
		if err := db.QueryRowContext(ctx, "SELECT timezone()").Scan(&name); err != nil {
			return nil, fmt.Errorf("read the server's time zone: %w", err)
		}
		return time.LoadLocation(name)
	}
	out := make([]func(any) (any, error), len(columns))
	for i, name := range columns {
		out[i] = newClickHouseColumn(declared[name], serverZone).converter()
	}
	return out, nil
}

func newClickHouseColumn(declared string, serverZone func() (*time.Location, error)) clickhouseColumn {
	for _, wrapper := range []string{"LowCardinality(", "Nullable("} {
		if inner, ok := strings.CutPrefix(declared, wrapper); ok {
			declared = strings.TrimSuffix(inner, ")")
		}
	}
	name, rest, _ := strings.Cut(declared, "(")
	c := clickhouseColumn{typ: name}
	switch rest := strings.TrimSuffix(rest, ")"); name {
	case "Array":
		c.item = newClickHouseColumn(rest, serverZone).converter()
		return c
	case "Map":
		key, value, _ := strings.Cut(rest, ", ")
		c.key = newClickHouseColumn(key, serverZone).converter()
		c.item = newClickHouseColumn(value, serverZone).converter()
		return c
	}
	if rest != "" {
		for _, a := range strings.Split(strings.TrimSuffix(rest, ")"), ",") {
			c.args = append(c.args, strings.TrimSpace(a))
		}
	}
	zone := serverZone
	if n := len(c.args); n > 0 && strings.HasPrefix(c.args[n-1], "'") {
		zone = func() (*time.Location, error) { return time.LoadLocation(strings.Trim(c.args[n-1], "'")) }
	}
	var loc *time.Location
	c.zone = func() (_ *time.Location, err error) { // asked for once, by the first text that needs it
		if loc == nil {
			loc, err = zone()
		}
		return loc, err
	}
	return c
}

// clickhouseIntBits is the size of an integer type, negative for a signed one.
var clickhouseIntBits = map[string]int{
	"UInt8": 8, "UInt16": 16, "UInt32": 32, "UInt64": 64, "UInt128": 128, "UInt256": 256,
	"Int8": -8, "Int16": -16, "Int32": -32, "Int64": -64, "Int128": -128, "Int256": -256,
}

func (c clickhouseColumn) converter() func(any) (any, error) {
	if c.item != nil {
		return c.nested
	}
	convert := func(v any) (any, error) { return v, nil }
	switch c.typ {
	case "Float32", "Float64":
		convert = c.float
	case "Bool":
		convert = clickhouseBool
	case "Decimal":
		convert = c.decimal()
	case "String", "FixedString":
		convert = clickhouseText
	case "Date", "Date32", "DateTime", "DateTime64":
		convert = c.time
	default:
		if bits, ok := clickhouseIntBits[c.typ]; ok {
			convert = c.whole(bits)
		}
	}
	return func(v any) (any, error) {
		switch t := v.(type) {
		case nil: // NULL, or the default of a column that has none
			return nil, nil
		case *time.Time:
			if t == nil {
				return nil, nil
			}
			v = *t
		case common.Binary: // a String holds any bytes
			v = string(t)
		case json.Number:
			v = plainNumber(t)
		}
		return convert(v)
	}
}

// nested converts for an Array or a Map column, value by value: the driver
// would write 300 as 44 there too. Text is JSON, as a file has it.
func (c clickhouseColumn) nested(v any) (any, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case common.Binary:
		return []byte(t), nil
	case string:
		var err error
		if v, err = common.DecodeJSONValue([]byte(t)); err != nil || v == nil {
			return nil, c.refuse(t, "it is not JSON")
		}
	}
	value := reflect.ValueOf(v)
	switch {
	case c.key == nil && (value.Kind() == reflect.Slice || value.Kind() == reflect.Array):
		out := make([]any, value.Len())
		for i := range out {
			var err error
			if out[i], err = c.item(value.Index(i).Interface()); err != nil {
				return nil, err
			}
		}
		return out, nil
	case c.key != nil && value.Kind() == reflect.Map:
		out := make(clickhouseMap, 0, value.Len())
		for entries := value.MapRange(); entries.Next(); {
			key, err := c.key(entries.Key().Interface())
			if err != nil {
				return nil, err
			}
			item, err := c.item(entries.Value().Interface())
			if err != nil {
				return nil, err
			}
			out.Put(key, item)
		}
		return &out, nil
	}
	return nil, c.refuse(v, "it is of another kind")
}

// clickhouseMap has the keys and values of a map. The driver takes a Go map
// only when its type is exactly the column's, which no map from JSON has.
type clickhouseMap [][2]any

var _ column.IterableOrderedMap = (*clickhouseMap)(nil)

func (m *clickhouseMap) Put(key, value any) { *m = append(*m, [2]any{key, value}) }

func (m *clickhouseMap) Iterator() column.MapIterator { return &clickhouseMapIterator{entries: *m} }

type clickhouseMapIterator struct {
	entries clickhouseMap
	next    int
}

func (i *clickhouseMapIterator) Next() bool { i.next++; return i.next <= len(i.entries) }
func (i *clickhouseMapIterator) Key() any   { return i.entries[i.next-1][0] }
func (i *clickhouseMapIterator) Value() any { return i.entries[i.next-1][1] }

// refuse says that a value cannot be converted for the column.
func (c clickhouseColumn) refuse(v any, why string) error {
	return fmt.Errorf("cannot convert %s for a %s column: %s", shortQuoted(fmt.Sprint(v)), c.typ, why)
}

// whole converts for an integer column of the given size.
func (c clickhouseColumn) whole(bits int) func(any) (any, error) {
	signed := bits < 0
	bits = max(bits, -bits)
	wide := func(v any) (any, error) {
		text, ok := decimalText(v)
		if !ok {
			return v, nil
		}
		if s, isText := v.(string); isText {
			text = s // not trimmed
		} else {
			text, _, _ = strings.Cut(text, ".") // a number loses its fraction, as in the server
		}
		n, ok := new(big.Int).SetString(text, 10)
		if !ok {
			return nil, c.refuse(v, "it is not a whole number")
		}
		// A signed type has one more number below zero than above.
		limit, size := n, bits
		if signed {
			size--
			if n.Sign() < 0 {
				limit = new(big.Int).Not(n)
			}
		}
		if limit.BitLen() > size || !signed && n.Sign() < 0 {
			return nil, c.refuse(v, "it is out of range")
		}
		switch {
		case bits > 64:
			return n, nil
		case signed:
			return n.Int64(), nil
		}
		return n.Uint64(), nil
	}
	if bits > 64 {
		return wide
	}
	hi := int64(math.MaxInt64)
	if bits < 64 {
		hi = int64(1)<<bits - 1
	}
	lo := int64(0)
	if signed {
		hi = int64(1)<<(bits-1) - 1
		lo = -hi - 1
	}
	return func(v any) (any, error) {
		if n, ok := v.(int64); ok && n >= lo && n <= hi { // nearly all values
			return v, nil // and not n, which would be a new copy
		}
		return wide(v)
	}
}

// float converts for a Float32 or a Float64 column.
func (c clickhouseColumn) float(v any) (any, error) {
	var f float64
	switch t := v.(type) {
	case float64:
		if c.typ == "Float64" {
			return v, nil
		}
		f = t
	case bool:
		if t {
			f = 1
		}
	case string, json.Number:
		var err error
		if f, err = strconv.ParseFloat(fmt.Sprint(t), 64); err != nil {
			return nil, c.refuse(v, "it is not a number")
		}
	default:
		return v, nil
	}
	if c.typ == "Float32" && math.Abs(f) > math.MaxFloat32 && !math.IsInf(f, 0) {
		return nil, c.refuse(v, "it is out of range")
	}
	return f, nil
}

func clickhouseBool(v any) (any, error) {
	switch t := v.(type) {
	case string:
		b, err := strconv.ParseBool(t)
		if err != nil {
			return nil, fmt.Errorf("cannot convert %s for a Bool column: it is not true or false", shortQuoted(t))
		}
		return b, nil
	case json.Number:
		f, err := t.Float64()
		return f != 0, err
	case float64:
		return t != 0, nil
	case int64:
		return t != 0, nil
	}
	return v, nil
}

// decimal converts for a Decimal(P, S) column. Digits past the scale are cut,
// as the server cuts them. Like the server, it takes more digits than P where
// the number under the column has room for them.
func (c clickhouseColumn) decimal() func(any) (any, error) {
	if len(c.args) != 2 {
		return func(v any) (any, error) { return v, nil }
	}
	precision, _ := strconv.Atoi(c.args[0])
	scale, _ := strconv.Atoi(c.args[1])
	digits := 76
	for _, room := range []int{38, 18, 9} { // in 128, 64 and 32 bits
		if precision <= room {
			digits = room
		}
	}
	return func(v any) (any, error) {
		text, ok := decimalText(v)
		if !ok {
			return v, nil
		}
		if s, isText := v.(string); isText {
			if text, ok = withoutExponent(s, scale); !ok {
				return nil, c.refuse(v, "it is not a number")
			}
		}
		whole, fraction, _ := strings.Cut(strings.TrimLeft(text, "+-"), ".")
		if !allDigits(whole) || !allDigits(fraction) || whole+fraction == "" {
			return nil, c.refuse(v, "it is not a number")
		}
		if len(strings.TrimLeft(whole, "0")) > digits-scale {
			return nil, c.refuse(v, "it is out of range")
		}
		return text, nil
	}
}

// withoutExponent writes a number such as 1.5e3 in plain digits, down to the
// given number of them after the point. ok is false for one that is not a
// number, or that no Decimal has room for.
func withoutExponent(s string, scale int) (text string, ok bool) {
	if !strings.ContainsAny(s, "eE") {
		return s, true
	}
	f, err := strconv.ParseFloat(s, 64)
	switch size := math.Abs(f); {
	case err != nil, size > 1e77, math.IsNaN(f):
		return "", false
	case size < 1e-77:
		return "0", true
	}
	exact, ok := new(big.Rat).SetString(s)
	if !ok {
		return "", false
	}
	return exact.FloatString(scale), true
}

func clickhouseText(v any) (any, error) {
	switch t := v.(type) {
	case string:
		return v, nil
	case float64:
		return string(appendFloatText(nil, t)), nil
	case time.Time:
		return getDialect("clickhouse").timeText(t), nil
	}
	return valueText(v), nil
}

// clickhouseTimeRange is what each type of date and time can hold. The driver
// refuses only some of what is outside.
var clickhouseTimeRange = map[string][2]time.Time{
	"Date":       {time.Unix(0, 0), time.Date(2149, 6, 6, 23, 59, 59, 999999999, time.UTC)},
	"Date32":     {time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2299, 12, 31, 23, 59, 59, 999999999, time.UTC)},
	"DateTime":   {time.Unix(0, 0), time.Unix(math.MaxUint32, 999999999)},
	"DateTime64": {time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2299, 12, 31, 23, 59, 59, 999999999, time.UTC)},
}

// time converts for a date, or a date and time. An instant has the date that
// it has in UTC, as from every other writer. Text that names no zone is in the
// zone of the column. A whole number is left as the driver reads it: seconds
// since 1970 for a DateTime, and milliseconds for a DateTime64.
func (c clickhouseColumn) time(v any) (any, error) {
	isDate := strings.HasPrefix(c.typ, "Date") && !strings.HasPrefix(c.typ, "DateTime")
	at, out := time.Time{}, v
	switch t := v.(type) {
	case time.Time:
		at, out = t.UTC(), t.UTC()
	case string:
		loc := time.UTC
		if !isDate {
			var err error
			if loc, err = c.zone(); err != nil {
				return nil, err
			}
		}
		var err error
		if at, err = parseTimeText(t, loc); err != nil {
			return nil, c.refuse(v, "it is not a date and time such as 2024-02-29 13:45:00")
		}
		out = at
	case int64:
		if c.typ == "DateTime" {
			at = time.Unix(t, 0)
		} else {
			at = time.UnixMilli(t)
		}
	default:
		return v, nil
	}
	limits := clickhouseTimeRange[c.typ]
	if len(c.args) > 0 && c.args[0] == "9" { // nanoseconds since 1970 in 64 bits
		limits = [2]time.Time{time.Unix(0, math.MinInt64), time.Unix(0, math.MaxInt64)}
	}
	if at.Before(limits[0]) || at.After(limits[1]) {
		return nil, c.refuse(v, fmt.Sprintf("it is not between %s and %s", limits[0].UTC().Format(time.DateOnly), limits[1].UTC().Format(time.DateOnly)))
	}
	return out, nil
}
