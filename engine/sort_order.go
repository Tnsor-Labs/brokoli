package engine

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"iter"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// sortKeysOf appends the keys of a row's columns to keys.
func sortKeysOf(row common.DataRow, columns []string, keys []sortKey) []sortKey {
	for _, column := range columns {
		keys = append(keys, sortKeyOf(row[column]))
	}
	return keys
}

// sortPlace is where a row was before the sort.
type sortPlace struct {
	prefix     uint64 // see prefixOf
	batch, row int32
}

// placeSorter puts places in the order of a rule. key returns the key that a
// row has in a column of the rule.
//
// It sorts by one column after the other, each only within the rows that are
// equal in those before it. The keys are far apart in memory, so it looks at
// each once, and compares the prefixes in the places.
type placeSorter struct {
	rule TransformRule
	key  func(p sortPlace, column int) sortKey
}

// sort sorts places, which are in the order of the input and are equal in the
// columns before this one. In this one they have text with the same first bytes
// if there are any to skip.
func (s placeSorter) sort(places []sortPlace, column, skip int) {
	if len(places) < 2 || column == len(s.rule.Columns) {
		return
	}
	for i, p := range places {
		places[i].prefix = s.rule.prefixOf(s.key(p, column), skip)
	}
	slices.SortFunc(places, func(a, b sortPlace) int {
		if a.prefix != b.prefix {
			return cmp.Compare(a.prefix, b.prefix)
		}
		return a.compareInput(b)
	})
	for same := range equalRuns(places, func(a, b sortPlace) bool { return a.prefix == b.prefix }) {
		s.sortSame(same, column)
	}
}

// maxSortSkip is how far into texts that start the same the sort looks for a
// difference in steps. Beyond it whole texts are compared: a list in which each
// text is a little longer than the one before would need a step for each.
const maxSortSkip = 64

// sortSame sorts places whose prefix is the same.
func (s placeSorter) sortSame(places []sortPlace, column int) {
	if len(places) < 2 {
		return
	}
	first := s.key(places[0], column)
	same, common := true, len(first.text)
	for _, p := range places[1:] {
		key := s.key(p, column)
		same = same && compareSortKeys(first, key) == 0
		common = commonPrefix(first.text[:common], key.text)
	}
	switch {
	case same:
		s.sort(places, column+1, 0)
	case first.class == sortClassText && common <= maxSortSkip:
		s.sort(places, column, common)
	default:
		compare := func(a, b sortPlace) int {
			return s.rule.directed(compareSortKeys(s.key(a, column), s.key(b, column)))
		}
		slices.SortFunc(places, func(a, b sortPlace) int { return cmp.Or(compare(a, b), a.compareInput(b)) })
		for equal := range equalRuns(places, func(a, b sortPlace) bool { return compare(a, b) == 0 }) {
			s.sort(equal, column+1, 0)
		}
	}
}

func (p sortPlace) compareInput(other sortPlace) int {
	if p.batch != other.batch {
		return cmp.Compare(p.batch, other.batch)
	}
	return cmp.Compare(p.row, other.row)
}

// equalRuns gives the parts of a sorted list whose elements are equal.
func equalRuns[E any](list []E, equal func(a, b E) bool) iter.Seq[[]E] {
	return func(yield func([]E) bool) {
		for start := 0; start < len(list); {
			end := start + 1
			for end < len(list) && equal(list[start], list[end]) {
				end++
			}
			if !yield(list[start:end]) {
				return
			}
			start = end
		}
	}
}

// commonPrefix is how many bytes at the start of both are the same.
func commonPrefix(a, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// prefixOf is a number that orders rows by a key, except that it is also the
// same for some that differ. It leaves out the first bytes of a text.
func (r TransformRule) prefixOf(key sortKey, skip int) uint64 {
	if r.Ascending {
		return key.prefix(skip)
	}
	return ^key.prefix(skip)
}

// directed is an order as the rule wants it.
func (r TransformRule) directed(order int) int {
	if r.Ascending {
		return order
	}
	return -order
}

// compareKeys orders two rows by the keys that a sort rule gives them.
func (r TransformRule) compareKeys(a, b []sortKey) int {
	return r.compareRows(func(c int) (_, _ sortKey) { return a[c], b[c] })
}

// compareRows orders two rows. keys returns the keys they have in a column of
// the rule.
func (r TransformRule) compareRows(keys func(column int) (a, b sortKey)) int {
	for c := range r.Columns {
		if order := compareSortKeys(keys(c)); order != 0 {
			return r.directed(order)
		}
	}
	return 0
}

// The classes a sort key falls into, in ascending order.
const (
	sortClassNumber uint8 = iota
	sortClassText
	sortClassNull
)

// sortKey is one value, classified once so a comparison never parses.
//
// A number is held as a float64 when that orders it exactly as its
// decimal form does (see sortKeyOf), and as a big.Float otherwise.
type sortKey struct {
	class uint8
	f     float64
	num   *big.Float // nil while f stands for the number
	text  string
}

// sortKeyPrecision is enough bits for every int64 to be exact, so two
// integers too large for a float64 to tell apart still compare correctly.
const sortKeyPrecision = 200

// maxExactInt is the largest magnitude below which every integer is a
// float64.
const maxExactInt = 1 << 53

// sortKeyOf classifies v by its %v text, read as a decimal number when it
// is one. The float64 form is used only where it cannot change an order:
// a finite float64 (its %v is the shortest decimal that reads back as it,
// and that rounding preserves order), an integer within 2^53, text that is
// exactly one of those, and a short plain decimal (see shortDecimal). Anything
// else that reads as a number keeps the exact big.Float.
func sortKeyOf(v any) sortKey {
	switch n := v.(type) {
	case nil:
		return sortKey{class: sortClassNull}
	case string:
		return textSortKey(n)
	case float64:
		if !math.IsInf(n, 0) && !math.IsNaN(n) {
			return sortKey{class: sortClassNumber, f: n}
		}
	case int64:
		if n > -maxExactInt && n < maxExactInt {
			return sortKey{class: sortClassNumber, f: float64(n)}
		}
	case int:
		if n > -maxExactInt && n < maxExactInt {
			return sortKey{class: sortClassNumber, f: float64(n)}
		}
	}
	return textSortKey(fmt.Sprintf("%v", v))
}

func textSortKey(s string) sortKey {
	if !mayBeNumber(s) {
		return sortKey{class: sortClassText, text: s}
	}
	if shortDecimal(s) {
		if f, err := strconv.ParseFloat(s, 64); err == nil && (f == 0 || math.Abs(f) >= minNormal) {
			return sortKey{class: sortClassNumber, f: f}
		}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) &&
		strconv.FormatFloat(f, 'g', -1, 64) == s {
		return sortKey{class: sortClassNumber, f: f}
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil && i > -maxExactInt && i < maxExactInt {
		return sortKey{class: sortClassNumber, f: float64(i)}
	}
	if f, _, err := big.ParseFloat(s, 10, sortKeyPrecision, big.ToNearestEven); err == nil {
		return sortKey{class: sortClassNumber, num: f}
	}
	return sortKey{class: sortClassText, text: s}
}

// minNormal is the smallest normal float64. Below it precision thins out,
// and the argument in shortDecimal no longer holds.
const minNormal = 0x1p-1022

// shortDecimal reports whether s is a plain decimal (sign, digits, at most
// one point, no exponent) with at most 15 significant digits. Such a value
// orders exactly as its float64 does, against other such values and
// against any float64: two different 15-digit decimals never round to the
// same float64, and a float64's rounding interval is too narrow to hold
// two of them, so when one rounds to f it is the shortest decimal of f.
// This is what lets "12.50", which is not the shortest form, skip the
// big.Float.
func shortDecimal(s string) bool {
	if s != "" && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	digits, significant, point := 0, 0, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '.' && !point:
			point = true
		case c >= '0' && c <= '9':
			digits++
			if c != '0' || significant > 0 {
				significant++
			}
		default:
			return false
		}
	}
	return digits > 0 && significant <= 15
}

// mayBeNumber is false for most of the text that big.ParseFloat refuses, so
// names and dates skip the parse. A number has a digit or a point after an
// optional sign, or is Inf. It has digits after that, and maybe an exponent.
func mayBeNumber(s string) bool {
	if s != "" && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	if s[0] == 'i' || s[0] == 'I' {
		return true
	}
	for i := range len(s) {
		switch c := s[i]; {
		case c >= '0' && c <= '9' || c == '.':
		case i > 0 && (c == 'e' || c == 'E' || c == 'p' || c == 'P'):
			return true
		default:
			return false
		}
	}
	return true
}

// exact is a number key's big.Float form. A float64 key becomes the exact
// value of its shortest decimal, which is the value it stood for.
func (k sortKey) exact() *big.Float {
	if k.num != nil {
		return k.num
	}
	f, _, _ := big.ParseFloat(strconv.FormatFloat(k.f, 'g', -1, 64), 10, sortKeyPrecision, big.ToNearestEven)
	return f
}

func compareSortKeys(a, b sortKey) int {
	if a.class != b.class {
		if a.class < b.class {
			return -1
		}
		return 1
	}
	switch a.class {
	case sortClassNumber:
		if a.num != nil || b.num != nil {
			return a.exact().Cmp(b.exact())
		}
		switch {
		case a.f < b.f:
			return -1
		case a.f > b.f:
			return 1
		}
		return 0
	case sortClassText:
		return strings.Compare(a.text, b.text)
	}
	return 0
}

// prefix orders keys as compareSortKeys does, except that it is also the same
// for some that differ. It has the class, and then most bits of a number, or
// seven bytes of a text after those to skip, and how many are left there up to
// eight. So only texts with more than seven are the same without being equal.
func (k sortKey) prefix(skip int) uint64 {
	var bits uint64 // the lowest 62
	switch k.class {
	case sortClassNumber:
		f := k.f
		if k.num != nil {
			f, _ = k.num.Float64()
		}
		if bits = math.Float64bits(f); f < 0 {
			bits = ^bits
		} else {
			bits |= 1 << 63 // which makes both zeros the same
		}
		bits >>= 2
	case sortClassText:
		text := k.text[skip:]
		var start [8]byte
		copy(start[1:], text)
		bits = binary.BigEndian.Uint64(start[:])<<4 | uint64(min(len(text), 8))
	}
	return uint64(k.class)<<62 | bits
}
