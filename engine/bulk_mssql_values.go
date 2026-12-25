package engine

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// sqlServerColumn is a destination column as the server declares it: its own
// name, and what decides how a value is stored in it.
type sqlServerColumn struct {
	name, typ        string
	precision, scale int
	codePage         int // of a char, varchar or text column
	dbCodePage       int // of the database
}

// sqlServerDestinationColumns returns the destination table's own column for
// each of the given ones, in their order.
//
// go-mssqldb matches bulk-copy columns to the table byte for byte. SQL
// Server resolves a column name under the database's collation, which is
// case-insensitive by default, so the statement path wrote a dataset
// column "ID" into a table column "id", and the bulk path refused it
// ("column ID does not exist in destination table"). Asking the server
// with name = @p2 applies exactly the collation the statement path got:
// a case-insensitive database matches regardless of case, a case-sensitive
// one does not. A column the server does not find keeps its given name, so
// the driver's own error names it.
func sqlServerDestinationColumns(ctx context.Context, tx *sql.Tx, table string, columns []string) ([]sqlServerColumn, error) {
	out := make([]sqlServerColumn, len(columns))
	for i, column := range columns {
		var c sqlServerColumn
		err := tx.QueryRowContext(ctx,
			"SELECT c.name, t.name, c.precision, c.scale, "+
				"COALESCE(CAST(COLLATIONPROPERTY(c.collation_name, 'CodePage') AS INT), 0), "+
				"COALESCE(CAST(COLLATIONPROPERTY(CAST(DATABASEPROPERTYEX(DB_NAME(), 'Collation') AS NVARCHAR(128)), 'CodePage') AS INT), 0) "+
				"FROM sys.columns c JOIN sys.types t ON t.user_type_id = c.system_type_id "+
				"WHERE c.object_id = OBJECT_ID(@p1) AND c.name = @p2",
			table, column).Scan(&c.name, &c.typ, &c.precision, &c.scale, &c.codePage, &c.dbCodePage)
		switch {
		case err == sql.ErrNoRows:
			c = sqlServerColumn{name: column}
		case err != nil:
			return nil, fmt.Errorf("look up column %q of %s: %w", column, table, err)
		}
		out[i] = c
	}
	return out, nil
}

// converter returns what makes a value fit for the column, as the server
// makes the literal of a statement fit.
//
// The driver converts the values of a bulk copy itself, and what it does not
// expect it stores wrong or refuses. It takes a whole number for a decimal as
// already scaled, so 7 was 0.07 in a DECIMAL(10,2). It cuts the bytes of a
// whole number that is too large, so 300 was 44 in a TINYINT. It writes the
// UTF-8 bytes of a text whatever the column's encoding. And it refuses text
// for a number, which is all that a CSV file has. So each value is handed over
// in the one form that the driver writes right for the column's type, and one
// that the column cannot hold is refused by name. The differential test against
// a live server holds this to what the server does with a statement.
//
// A value of a kind that no rule is for is left to the driver, which refuses
// it.
func (c sqlServerColumn) converter() func(any) (any, error) {
	var convert func(any) (any, error)
	switch c.typ {
	case "tinyint":
		convert = c.whole(0, math.MaxUint8)
	case "smallint":
		convert = c.whole(math.MinInt16, math.MaxInt16)
	case "int":
		convert = c.whole(math.MinInt32, math.MaxInt32)
	case "bigint":
		convert = c.whole(math.MinInt64, math.MaxInt64)
	case "bit":
		convert = sqlServerBit
	case "real", "float":
		convert = c.float
	case "decimal", "numeric", "money", "smallmoney":
		convert = c.decimal
	case "char", "varchar", "text":
		convert = c.codePageText()
	case "nchar", "nvarchar", "ntext", "xml":
		convert = func(v any) (any, error) { return sqlServerText(v) }
	case "date", "datetime", "datetime2", "smalldatetime", "time":
		convert = c.clock
	case "datetimeoffset":
		convert = sqlServerInstant
	case "uniqueidentifier":
		convert = sqlServerUUID
	default:
		convert = func(v any) (any, error) { return v, nil }
	}
	binaryColumn := isBinaryType(c.typ)
	return func(v any) (any, error) {
		switch t := v.(type) {
		case nil:
			return nil, nil
		case *time.Time:
			if t == nil {
				return nil, nil
			}
			v = *t
		case common.Binary:
			if binaryColumn {
				return []byte(t), nil
			}
			v = string(t)
		case json.Number:
			v = plainNumber(t)
		}
		return convert(v)
	}
}

// plainNumber is a JSON number as an int64 where it is one, as a float where
// it is written with an exponent, and otherwise as it is.
func plainNumber(n json.Number) any {
	if i, err := n.Int64(); err == nil {
		return i
	}
	if strings.ContainsAny(string(n), "eE") {
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	return n
}

// whole converts for an integer column of the given range.
func (c sqlServerColumn) whole(lo, hi int64) func(any) (any, error) {
	return func(v any) (any, error) {
		n, isNum, err := sqlServerWholeNumber(v)
		if err != nil || !isNum {
			return v, err
		}
		if n < lo || n > hi {
			return nil, fmt.Errorf("%v overflows a %s column", v, c.typ)
		}
		return n, nil
	}
}

// float converts for a real or a float column. Spaces around a text are
// ignored and an empty one is 0, as they are for the server.
func (c sqlServerColumn) float(v any) (any, error) {
	var text string
	switch t := v.(type) {
	case bool:
		if t {
			return 1.0, nil
		}
		return 0.0, nil
	case string:
		if text = strings.TrimSpace(t); text == "" {
			return 0.0, nil
		}
	case json.Number:
		text = string(t)
	case float32, float64:
		return v, nil
	default:
		n, isNum, err := sqlServerWholeNumber(v)
		if err != nil || !isNum {
			return v, err
		}
		return float64(n), nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("%q is not a number for a %s column", text, c.typ)
	}
	return f, nil
}

// decimal converts for a decimal or a money column: to text with no more
// digits after the point than the column has, rounded as the server rounds.
// A comma is refused. In money the server drops it, so 1,50 would be 150.
func (c sqlServerColumn) decimal(v any) (any, error) {
	money := c.typ == "money" || c.typ == "smallmoney"
	text, ok := decimalText(v)
	if !ok {
		return v, nil
	}
	if text == "" && money {
		text = "0"
	}
	whole, fraction, _ := strings.Cut(strings.TrimLeft(text, "+-"), ".")
	if !allDigits(whole) || !allDigits(fraction) || whole+fraction == "" {
		return nil, fmt.Errorf("%q is not a number for a %s column", fmt.Sprint(v), c.typ)
	}
	if len(fraction) > c.scale {
		r, ok := new(big.Rat).SetString(text)
		if !ok {
			return nil, fmt.Errorf("%q is not a number for a %s column", fmt.Sprint(v), c.typ)
		}
		text = r.FloatString(c.scale)
		whole, fraction, _ = strings.Cut(strings.TrimLeft(text, "+-"), ".")
	}
	if len(strings.TrimLeft(whole, "0")) > c.precision-c.scale || money && !fitsMoney(text, fraction, c.typ) {
		return nil, fmt.Errorf("%v overflows a %s column of %d digits, %d of them after the point", v, c.typ, c.precision, c.scale)
	}
	return text, nil
}

// decimalText is a number as plain digits, without an exponent. ok is false
// for a value that is neither a number nor text.
func decimalText(v any) (text string, ok bool) {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t), true
	case json.Number:
		return string(t), true
	case bool:
		if t {
			return "1", true
		}
		return "0", true
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(t), 'f', -1, 32), true
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(t), true
	}
	return "", false
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// fitsMoney tells whether an amount is in the range of a money type, which is
// a whole number of ten-thousandths in 8 or 4 bytes and so ends inside the
// range of its digits. The driver does not look.
func fitsMoney(text, fraction, typ string) bool {
	bits := 64
	if typ == "smallmoney" {
		bits = 32
	}
	unscaled := strings.Replace(text, ".", "", 1) + strings.Repeat("0", 4-len(fraction))
	_, err := strconv.ParseInt(unscaled, 10, bits)
	return err == nil
}

// codePageText converts for a column whose text is in the encoding of its
// collation. A character that the encoding does not have is refused: the
// server itself would store a question mark, or a letter that looks like it.
//
// The driver declares the columns of a bulk copy without their collation, so
// the server reads the bytes in the encoding of the database, and then stores
// them in that of the column. Only a UTF-8 column is read as what it is. So a
// column of another encoding than its database takes nothing but ASCII.
func (c sqlServerColumn) codePageText() func(any) (any, error) {
	const utf8Page = 65001
	var enc encoding.Encoding
	if c.codePage == c.dbCodePage {
		enc = codePageEncoding(c.codePage)
	}
	return func(v any) (any, error) {
		text, err := sqlServerText(v)
		if err != nil || c.codePage == utf8Page || isASCII(text) {
			return text, err
		}
		if enc == nil {
			return nil, fmt.Errorf("%s cannot be written into a %s column with a collation of code page %d; use an nvarchar column", shortQuoted(text), c.typ, c.codePage)
		}
		encoded, err := enc.NewEncoder().String(text)
		if err != nil {
			return nil, fmt.Errorf("%s has a character that a %s column with a collation of code page %d does not have; use an nvarchar column", shortQuoted(text), c.typ, c.codePage)
		}
		return encoded, nil
	}
}

// codePageEncoding is the encoding of a code page that a SQL Server collation
// can have, nil for one that is not known.
func codePageEncoding(page int) encoding.Encoding {
	switch page {
	case 437:
		return charmap.CodePage437
	case 850:
		return charmap.CodePage850
	case 874:
		return charmap.Windows874
	case 932:
		return japanese.ShiftJIS
	case 936:
		return simplifiedchinese.GBK
	case 949:
		return korean.EUCKR
	case 950:
		return traditionalchinese.Big5
	case 1250:
		return charmap.Windows1250
	case 1251:
		return charmap.Windows1251
	case 1252:
		return charmap.Windows1252
	case 1253:
		return charmap.Windows1253
	case 1254:
		return charmap.Windows1254
	case 1255:
		return charmap.Windows1255
	case 1256:
		return charmap.Windows1256
	case 1257:
		return charmap.Windows1257
	case 1258:
		return charmap.Windows1258
	}
	return nil
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// shortQuoted quotes a text for an error, cut where it is long.
func shortQuoted(s string) string {
	const limit = 60
	r := []rune(s)
	if len(r) > limit {
		return strconv.Quote(string(r[:limit])) + "..."
	}
	return strconv.Quote(s)
}

// sqlServerText is a value as the text of a character column. Bytes that are
// not text are refused, since they would be stored as other characters.
func sqlServerText(v any) (string, error) {
	switch t := v.(type) {
	case string:
		if !utf8.ValidString(t) {
			return "", fmt.Errorf("the value has bytes that are not text; use a varbinary column")
		}
		return t, nil
	case bool:
		if t {
			return "1", nil
		}
		return "0", nil
	case int64:
		return strconv.FormatInt(t, 10), nil
	case float64:
		return string(appendFloatText(nil, t)), nil
	case time.Time:
		return getDialect("sqlserver").timeText(t), nil
	}
	return valueText(v), nil
}

// sqlServerTimeLayouts are the spellings of a date, with or without a time,
// that the server reads the same way in every language setting.
var sqlServerTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05 Z07:00",
	time.DateTime,
	"2006-01-02T15:04",
	"2006-01-02 15:04",
	time.DateOnly,
	"20060102",
}

// sqlServerInstant converts for a datetimeoffset column.
func sqlServerInstant(v any) (any, error) {
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	text := strings.TrimSpace(s)
	for _, layout := range sqlServerTimeLayouts {
		if at, err := time.Parse(layout, text); err == nil {
			return at, nil
		}
	}
	return nil, fmt.Errorf("%s is not a date and time such as 2024-02-29 13:45:00", shortQuoted(s))
}

// clock converts for a date or a time column, which has no zone. An instant
// becomes the clock of UTC, as from every other writer. Text keeps the clock
// that it shows, as the server reads it.
func (c sqlServerColumn) clock(v any) (any, error) {
	var at time.Time
	switch t := v.(type) {
	case time.Time:
		at = t.UTC()
	case string:
		var err error
		if at, err = c.parseClock(t); err != nil {
			return nil, err
		}
		at = time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), at.Nanosecond(), time.UTC)
	default:
		return v, nil
	}
	first, last := "0001-01-01", "9999-12-31"
	switch c.typ {
	case "time":
		return at, nil
	case "datetime":
		first = "1753-01-01"
	case "smalldatetime":
		at = at.Round(time.Minute) // the driver cuts the seconds, the server rounds them
		first, last = "1900-01-01", "2079-06-06"
	}
	// The driver would store the first or the last one that there is.
	if day := at.Format(time.DateOnly); at.Year() < 1 || at.Year() > 9999 || day < first || day > last {
		return nil, fmt.Errorf("%s is not between %s and %s, as a %s column needs", day, first, last, c.typ)
	}
	return at, nil
}

func (c sqlServerColumn) parseClock(s string) (time.Time, error) {
	if c.typ == "time" {
		text := strings.TrimSpace(s)
		for _, layout := range []string{time.TimeOnly, "15:04"} {
			if at, err := time.Parse(layout, text); err == nil {
				return at, nil
			}
		}
	}
	at, err := sqlServerInstant(s)
	if err != nil {
		return time.Time{}, err
	}
	return at.(time.Time), nil
}

// sqlServerUUID converts a text for a uniqueidentifier column, which has the
// first three groups of the UUID in the order of a little-endian machine.
func sqlServerUUID(v any) (any, error) {
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	u, err := uuid.Parse(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("%s is not a UUID", shortQuoted(s))
	}
	out := u // the last two groups stay
	binary.LittleEndian.PutUint32(out[0:], binary.BigEndian.Uint32(u[0:]))
	binary.LittleEndian.PutUint16(out[4:], binary.BigEndian.Uint16(u[4:]))
	binary.LittleEndian.PutUint16(out[6:], binary.BigEndian.Uint16(u[6:]))
	return out[:], nil
}

// sqlServerBit reads v as a bit: true or false as text in any case, or
// any number, non-zero meaning 1. The driver takes only a bool.
func sqlServerBit(v any) (any, error) {
	switch t := v.(type) {
	case bool:
		return t, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
	case json.Number:
		f, err := t.Float64()
		return f != 0, err
	case float64:
		if math.IsNaN(t) {
			return nil, fmt.Errorf("NaN is not a value for a bit column")
		}
		return t != 0, nil
	case float32:
		return sqlServerBit(float64(t))
	}
	n, isNum, err := sqlServerWholeNumber(v)
	if err != nil {
		return nil, fmt.Errorf("%v is not a whole number, true or false for a bit column", v)
	}
	if !isNum {
		return v, nil
	}
	return n != 0, nil
}

// sqlServerWholeNumber reads v as the whole number an integer column would
// store. isNum is false for a value that is not a number or numeric text,
// which the driver then accepts or refuses on its own. A number with a
// fraction is truncated toward zero, as the server converts one.
func sqlServerWholeNumber(v any) (n int64, isNum bool, err error) {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, true, nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
				return 0, false, fmt.Errorf("%q overflows a 64-bit integer", t)
			}
			return 0, false, fmt.Errorf("%q is not a whole number for an integer column", t)
		}
		return n, true, nil
	case json.Number:
		whole, _, _ := strings.Cut(string(t), ".")
		return sqlServerWholeNumber(whole)
	case bool:
		if t {
			return 1, true, nil
		}
		return 0, true, nil
	case int:
		return int64(t), true, nil
	case int8:
		return int64(t), true, nil
	case int16:
		return int64(t), true, nil
	case int32:
		return int64(t), true, nil
	case int64:
		return t, true, nil
	case uint8:
		return int64(t), true, nil
	case uint16:
		return int64(t), true, nil
	case uint32:
		return int64(t), true, nil
	case uint:
		return sqlServerWholeNumber(uint64(t))
	case uint64:
		if t > math.MaxInt64 {
			return 0, false, fmt.Errorf("%d overflows a 64-bit integer", t)
		}
		return int64(t), true, nil
	case float32:
		return sqlServerWholeNumber(float64(t))
	case float64:
		if math.IsNaN(t) || t >= 0x1p63 || t < -0x1p63 {
			return 0, false, fmt.Errorf("%v overflows a 64-bit integer", t)
		}
		return int64(t), true, nil
	}
	return 0, false, nil
}
