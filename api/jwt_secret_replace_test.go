package api

import (
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/datacap"
	"github.com/golang-jwt/jwt/v5"
)

const (
	oldSecret = "the-old-signing-secret-0123456789abcdef"
	newSecret = "the-new-signing-secret-0123456789abcdef"
)

// restartWith is a server restart with these secrets configured.
func restartWith(t *testing.T, signing, accepted string) {
	t.Helper()
	t.Setenv("BROKOLI_JWT_SECRET", signing)
	t.Setenv("BROKOLI_JWT_SECRET_ACCEPTED", accepted)
	resetJWTSecretForTest(t)
	InitJWTSecret()
}

func sessionToken(t *testing.T) string {
	t.Helper()
	token, err := SignToken(jwt.MapClaims{"sub": "ada", "exp": time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func verifies(token string) bool {
	_, err := ParseToken(token)
	return err == nil
}

// The steps of docs/sessions.md: at each one, servers of the step before
// and of this one run side by side, and both accept every session out.
func TestReplacingTheSigningSecretKeepsSessions(t *testing.T) {
	restartWith(t, oldSecret, "")
	before := sessionToken(t)

	restartWith(t, oldSecret, newSecret)
	if !verifies(before) {
		t.Fatal("accepting the new secret refused the current one")
	}
	during := sessionToken(t)

	restartWith(t, newSecret, oldSecret)
	if !verifies(before) || !verifies(during) {
		t.Fatal("switching secrets ended the sessions already out")
	}
	after := sessionToken(t)

	restartWith(t, oldSecret, newSecret) // a server not switched yet
	if !verifies(after) {
		t.Error("a server not switched yet refused a session from one that is")
	}

	restartWith(t, newSecret, "")
	if verifies(before) || verifies(during) {
		t.Error("the old secret still verifies once it is no longer accepted")
	}
	if !verifies(after) {
		t.Error("a session under the new secret was refused")
	}
}

func TestAShortAcceptedSecretIsRefusedAtStartup(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("a 5-byte accepted secret was taken")
		}
	}()
	restartWith(t, newSecret, "short")
}

// Workers hold data capabilities, keyed from the same secret, while a run
// is in progress.
func TestReplacingTheSigningSecretKeepsDataCapabilities(t *testing.T) {
	was, err := newDatacapIssuer([]byte(oldSecret), nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := was.Issue(datacap.Capability{OrgID: "o", RunID: "r", NodeID: "n", Attempt: 1, FencingGeneration: 1,
		Direction: datacap.DirectionRead, Namespace: "r", ObjectID: "x", NotAfter: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	req := datacap.Request{OrgID: "o", RunID: "r", NodeID: "n", Attempt: 1, FencingGeneration: 1,
		Direction: datacap.DirectionRead, Namespace: "r", ObjectID: "x"}
	for _, tc := range []struct {
		accepted []byte
		want     bool
	}{{[]byte(oldSecret), true}, {nil, false}} {
		now, err := newDatacapIssuer([]byte(newSecret), tc.accepted)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := now.Verify(token, req); (err == nil) != tc.want {
			t.Errorf("accepting the old secret: %v, a capability under it: %v", tc.want, err)
		}
	}
}
