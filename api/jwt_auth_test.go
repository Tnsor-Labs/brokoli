package api

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// through sends a request through JWTAuth and returns the status, the body and
// the claims that the next handler saw, if it was reached.
func through(us *UserStore, method, path string, header map[string]string) (code int, body string, claims *jwt.MapClaims, open bool) {
	r := httptest.NewRequest(method, path, nil)
	for k, v := range header {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	JWTAuth(us)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, _ = r.Context().Value("claims").(*jwt.MapClaims)
		open = IsOpenMode(r)
		w.WriteHeader(http.StatusTeapot)
	})).ServeHTTP(rec, r)
	return rec.Code, rec.Body.String(), claims, open
}

// oauthTokens connects a client to act as the person, or as an agent of theirs.
func (b *agentBed) oauthTokens(person, agentID string) *OAuthTokens {
	b.t.Helper()
	tokens, err := b.users.createOAuthGrant("client", b.ids[person], agentID, "")
	if err != nil {
		b.t.Fatal(err)
	}
	return tokens
}

const passed = http.StatusTeapot

// Which requests need somebody to have signed in.
func TestWhatPassesWithoutASession(t *testing.T) {
	empty, full := newTestUserStore(t), newTestUserStore(t)
	if _, err := full.CreateUser("ada", "Str0ng!Passw0rd", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	socket := map[string]string{"Upgrade": "websocket"}
	for _, c := range []struct {
		method, path      string
		header            map[string]string
		noUsers, hasUsers int
	}{
		{"GET", "/api/pipelines", nil, 503, 401},
		{"GET", "/api/pipelines", map[string]string{"Authorization": "Bearer x"}, 503, 401},
		{"GET", "/api/ws", socket, 503, 401},
		{"GET", "/api/capabilities", nil, passed, passed},
		{"POST", "/api/capabilities", nil, 503, 401},
		{"GET", "/", nil, passed, passed},
		{"GET", "/health", nil, passed, passed},
		{"POST", "/api/auth/login", nil, passed, passed},
		{"POST", "/api/auth/logout", nil, passed, passed},
		{"POST", "/api/auth/setup", nil, passed, passed},
		{"POST", "/api/auth/signup", nil, passed, passed},
		{"GET", "/api/auth/methods", nil, passed, passed},
		{"GET", "/api/auth/oauth/github", nil, passed, passed},
		{"GET", "/api/auth/me", nil, passed, 401},
		{"GET", "/api/auth/login/x", nil, passed, 401},
		{"GET", "/api/workers/claim", nil, 503, passed},
		{"GET", "/api/workers", nil, 503, 401},
		{"GET", "/api/samples/orders.csv", nil, 503, passed},
		{"GET", "/api/invites/x", nil, 503, passed},
		{"POST", "/api/pipelines/p/webhook", nil, 503, passed},
		{"GET", "/api/pipelines/p/webhook", nil, 503, 401},
	} {
		code, _, _, open := through(empty, c.method, c.path, c.header)
		if code != c.noUsers || open != (code == passed && c.path != "/api/capabilities") {
			t.Errorf("%s %s before the first user: %d, open mode %v, want %d", c.method, c.path, code, open, c.noUsers)
		}
		code, _, claims, open := through(full, c.method, c.path, c.header)
		if code != c.hasUsers || open || claims != nil {
			t.Errorf("%s %s: %d, open mode %v, claims %v, want %d", c.method, c.path, code, open, claims, c.hasUsers)
		}
	}
}

// Every kind of token is good on a request, in a cookie and on a socket.
func TestEveryTokenWorksOnEveryPath(t *testing.T) {
	defer func(f func(string) string) { OrgResolverFunc = f }(OrgResolverFunc)
	OrgResolverFunc = func(id string) string { return "org-of-" + id }
	defer func(f func(string) (*jwt.MapClaims, bool)) { BearerTokenResolverFunc = f }(BearerTokenResolverFunc)
	BearerTokenResolverFunc = func(token string) (*jwt.MapClaims, bool) {
		return &jwt.MapClaims{"sub": "from-the-extension"}, token == "brk_x"
	}
	b := newAgentBed(t)
	botID, bot := b.agent("bot", "editor", "ada", "ada", false)
	for name, c := range map[string]struct{ token, sub string }{
		"session":        {b.tokens["vic"], b.ids["vic"]},
		"agent":          {bot, botID},
		"oauth":          {b.oauthTokens("eve", "").AccessToken, b.ids["eve"]},
		"oauth as agent": {b.oauthTokens("ada", botID).AccessToken, botID},
		"extension":      {"brk_x", "from-the-extension"},
	} {
		for how, header := range map[string]map[string]string{
			"header":           {"Authorization": "Bearer " + c.token},
			"cookie":           {"Cookie": "brokoli_session=" + c.token},
			"socket":           {"Authorization": "Bearer " + c.token, "Upgrade": "WebSocket"},
			"socket by cookie": {"Cookie": "brokoli_session=" + c.token, "Upgrade": "websocket"},
		} {
			code, body, claims, _ := through(b.users, "GET", "/api/ws", header)
			if code != passed || claims == nil || (*claims)["sub"] != c.sub || (*claims)["org_id"] != "org-of-"+c.sub {
				t.Errorf("%s by %s: %d %s %v", name, how, code, body, claims)
			}
			header = maps.Clone(header)
			for k, v := range header {
				header[k] = strings.Replace(v, c.token, c.token+"x", 1)
			}
			if code, body, _, _ := through(b.users, "GET", "/api/ws", header); code != http.StatusUnauthorized {
				t.Errorf("%s by %s, one letter too many: %d %s, want 401", name, how, code, body)
			}
		}
	}
}

// A database that cannot be read says nothing about a token. A client that is
// told 401 signs its person out, or drops a connection that is still good.
func TestAnOutageDoesNotSignAnybodyOut(t *testing.T) {
	for table, tokens := range map[string]func(b *agentBed) string{
		"ended_sessions": func(b *agentBed) string { return b.tokens["vic"] },
		"agent_tokens":   func(b *agentBed) string { _, token := b.agent("bot", "editor", "ada", "ada", false); return token },
		"oauth_grants":   func(b *agentBed) string { return b.oauthTokens("eve", "").AccessToken },
	} {
		b := newAgentBed(t)
		token := tokens(b)
		header := map[string]string{"Authorization": "Bearer " + token}
		socket := map[string]string{"Authorization": "Bearer " + token, "Upgrade": "websocket"}
		if code, body, _, _ := through(b.users, "GET", "/api/pipelines", header); code != passed {
			t.Fatalf("%s: a good token: %d %s", table, code, body)
		}
		if _, err := b.users.db.Exec(`ALTER TABLE ` + table + ` RENAME TO away`); err != nil {
			t.Fatal(err)
		}
		for how, h := range map[string]map[string]string{"request": header, "socket": socket} {
			if code, body, _, _ := through(b.users, "GET", "/api/pipelines", h); code != http.StatusServiceUnavailable {
				t.Errorf("%s unreadable, %s: %d %s, want 503", table, how, code, body)
			}
		}
		if _, err := b.users.db.Exec(`ALTER TABLE away RENAME TO ` + table); err != nil {
			t.Fatal(err)
		}
		if code, body, _, _ := through(b.users, "GET", "/api/pipelines", header); code != passed {
			t.Errorf("%s readable again: %d %s", table, code, body)
		}
	}
}

// A refresh token that is presented twice ends its grant, because a copy of it
// is in use. One that could not be looked up is no such sign, and neither is a
// client one to forget its registration for.
func TestAnOutageDoesNotEndAnOAuthConnection(t *testing.T) {
	b := newAgentBed(t)
	botID, _ := b.agent("bot", "editor", "ada", "ada", false)
	client, tokens := b.connect("Claude", b.tokens["ada"], botID)
	access, refresh := tokens["access_token"].(string), tokens["refresh_token"].(string)
	for _, away := range [][2]string{ // what makes one lookup after the other fail
		{"ALTER TABLE oauth_clients RENAME TO away", "ALTER TABLE away RENAME TO oauth_clients"},
		{"ALTER TABLE oauth_grants RENAME TO away", "ALTER TABLE away RENAME TO oauth_grants"},
		{"ALTER TABLE users RENAME COLUMN disabled_at TO away", "ALTER TABLE users RENAME COLUMN away TO disabled_at"},
		{"ALTER TABLE users RENAME COLUMN owner_id TO away", "ALTER TABLE users RENAME COLUMN away TO owner_id"}, // only the agent's
	} {
		if _, err := b.users.db.Exec(away[0]); err != nil {
			t.Fatal(err)
		}
		code, body := b.form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}})
		if code < 500 {
			t.Errorf("%s: a refresh: %d %v, want an outage", away[0], code, body)
		}
		if _, err := b.users.db.Exec(away[1]); err != nil {
			t.Fatal(err)
		}
		if code, body, _, _ := through(b.users, "GET", "/api/pipelines", map[string]string{"Authorization": "Bearer " + access}); code != passed {
			t.Fatalf("%s: the grant ended with the outage: %d %s", away[0], code, body)
		}
	}
	code, body := b.form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}})
	if code != http.StatusOK {
		t.Errorf("a refresh after the outages: %d %v", code, body)
	}
}

func TestTheOriginOfASocket(t *testing.T) {
	b := newAgentBed(t)
	for _, c := range []struct {
		allowed, origin string
		code            int
	}{
		{"", "https://evil.example", passed},
		{"*", "https://evil.example", passed},
		{"https://a.example, https://b.example", "https://b.example", passed},
		{"https://a.example, https://b.example", "https://evil.example", http.StatusForbidden},
		{"https://a.example", "https://a.example.evil", http.StatusForbidden},
		{"https://a.example", "", passed},
	} {
		t.Setenv("BROKOLI_CORS_ORIGINS", c.allowed)
		header := map[string]string{"Upgrade": "websocket", "Authorization": "Bearer " + b.tokens["vic"]}
		if c.origin != "" {
			header["Origin"] = c.origin
		}
		if code, body, _, _ := through(b.users, "GET", "/api/ws", header); code != c.code {
			t.Errorf("allowed %q, origin %q: %d %s, want %d", c.allowed, c.origin, code, body, c.code)
		}
		delete(header, "Upgrade")
		if code, _, _, _ := through(b.users, "GET", "/api/ws", header); code != passed {
			t.Errorf("allowed %q, origin %q: a request that is no socket: %d", c.allowed, c.origin, code)
		}
	}
}

// A connection is only as good as the person who approved it, and as the agent
// it acts as.
func TestAnOAuthConnectionEndsWithWhoItActsAs(t *testing.T) {
	const disable = `UPDATE users SET disabled_at = '2026-01-01T00:00:00Z' WHERE id = ?`
	b := newAgentBed(t)
	for name, c := range map[string]struct {
		asAgent bool
		query   string // on the person, or on the agent
		agent   bool
	}{
		"disabled person":                {false, disable, false},
		"no longer a person":             {false, `UPDATE users SET kind = 'agent' WHERE id = ?`, false},
		"disabled person, as an agent":   {true, disable, false},
		"disabled agent":                 {true, disable, true},
		"deleted agent":                  {true, `DELETE FROM users WHERE id = ?`, true},
		"agent that somebody else owns":  {true, `UPDATE users SET owner_id = 'x' WHERE id = ?`, true},
		"deleted person":                 {false, `DELETE FROM users WHERE id = ?`, false},
		"deleted person, as their agent": {true, `DELETE FROM users WHERE id = ?`, false},
	} {
		person := strings.ToLower("p" + generateID()[:8])
		u, err := b.users.CreateUser(person, "Str0ng!Passw0rd", RoleEditor)
		if err != nil {
			t.Fatal(err)
		}
		b.ids[person] = u.ID
		target, agentID := u.ID, ""
		if c.asAgent {
			a, err := b.users.CreateAgent("bot-"+person, "", "viewer", u.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			agentID = a.ID
			if c.agent {
				target = a.ID
			}
		}
		client, err := b.users.RegisterOAuthClient("Claude", []string{"http://localhost:3333/cb"})
		if err != nil {
			t.Fatal(err)
		}
		tokens, err := b.users.createOAuthGrant(client.ID, u.ID, agentID, "mcp")
		if err != nil {
			t.Fatal(err)
		}
		header := map[string]string{"Authorization": "Bearer " + tokens.AccessToken}
		if code, body, _, _ := through(b.users, "GET", "/api/pipelines", header); code != passed {
			t.Fatalf("%s: before: %d %s", name, code, body)
		}
		if _, err := b.users.db.Exec(c.query, target); err != nil {
			t.Fatal(err)
		}
		if code, body, _, _ := through(b.users, "GET", "/api/pipelines", header); code != http.StatusUnauthorized {
			t.Errorf("%s: the access token: %d %s, want 401", name, code, body)
		}
		code, body := b.form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.RefreshToken}, "client_id": {client.ID}})
		if code != http.StatusBadRequest || body["error"] != "invalid_grant" {
			t.Errorf("%s: the refresh token: %d %v, want invalid_grant", name, code, body)
		}
	}
}

// An approval and the code it gives survive an outage: both can be repeated.
func TestAnOutageDoesNotRefuseAnApproval(t *testing.T) {
	b := newAgentBed(t)
	client, err := b.users.RegisterOAuthClient("Claude", []string{"http://localhost:3333/cb"})
	if err != nil {
		t.Fatal(err)
	}
	const verifier = "a-verifier-that-is-long-enough-to-be-a-real-pkce-verifier-0123"
	query := url.Values{"response_type": {"code"}, "client_id": {client.ID}, "redirect_uri": {"http://localhost:3333/cb"},
		"code_challenge": {pkceS256(verifier)}, "code_challenge_method": {"S256"}, "state": {"s"}}
	during := func(away, back string, do func() int) {
		t.Helper()
		if _, err := b.users.db.Exec(away); err != nil {
			t.Fatal(err)
		}
		if code := do(); code < 500 {
			t.Errorf("%s: %d, want an outage", away, code)
		}
		if _, err := b.users.db.Exec(back); err != nil {
			t.Fatal(err)
		}
	}
	during("ALTER TABLE users RENAME COLUMN disabled_at TO away", "ALTER TABLE users RENAME COLUMN away TO disabled_at", func() int {
		code, _ := b.approve(b.tokens["ada"], query)
		return code
	})
	status, code := b.approve(b.tokens["ada"], query)
	if status != http.StatusOK {
		t.Fatalf("approve after the outage: %d %s", status, code)
	}
	redeem := func() int {
		status, _ := b.form("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client.ID},
			"redirect_uri": {"http://localhost:3333/cb"}, "code_verifier": {verifier}})
		return status
	}
	during("ALTER TABLE oauth_codes RENAME TO away", "ALTER TABLE away RENAME TO oauth_codes", redeem)
	if status := redeem(); status != http.StatusOK {
		t.Errorf("the code after the outage: %d", status)
	}
}

// Only a person accepts an invite. An agent's token there counts as none.
func TestAnInviteDoesNotKnowAgents(t *testing.T) {
	b := newAgentBed(t)
	_, bot := b.agent("bot", "editor", "ada", "ada", false)
	for name, c := range map[string]struct {
		token  string
		signed bool
	}{"person": {b.tokens["vic"], true}, "agent": {bot, false}, "oauth": {b.oauthTokens("vic", "").AccessToken, false}} {
		code, _, claims, _ := through(b.users, "POST", "/api/invites/x/accept", map[string]string{"Authorization": "Bearer " + c.token})
		if code != passed || (claims != nil) != c.signed {
			t.Errorf("%s: %d, claims %v", name, code, claims)
		}
	}
}
