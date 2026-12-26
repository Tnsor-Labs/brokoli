package common

// Float64 is the number that v holds, for each type that a database driver
// has a number in, and ok is false for anything else. It does not read text.
// Which type it is depends on the driver: MySQL's gives every BIGINT UNSIGNED
// as a uint64, and ClickHouse's has one for each size.
func Float64(v any) (f float64, ok bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case int32:
		return float64(n), true
	case int16:
		return float64(n), true
	case int8:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint8:
		return float64(n), true
	}
	return 0, false
}
