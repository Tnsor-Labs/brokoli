package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// signIn is a person's token from a real login.
func (b *agentBed) signIn(user, password string) string {
	b.t.Helper()
	code, res, raw := b.do(http.MethodPost, "/api/auth/login", "", `{"username":"`+user+`","password":"`+password+`"}`)
	token, _ := res["token"].(string)
	if code != http.StatusOK || token == "" {
		b.t.Fatalf("sign in %s: %d %s", user, code, raw)
	}
	return token
}

// alive reports whether token still authenticates.
func (b *agentBed) alive(token string) bool {
	b.t.Helper()
	code, _, raw := b.do(http.MethodGet, "/api/auth/me", token, "")
	if code != http.StatusOK && code != http.StatusUnauthorized {
		b.t.Fatalf("me: %d %s", code, raw)
	}
	return code == http.StatusOK
}

const bedPassword, newPassword = "Str0ng!Passw0rd", "An0ther!Passw0rd"

// Signing out ends that session on the server, and no other.
func TestLogoutEndsTheSession(t *testing.T) {
	b := newAgentBed(t)
	laptop, phone := b.tokens["vic"], b.signIn("vic", bedPassword)
	if code, _, raw := b.do(http.MethodPost, "/api/auth/logout", laptop, ""); code != http.StatusOK {
		t.Fatalf("logout: %d %s", code, raw)
	}
	if b.alive(laptop) {
		t.Error("a signed-out token still works")
	}
	if !b.alive(phone) {
		t.Error("signing out on one device signed out another")
	}

	// The browser may send only the cookie.
	req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: "brokoli_session", Value: phone})
	b.srv.router.ServeHTTP(httptest.NewRecorder(), req)
	if b.alive(phone) {
		t.Error("signing out with the cookie alone left the token working")
	}
	// Signing out with nothing to end is not an error.
	if code, _, _ := b.do(http.MethodPost, "/api/auth/logout", "", ""); code != http.StatusOK {
		t.Errorf("logout with no session: %d", code)
	}
}

// Changing a password ends every session but gives the caller a new one,
// for the same person and no longer than the old one had left.
func TestAPasswordChangeEndsTheOtherSessions(t *testing.T) {
	b := newAgentBed(t)
	here, elsewhere := b.tokens["vic"], b.signIn("vic", bedPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password",
		strings.NewReader(`{"current_password":"`+bedPassword+`","new_password":"`+newPassword+`"}`))
	req.Header.Set("Authorization", "Bearer "+here)
	rec := httptest.NewRecorder()
	b.srv.router.ServeHTTP(rec, req)
	var res struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("change password: %d %s", rec.Code, rec.Body.String())
	}
	if b.alive(here) || b.alive(elsewhere) {
		t.Error("a session from before the password change still works")
	}
	if !b.alive(res.Token) {
		t.Fatal("the session given in return does not work")
	}
	if cookies := rec.Result().Cookies(); len(cookies) != 1 || cookies[0].Value != res.Token {
		t.Errorf("cookies %v, want the new session", cookies)
	}
	was, err := ParseToken(here)
	if err != nil {
		t.Fatal(err)
	}
	now, err := ParseToken(res.Token)
	if err != nil {
		t.Fatal(err)
	}
	if (*now)["sub"] != (*was)["sub"] || (*now)["exp"] != (*was)["exp"] || (*now)["jti"] == (*was)["jti"] {
		t.Errorf("renewed %v from %v", *now, *was)
	}
	if !b.alive(b.tokens["eve"]) {
		t.Error("vic's password change signed eve out")
	}
	if !b.alive(b.signIn("vic", newPassword)) {
		t.Error("a sign-in after the change does not work")
	}
}

// An API or agent token that reaches the password route is not turned into
// a sign-in session.
func TestOnlyASessionIsRenewed(t *testing.T) {
	b := newAgentBed(t)
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	for name, bearer := range map[string]string{"an opaque token": "brk_0123456789", "another person's session": b.tokens["eve"], "none": ""} {
		r.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		if token, err := renewSession(rec, r, b.ids["vic"]); token != "" || err != nil || len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s: renewed to %q (%v)", name, token, err)
		}
	}
}

// An admin ends someone's sessions by resetting the password, or on their
// own for an account that has none; nobody else can.
func TestAnAdminEndsSomeonesSessions(t *testing.T) {
	b := newAgentBed(t)
	path := "/api/auth/users/" + b.ids["vic"] + "/end-sessions"
	if code, _, _ := b.do(http.MethodPost, path, b.tokens["eve"], ""); code != http.StatusForbidden || !b.alive(b.tokens["vic"]) {
		t.Errorf("an editor ending vic's sessions: %d, vic signed in: %v", code, b.alive(b.tokens["vic"]))
	}
	if code, _, raw := b.do(http.MethodPost, path, b.tokens["ada"], ""); code != http.StatusOK || strings.Contains(raw, "token") {
		t.Fatalf("admin: %d %s", code, raw)
	}
	if b.alive(b.tokens["vic"]) || !b.alive(b.tokens["ada"]) {
		t.Error("want vic signed out and ada not")
	}
	token := b.signIn("vic", bedPassword)
	if code, _, raw := b.do(http.MethodPost, "/api/auth/admin-reset-password", b.tokens["ada"],
		`{"user_id":"`+b.ids["vic"]+`","new_password":"`+newPassword+`"}`); code != http.StatusOK {
		t.Fatalf("reset: %d %s", code, raw)
	}
	if b.alive(token) {
		t.Error("a session outlived an admin's password reset")
	}
}

// People sign themselves out everywhere else without a password, which an
// account that signs in through a provider does not have.
func TestAPersonEndsTheirOwnOtherSessions(t *testing.T) {
	b := newAgentBed(t)
	here, elsewhere := b.tokens["vic"], b.signIn("vic", bedPassword)
	code, res, raw := b.do(http.MethodPost, "/api/auth/users/"+b.ids["vic"]+"/end-sessions", here, "")
	if code != http.StatusOK {
		t.Fatalf("end own sessions: %d %s", code, raw)
	}
	renewed, _ := res["token"].(string)
	if b.alive(here) || b.alive(elsewhere) || !b.alive(renewed) {
		t.Errorf("old session %v, other session %v, new session %v; want only the new one", b.alive(here), b.alive(elsewhere), b.alive(renewed))
	}
}

// Tokens from before sessions could be ended carry neither an id nor an
// issue time. They work until the person's sessions are ended.
func TestTokensFromBeforeSessionsCouldBeEnded(t *testing.T) {
	b := newAgentBed(t)
	old, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": b.ids["vic"], "username": "vic",
		"role": string(RoleViewer), "exp": time.Now().Add(time.Hour).Unix()}).SignedString(jwtKey())
	if err != nil {
		t.Fatal(err)
	}
	if !b.alive(old) {
		t.Fatal("an upgrade signed everyone out")
	}
	if err := b.users.EndSessions(b.ids["vic"]); err != nil {
		t.Fatal(err)
	}
	if b.alive(old) {
		t.Error("it outlived the end of vic's sessions")
	}
}

// A person who no longer exists has no session, and one that cannot be
// looked up is refused as an outage: a 401 would sign everyone out.
func TestASessionIsRefusedWhenItsPersonCannotBeFound(t *testing.T) {
	b := newAgentBed(t)
	if _, err := b.users.db.Exec(`DELETE FROM users WHERE id = ?`, b.ids["vic"]); err != nil {
		t.Fatal(err)
	}
	if b.alive(b.tokens["vic"]) {
		t.Error("a deleted person's token still works")
	}
	if _, err := b.users.db.Exec(`DROP TABLE ended_sessions`); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := b.do(http.MethodGet, "/api/auth/me", b.tokens["eve"], ""); code != http.StatusServiceUnavailable {
		t.Errorf("sessions unreadable: %d %s, want 503", code, raw)
	}
}

// A token issued in the very millisecond its person's sessions are ended is
// ended too, while the one given in return is good.
func TestEndingSessionsCoversTheSameMillisecond(t *testing.T) {
	b := newAgentBed(t)
	for i := range 50 {
		token, err := SignToken(jwt.MapClaims{"sub": b.ids["vic"], "exp": time.Now().Add(time.Hour).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.users.EndSessions(b.ids["vic"]); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		renewed, err := renewSession(httptest.NewRecorder(), r, b.ids["vic"])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.users.parseSession(token); err == nil {
			t.Fatalf("round %d: the token from just before is still good", i)
		}
		if _, err := b.users.parseSession(renewed); err != nil {
			t.Fatalf("round %d: the renewed token is refused: %v", i, err)
		}
	}
}

// Ended sessions are forgotten once their tokens have expired, and one with
// no expiry never is.
func TestEndedSessionsArePruned(t *testing.T) {
	b := newAgentBed(t)
	for jti, claims := range map[string]jwt.MapClaims{
		"expired": {"jti": "expired", "exp": float64(time.Now().Add(-time.Hour).Unix())},
		"forever": {"jti": "forever"},
	} {
		if err := b.users.endSession(claims); err != nil {
			t.Fatalf("%s: %v", jti, err)
		}
	}
	if err := b.users.endSession(jwt.MapClaims{"jti": "today", "exp": float64(time.Now().Add(time.Hour).Unix())}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := b.users.db.QueryRow(`SELECT COUNT(*) FROM ended_sessions WHERE jti IN ('forever', 'today')`).Scan(&left); err != nil || left != 2 {
		t.Errorf("%d of the 2 live entries kept (%v)", left, err)
	}
	if err := b.users.db.QueryRow(`SELECT COUNT(*) FROM ended_sessions WHERE jti = 'expired'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("the expired entry was kept (%v)", err)
	}
}

// The live-state socket and the invite routes authenticate on their own
// paths through the middleware, and refuse an ended session too.
func TestAnEndedSessionIsRefusedOnEveryPath(t *testing.T) {
	b := newAgentBed(t)
	token := b.tokens["vic"]
	// authenticated reports whether the middleware put claims on r.
	authenticated := func(r *http.Request) bool {
		r.Header.Set("Authorization", "Bearer "+token)
		var ok bool
		JWTAuth(b.users)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ok = r.Context().Value("claims") != nil
		})).ServeHTTP(httptest.NewRecorder(), r)
		return ok
	}
	socket := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/ws", nil)
		r.Header.Set("Upgrade", "websocket")
		return r
	}
	invite := func() *http.Request { return httptest.NewRequest(http.MethodPost, "/api/invites/x/accept", nil) }
	if !authenticated(socket()) || !authenticated(invite()) {
		t.Fatal("a live session is refused")
	}
	if err := b.users.EndSessions(b.ids["vic"]); err != nil {
		t.Fatal(err)
	}
	if authenticated(socket()) {
		t.Error("the socket accepted an ended session")
	}
	if authenticated(invite()) {
		t.Error("the invite routes accepted an ended session")
	}
}
