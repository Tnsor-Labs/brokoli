package common

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
)

// WriteJSON hands v to write, such as the Encode of an encoder. JSON has no
// number for a NaN or an infinity, and Go refuses to write one. When v holds
// one, write gets a copy with its text in place: "NaN", "+Inf" or "-Inf", as
// in a CSV file. Only such a v is looked at, so all others cost nothing.
func WriteJSON(v any, write func(any) error) error {
	err := write(v)
	var refused *json.UnsupportedValueError
	if !errors.As(err, &refused) {
		return err
	}
	switch refused.Str {
	case "NaN", "+Inf", "-Inf":
		return write(FloatsAsText(v))
	}
	return err // a value that contains itself
}

// MarshalJSON is json.Marshal by way of WriteJSON.
func MarshalJSON(v any) (out []byte, err error) {
	err = WriteJSON(v, func(v any) error {
		out, err = json.Marshal(v)
		return err
	})
	return out, err
}

// FloatsAsText is v with the text of each NaN and infinity in its place. A row
// or a list that holds one is copied, and v itself stays as it is.
func FloatsAsText(v any) any {
	switch t := v.(type) {
	case nil, string, bool, int64: // most cells
		return v
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return fmt.Sprint(t)
		}
		return v
	case float32:
		if text, is := FloatsAsText(float64(t)).(string); is {
			return text
		}
		return v
	case DataRow:
		return DataRow(rowFloatsAsText(t))
	case map[string]any:
		return rowFloatsAsText(t)
	}
	return otherFloatsAsText(v)
}

func rowFloatsAsText(row map[string]any) map[string]any {
	copied := false
	for name, cell := range row {
		switch t := cell.(type) {
		case nil, string, bool, int64:
			continue
		case float64:
			if !math.IsNaN(t) && !math.IsInf(t, 0) {
				continue
			}
		}
		if !copied {
			row, copied = maps.Clone(row), true
		}
		row[name] = FloatsAsText(cell)
	}
	return row
}

// otherFloatsAsText is FloatsAsText for a list or a map of any type.
func otherFloatsAsText(v any) any {
	value := reflect.ValueOf(v)
	kind := value.Kind()
	if kind != reflect.Map && kind != reflect.Slice || value.IsNil() {
		return v
	}
	typ := value.Type()
	switch leafKind(typ) {
	case reflect.Interface: // has room for a text, so the copy is of the same type
	case reflect.Float64, reflect.Float32:
		if typ = reflect.TypeFor[[]any](); kind == reflect.Map {
			typ = reflect.MapOf(value.Type().Key(), reflect.TypeFor[any]())
		}
	default:
		return v
	}
	if kind == reflect.Slice {
		out := reflect.MakeSlice(typ, value.Len(), value.Len())
		for i := range value.Len() {
			if item := FloatsAsText(value.Index(i).Interface()); item != nil {
				out.Index(i).Set(reflect.ValueOf(item))
			}
		}
		return out.Interface()
	}
	out := reflect.MakeMapWithSize(typ, value.Len())
	for entries := value.MapRange(); entries.Next(); {
		item := reflect.Zero(typ.Elem())
		if v := FloatsAsText(entries.Value().Interface()); v != nil {
			item = reflect.ValueOf(v)
		}
		out.SetMapIndex(entries.Key(), item)
	}
	return out.Interface()
}

// leafKind is what lists and maps of t hold in the end.
func leafKind(t reflect.Type) reflect.Kind {
	for t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	return t.Kind()
}
