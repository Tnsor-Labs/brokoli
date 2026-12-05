package engine

import "testing"

// TestResolveRedactionFloor covers L3: the secret-masking floor is overridable
// via BROKOLI_REDACTION_MIN_BYTES, defaults to 8, and rejects non-positive or
// non-numeric values rather than silently disabling masking.
func TestResolveRedactionFloor(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want int
	}{
		{"default-when-unset", "", 8},
		{"override-lower", "4", 4},
		{"override-higher", "16", 16},
		{"zero-invalid", "0", 8},
		{"negative-invalid", "-3", 8},
		{"nonnumeric-invalid", "x", 8},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("BROKOLI_REDACTION_MIN_BYTES", c.env)
			if got := resolveRedactionFloor(); got != c.want {
				t.Fatalf("BROKOLI_REDACTION_MIN_BYTES=%q: floor=%d, want %d", c.env, got, c.want)
			}
		})
	}
}
