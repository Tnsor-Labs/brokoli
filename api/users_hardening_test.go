package api

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestBcryptCost covers the SOC 2 hardening of the password hashing cost (L1):
// a >= 12 default, an env override, and clamping to bcrypt's valid range.
func TestBcryptCost(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want int
	}{
		{"default-when-unset", "", 12},
		{"env-override", "14", 14},
		{"clamp-below-min", "2", bcrypt.MinCost},
		{"clamp-above-max", "99", bcrypt.MaxCost},
		{"invalid-falls-back-to-default", "notanint", 12},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("BROKOLI_BCRYPT_COST", c.env)
			if got := bcryptCost(); got != c.want {
				t.Fatalf("BROKOLI_BCRYPT_COST=%q: cost=%d, want %d", c.env, got, c.want)
			}
		})
	}
}
