package engine

import (
	"errors"
	"strconv"
	"strings"
)

// positiveWholeNumber reads a setting that may be a number, of JSON or YAML,
// or text.
func positiveWholeNumber(value any) (int64, error) {
	var n int64
	switch v := value.(type) {
	case int:
		n = int64(v)
	case float64:
		if v == float64(int64(v)) {
			n = int64(v)
		}
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			n = parsed
		}
	}
	if n < 1 {
		return 0, errors.New("not a positive whole number")
	}
	return n, nil
}
