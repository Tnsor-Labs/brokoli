package common

import "testing"

func TestFloat64ReadsEveryNumber(t *testing.T) {
	for _, v := range []any{float64(7), float32(7), 7, int8(7), int16(7), int32(7), int64(7), uint(7), uint8(7), uint16(7), uint32(7), uint64(7)} {
		if f, ok := Float64(v); !ok || f != 7 {
			t.Errorf("%T is read as %v, %v", v, f, ok)
		}
	}
	for _, v := range []any{nil, "7", true, Binary("7"), []byte("7")} {
		if f, ok := Float64(v); ok {
			t.Errorf("%T is read as %v", v, f)
		}
	}
}
