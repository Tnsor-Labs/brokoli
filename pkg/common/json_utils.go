package common

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"
)

type DataRow map[string]any

type DataSet struct {
	Columns []string
	Rows    []DataRow
}

// KeyOrder records, for every object key in a JSON document, the position
// of its first appearance. Record keys keep their relative order even
// when nested objects' keys are interleaved with them, which is all a
// column order needs. A document that does not parse yields what was read
// before the error.
func KeyOrder(raw []byte) map[string]int {
	order := map[string]int{}
	merge := func(key string) {
		if _, seen := order[key]; !seen {
			order[key] = len(order)
		}
	}
	KeyOrderInto(raw, merge)
	return order
}

// KeyOrderInto calls add with each object key in first-appearance order;
// MergeKeyOrder uses it to extend an order across several documents, such
// as the pages of a paginated response.
func KeyOrderInto(raw []byte, add func(key string)) {
	type frame struct{ object, expectKey bool }
	var stack []frame
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				stack = append(stack, frame{object: true, expectKey: true})
				continue
			case '[':
				stack = append(stack, frame{})
				continue
			default: // '}' or ']': the container is a completed value
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
		case string:
			if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].expectKey {
				add(v)
				stack[n-1].expectKey = false
				continue
			}
		}
		// A value just completed; inside an object, a key comes next.
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].expectKey = true
		}
	}
}

// MergeKeyOrder extends order with the keys of another document, keeping
// every key's earliest position.
func MergeKeyOrder(order map[string]int, raw []byte) {
	KeyOrderInto(raw, func(key string) {
		if _, seen := order[key]; !seen {
			order[key] = len(order)
		}
	})
}

// DecodeJSONValue decodes one JSON document into Go values, keeping
// integers exact. json.Unmarshal into any makes every number a
// float64, which changes any integer above 2^53 (an id, a cursor) and
// gives a row a float for what the document wrote as an integer. Here an
// integer that fits becomes an int64, or a uint64 when only that holds it;
// any other number becomes a float64, as before. Like json.Unmarshal, it
// refuses anything after the value.
func DecodeJSONValue(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("invalid JSON: unexpected content after the top-level value")
	}
	return NormalizeJSONNumbers(v), nil
}

// Settings reads a JSON object that somebody wrote, such as the config of a step.
// Its numbers are float64s, as json.Unmarshal makes them, but for a whole number
// from 2^53 on that only an int64 or a uint64 holds exactly: an id in a filter
// has to stay that id.
type Settings map[string]any

func (s *Settings) UnmarshalJSON(data []byte) error {
	if !HasLongNumber(data) {
		return json.Unmarshal(data, (*map[string]any)(s))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode((*map[string]any)(s)); err != nil {
		return err
	}
	for k, v := range *s {
		v, err := settingsNumbers(v)
		if err != nil {
			return err
		}
		(*s)[k] = v
	}
	return nil
}

// HasLongNumber reports whether data has sixteen digits in a row, as every whole
// number from 2^53 on has when it is written out.
func HasLongNumber(data []byte) bool {
	digits := 0
	for _, c := range data {
		if c < '0' || c > '9' {
			digits = 0
		} else if digits++; digits == 16 {
			return true
		}
	}
	return false
}

func settingsNumbers(v any) (any, error) {
	var err error
	switch v := v.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return nil, fmt.Errorf("number %s is out of range", v)
		}
		if math.Abs(f) < 1<<53 {
			return f, nil
		}
		return NormalizeJSONNumbers(v), nil
	case map[string]any:
		for k, inner := range v {
			if v[k], err = settingsNumbers(inner); err != nil {
				return nil, err
			}
		}
	case []any:
		for i, inner := range v {
			if v[i], err = settingsNumbers(inner); err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}

// NormalizeJSONNumbers replaces json.Number values with int64, uint64 for a
// whole number that only fits there (a BIGINT UNSIGNED of MySQL), or float64,
// recursing into the maps and slices a JSON or array column decodes into so a
// nested number is not left as a json.Number for a type switch to miss.
func NormalizeJSONNumbers(v any) any {
	switch val := v.(type) {
	case json.Number:
		// Int64 first: an integer that fits stays exact, which is the whole
		// point. Only a value that is not an integer, or does not fit, is
		// allowed to become a float.
		if i, err := val.Int64(); err == nil {
			return i
		}
		if u, err := strconv.ParseUint(val.String(), 10, 64); err == nil {
			return u
		}
		if f, err := val.Float64(); err == nil {
			return f
		}
		// Neither: keep the text rather than invent a number.
		return val.String()
	case map[string]any:
		for k, inner := range val {
			val[k] = NormalizeJSONNumbers(inner)
		}
		return val
	case []any:
		for i, inner := range val {
			val[i] = NormalizeJSONNumbers(inner)
		}
		return val
	default:
		return v
	}
}

func ParseJSONData(jsonBytes []byte) ([]map[string]any, error) {
	root, err := DecodeJSONValue(jsonBytes)
	if err != nil {
		return nil, fmt.Errorf("no data found in JSON content")
	}

	// Try 1: array of objects — most common: [{...}, {...}]
	if arr, ok := root.([]any); ok && len(arr) > 0 {
		if data, ok := objectsOnly(arr); ok {
			return data, nil
		}
	}

	// Try 2: single object — {...}. A null document has always come back
	// as one empty row; that is kept as it was.
	switch obj := root.(type) {
	case map[string]any:
		return []map[string]any{obj}, nil
	case nil:
		return []map[string]any{nil}, nil
	}

	// Try 3: mixed array — [dict, [array], value, ...]
	// Handles APIs like World Bank: [metadata_dict, [data_dict, data_dict, ...]]
	if mixedArray, ok := root.([]any); ok && len(mixedArray) > 0 {
		var result []map[string]any
		for _, item := range mixedArray {
			switch v := item.(type) {
			case map[string]any:
				result = append(result, v)
			case []any:
				for _, sub := range v {
					if m, ok := sub.(map[string]any); ok {
						result = append(result, m)
					}
				}
			}
		}
		if len(result) > 0 {
			return result, nil
		}
	}

	return nil, fmt.Errorf("no data found in JSON content")
}

// objectsOnly returns arr as rows when every element is an object (or
// null, which json.Unmarshal into []map[string]any made a nil map).
func objectsOnly(arr []any) ([]map[string]any, bool) {
	data := make([]map[string]any, len(arr))
	for i, item := range arr {
		switch m := item.(type) {
		case map[string]any:
			data[i] = m
		case nil:
		default:
			return nil, false
		}
	}
	return data, true
}

// ExtractPath navigates a dot-separated path (e.g. "data.items" or
// "meta.next_cursor") through nested maps in a decoded JSON value and
// returns the value found there. An empty path returns root unchanged.
// Used by source_api's `records`/`value_path` config and by pagination
// strategies that read a cursor/next-link/end-flag out of the response body.
func ExtractPath(root any, path string) (any, bool) {
	if path == "" {
		return root, true
	}
	current := root
	for key := range strings.SplitSeq(path, ".") {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := m[key]
		if !ok {
			return nil, false
		}
		current = v
	}
	return current, true
}

// ExtractRecordsAtPath unmarshals jsonBytes and extracts the array of record
// objects found at the given dot-path (e.g. "results" or "data.items"),
// converting each element to a map[string]any. This is the explicit
// counterpart to ParseJSONData's auto-detection, used when a source_api
// node's `records` config names exactly where the record array lives in an
// envelope-shaped response (e.g. {"results": [...], "endOfRecords": true}) —
// a shape ParseJSONData's auto-detection mishandles by wrapping the whole
// envelope as a single row.
func ExtractRecordsAtPath(jsonBytes []byte, path string) ([]map[string]any, error) {
	root, err := DecodeJSONValue(jsonBytes)
	if err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	value, ok := ExtractPath(root, path)
	if !ok {
		return nil, fmt.Errorf("records path %q not found in response", path)
	}
	arr, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("records path %q did not resolve to an array (got %T)", path, value)
	}
	records := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("records path %q contains a non-object element (got %T)", path, item)
		}
		records = append(records, m)
	}
	return records, nil
}

// ConvertToDataSetOrdered builds a dataset whose columns follow order
// (from KeyOrder): each key's first appearance in the document, which
// decoding into Go maps loses. Keys the order does not know, and all of them
// without an order, come after, alphabetically. Either way the columns
// are the same on every run: they used to come from ranging over a map,
// so a JSON source feeding a CSV sink wrote its columns in a different
// order from one run to the next.
func ConvertToDataSetOrdered(data []map[string]any, order map[string]int) *DataSet {
	columnSet := make(map[string]bool)
	for _, obj := range data {
		for key := range obj {
			columnSet[key] = true
		}
	}

	columns := make([]string, 0, len(columnSet))
	for col := range columnSet {
		columns = append(columns, col)
	}
	sort.Slice(columns, func(i, j int) bool {
		oi, iKnown := order[columns[i]]
		oj, jKnown := order[columns[j]]
		switch {
		case iKnown && jKnown:
			return oi < oj
		case iKnown != jKnown:
			return iKnown
		}
		return columns[i] < columns[j]
	})

	rows := make([]DataRow, 0, len(data))
	for _, obj := range data {
		row := make(DataRow)
		// Keep native types — Python code nodes need dicts/lists as-is.
		// Stringification happens at the output boundary (CSV, SQL, JSON preview).
		maps.Copy(row, obj)
		rows = append(rows, row)
	}

	return &DataSet{
		Columns: columns,
		Rows:    rows,
	}
}
