//go:build !no_drivers && (!no_azblob || !no_gcs)

package engine

import (
	"errors"
	"strconv"
	"strings"
)

// positiveWholeNumber reads a setting that JSON may carry as a number or as
// text.
func positiveWholeNumber(value interface{}) (int64, error) {
	switch v := value.(type) {
	case float64:
		if v < 1 || v != float64(int64(v)) {
			return 0, errors.New("not a positive whole number")
		}
		return int64(v), nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || n < 1 {
			return 0, errors.New("not a positive whole number")
		}
		return n, nil
	}
	return 0, errors.New("not a positive whole number")
}
