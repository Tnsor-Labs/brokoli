package engine

import (
	"fmt"
	"math/big"
	"net"
	"reflect"
	"regexp"
)

// clickhouseLostNumber matches a type that holds a wide integer where the
// driver (v2.48) loses it: it panics on one in a map, and returns null for a
// whole tuple with one.
var clickhouseLostNumber = regexp.MustCompile(`Map\((U?Int(128|256)|[^,]+, (Nullable\()?U?Int(128|256))|Tuple\(.*U?Int(128|256)`)

func checkClickHouseColumn(name, typ string) error {
	if clickhouseLostNumber.MatchString(typ) {
		return fmt.Errorf("column %q is a %s, and the ClickHouse driver cannot read a 128 or 256-bit integer inside a map or a tuple: select it with toString(%s)", name, typ, name)
	}
	return nil
}

// clickhouseValue is a value as rows hold it, where the driver has a type of
// its own. A 128 or 256-bit integer is an int64 when it fits and its digits
// when not, as an Oracle NUMBER is, and an address is its text. A list of
// UInt8 is one of numbers: Go has the same type for that and for bytes.
func clickhouseValue(v any) any {
	switch t := v.(type) {
	case big.Int:
		return decodeDecimalText(t.String())
	case *big.Int:
		if t == nil {
			return nil
		}
		return decodeDecimalText(t.String())
	case net.IP:
		return t.String()
	case uint8:
		return int64(t)
	}
	value := reflect.ValueOf(v)
	if !value.IsValid() || !holdsClickHouseValue(value.Type()) {
		return v
	}
	if value.Kind() == reflect.Map {
		out := make(map[string]any, value.Len())
		for entries := value.MapRange(); entries.Next(); {
			out[fmt.Sprint(entries.Key())] = clickhouseValue(entries.Value().Interface())
		}
		return out
	}
	out := make([]any, value.Len())
	for i := range out {
		out[i] = clickhouseValue(value.Index(i).Interface())
	}
	return out
}

// holdsClickHouseValue reports whether t is a list or a map of numbers that
// are not right as JSON: a UInt8 list would be base64, and a wide integer a
// number that loses digits when read back. Every other one stays as it is.
func holdsClickHouseValue(t reflect.Type) bool {
	if t.Kind() != reflect.Slice && t.Kind() != reflect.Map {
		return false
	}
	item := t.Elem()
	return item == reflect.TypeFor[uint8]() || item == reflect.TypeFor[*big.Int]() || holdsClickHouseValue(item)
}
