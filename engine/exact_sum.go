package engine

import (
	"math"
	"math/big"
	"strconv"
)

// exactSum adds float64 values without rounding until float reads the total,
// so the total is the same whatever order the values arrive in. Plain
// addition is not: 1e16, 1, -1e16, 1 adds up to 1, and sorted, to 0.
//
// The total is held as a few floats that do not overlap, smallest first
// (Shewchuk's algorithm, which Python's math.fsum uses). One or two are
// enough for ordinary data.
type exactSum struct {
	parts []float64
	// wide takes over when parts would overflow, which the values can do on
	// the way to a total that fits.
	wide *big.Float
	// special is the sum of the infinities and NaNs, which is their own sum
	// in any order.
	special float64
}

// wideSumBits holds any total of 2^64 float64 values exactly.
const wideSumBits = 2200

// add adds an aggregated value if it is a number, as toFloat reads it,
// except that an integer too large for a float64 is added exactly.
func (s *exactSum) add(v any) bool {
	f, ok := toFloat(v)
	if !ok {
		return false
	}
	if math.Abs(f) >= maxExactInt {
		switch v := v.(type) {
		case int:
			s.addInt(int64(v))
			return true
		case int64:
			s.addInt(v)
			return true
		case uint64:
			s.addUint(v)
			return true
		case string:
			if i, err := strconv.ParseInt(v, 10, 64); err == nil {
				s.addInt(i)
				return true
			}
			if u, err := strconv.ParseUint(v, 10, 64); err == nil {
				s.addUint(u)
				return true
			}
		}
	}
	s.addFloat(f)
	return true
}

// addInt adds the two halves of v, which a float64 holds exactly.
func (s *exactSum) addInt(v int64) {
	low := v & math.MaxUint32
	s.addFloat(float64(v - low))
	s.addFloat(float64(low))
}

func (s *exactSum) addUint(v uint64) {
	low := v & math.MaxUint32
	s.addFloat(float64(v - low))
	s.addFloat(float64(low))
}

func (s *exactSum) addFloat(x float64) {
	if math.IsInf(x, 0) || math.IsNaN(x) {
		s.special += x
		return
	}
	if s.wide != nil {
		s.addWide(x)
		return
	}
	kept := s.parts[:0]
	for i, y := range s.parts {
		if math.Abs(x) < math.Abs(y) {
			x, y = y, x
		}
		sum := x + y
		if math.IsInf(sum, 0) {
			s.wide = new(big.Float).SetPrec(wideSumBits)
			s.addWide(x)
			s.addWide(y)
			for _, p := range kept {
				s.addWide(p)
			}
			for _, p := range s.parts[i+1:] {
				s.addWide(p)
			}
			s.parts = nil
			return
		}
		if rest := y - (sum - x); rest != 0 {
			kept = append(kept, rest)
		}
		x = sum
	}
	s.parts = append(kept, x)
}

func (s *exactSum) addWide(x float64) {
	s.wide.Add(s.wide, new(big.Float).SetFloat64(x))
}

// float returns the total, rounded once to the nearest float64. An empty sum
// is zero.
func (s *exactSum) float() float64 {
	if s.special != 0 {
		return s.special
	}
	if s.wide != nil {
		f, _ := s.wide.Float64()
		return f
	}
	n := len(s.parts)
	if n == 0 {
		return 0
	}
	total, rest := s.parts[n-1], 0.0
	n--
	for n > 0 && rest == 0 {
		x, y := total, s.parts[n-1]
		n--
		total = x + y
		rest = y - (total - x)
	}
	// A rest of exactly half a unit was rounded to even. The parts below it
	// decide instead when they lean the same way.
	if n > 0 && math.Signbit(rest) == math.Signbit(s.parts[n-1]) && s.parts[n-1] != 0 {
		twice := rest * 2
		if up := total + twice; up-total == twice {
			total = up
		}
	}
	return total
}
