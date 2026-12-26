package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// What the bulk writers share to hand a value over in the form that their
// driver writes right for the type of the column.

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

// timeLayouts are the spellings of a date, with or without a time, that mean
// the same to everyone.
var timeLayouts = []string{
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

// parseTimeText reads a date and time. One that does not name its zone is in
// loc.
func parseTimeText(s string, loc *time.Location) (time.Time, error) {
	for _, layout := range timeLayouts {
		if at, err := time.ParseInLocation(layout, s, loc); err == nil {
			return at, nil
		}
	}
	return time.Time{}, fmt.Errorf("%s is not a date and time such as 2024-02-29 13:45:00", shortQuoted(s))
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

// columnText is a value as the text of a character column. Bytes that are not
// text are refused, since they would be stored as other characters.
func columnText(dialect string, v any) (string, error) {
	switch t := v.(type) {
	case common.Binary:
		return columnText(dialect, string(t))
	case string:
		if !utf8.ValidString(t) {
			return "", errors.New("the value has bytes that are not text; use a column of bytes")
		}
		return t, nil
	case bool:
		if t {
			return "1", nil
		}
		return "0", nil
	case float64:
		return string(appendFloatText(nil, t)), nil
	case time.Time:
		return getDialect(dialect).timeText(t), nil
	}
	return valueText(v), nil
}
