package api

import (
	"strings"
	"testing"
)

// A BROKOLI_JWT_SECRET shorter than 32 bytes used to be accepted on the env
// path (unlike the file path, which requires >= 32), which both weakened the
// HS256 key and silently disabled data capabilities, since datacap derives
// its key from this secret through datacap.DeriveKey (>= 32 bytes required).
func TestLoadJWTSecret_RejectsShortEnvSecret(t *testing.T) {
	t.Setenv("BROKOLI_JWT_SECRET", strings.Repeat("x", 31)) // one byte short
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected a panic for a BROKOLI_JWT_SECRET shorter than 32 bytes")
		}
		if msg, ok := r.(string); ok && !strings.Contains(msg, "at least 32 bytes") {
			t.Errorf("panic message should name the 32-byte minimum, got: %q", msg)
		}
	}()
	loadJWTSecret()
}

func TestLoadJWTSecret_AcceptsEnvSecretAtFloor(t *testing.T) {
	secret := strings.Repeat("x", 32)
	t.Setenv("BROKOLI_JWT_SECRET", secret)
	got := loadJWTSecret()
	if string(got) != secret {
		t.Fatalf("loadJWTSecret returned %d bytes, want the configured %d-byte secret verbatim", len(got), len(secret))
	}
}
