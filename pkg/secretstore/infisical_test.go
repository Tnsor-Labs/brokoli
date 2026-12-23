package secretstore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInfisicalValidateSettings(t *testing.T) {
	good := Settings{"address": "https://us.infisical.com", "project_id": "p", "environment": "prod"}
	without := func(key string) Settings {
		s := Settings{}
		for k, v := range good {
			if k != key {
				s[k] = v
			}
		}
		return s
	}
	for _, tc := range []struct {
		name string
		s    Settings
		auth AuthMethod
		a    Settings
		want string // "" when it is accepted
	}{
		{"token", good, AuthToken, Settings{"client_id": "c"}, ""},
		{"oidc", good, AuthOIDC, Settings{"identity_id": "i"}, ""},
		{"ambient", good, AuthAmbient, Settings{"identity_id": "i"}, ""},
		{"no address", without("address"), AuthToken, Settings{"client_id": "c"}, "settings.address is required"},
		{"no project", without("project_id"), AuthToken, Settings{"client_id": "c"}, "settings.project_id"},
		{"no environment", without("environment"), AuthToken, Settings{"client_id": "c"}, "settings.environment"},
		{"token without a client id", good, AuthToken, Settings{"identity_id": "i"}, "auth_settings.client_id"},
		{"oidc without an identity", good, AuthOIDC, Settings{"client_id": "c"}, "auth_settings.identity_id"},
		{"plain http", Settings{"address": "http://infisical.example.com", "project_id": "p", "environment": "prod"},
			AuthToken, Settings{"client_id": "c"}, "use https"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Infisical().ValidateSettings(tc.s, tc.auth, tc.a)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
	if a := Infisical().Audience(nil, Settings{}); a != "infisical" {
		t.Errorf("default audience %q", a)
	}
}

// fakeInfisical answers logins, and reads with secret. It records each
// request as "METHOD escaped-path body".
func fakeInfisical(t *testing.T, secret string) (string, *[]string) {
	t.Helper()
	withLoopback(t)
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.EscapedPath()+" "+string(body))
		if strings.HasSuffix(r.URL.Path, "/login") {
			_, _ = io.WriteString(w, `{"accessToken":"session","tokenType":"Bearer"}`)
			return
		}
		_, _ = io.WriteString(w, secret)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &got
}

// Each auth method logs in at its own endpoint with its own credential, and
// Close revokes the session it was given.
func TestInfisicalLogins(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("pod-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := serviceAccountTokenPath
	serviceAccountTokenPath = tokenFile
	t.Cleanup(func() { serviceAccountTokenPath = prev })

	for _, tc := range []struct {
		id   Identity
		path string
		body map[string]string
	}{
		{Identity{Method: AuthToken, Token: "shh", Settings: Settings{"client_id": "c1"}},
			"universal-auth", map[string]string{"clientId": "c1", "clientSecret": "shh"}},
		{Identity{Method: AuthOIDC, Token: "run-jwt", Settings: Settings{"identity_id": "i1"}},
			"oidc-auth", map[string]string{"identityId": "i1", "jwt": "run-jwt"}},
		{Identity{Method: AuthAmbient, Settings: Settings{"identity_id": "i1"}},
			"kubernetes-auth", map[string]string{"identityId": "i1", "jwt": "pod-jwt"}},
	} {
		t.Run(string(tc.id.Method), func(t *testing.T) {
			addr, got := fakeInfisical(t, `{}`)
			st, err := Infisical().Open(context.Background(), Settings{"address": addr, "project_id": "p", "environment": "prod"}, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			st.Close()
			if len(*got) != 2 {
				t.Fatalf("requests: %q", *got)
			}
			login, body, _ := strings.Cut(strings.TrimPrefix((*got)[0], "POST "), " ")
			sent := map[string]string{}
			_ = json.Unmarshal([]byte(body), &sent)
			if login != "/api/v1/auth/"+tc.path+"/login" || len(sent) != len(tc.body) {
				t.Fatalf("login %s with %v", login, sent)
			}
			for k, v := range tc.body {
				if sent[k] != v {
					t.Errorf("%s = %q, want %q", k, sent[k], v)
				}
			}
			if (*got)[1] != `POST /api/v1/auth/token/revoke {"accessToken":"session"}` {
				t.Errorf("close sent %s", (*got)[1])
			}
		})
	}
}

func infisicalAt(t *testing.T, addr string) Store {
	t.Helper()
	st, err := Infisical().Open(context.Background(), Settings{"address": addr, "project_id": "p", "environment": "prod"},
		Identity{Method: AuthToken, Token: "shh", Settings: Settings{"client_id": "c1"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// An identity that may list a secret and not read it gets 200 with a
// placeholder. That must never be used as the password.
func TestInfisicalRefusesAHiddenValue(t *testing.T) {
	addr, _ := fakeInfisical(t, `{"secret":{"secretValue":"<hidden-by-infisical>","secretValueHidden":true,"version":1}}`)
	sec, err := infisicalAt(t, addr).Get(context.Background(), "PASSWORD", "")
	if !errors.Is(err, ErrPermission) || sec.Value != nil {
		t.Fatalf("%+v %v", sec, err)
	}
}

func TestInfisicalRefusesAResponseWithoutASecret(t *testing.T) {
	addr, _ := fakeInfisical(t, `{}`)
	if sec, err := infisicalAt(t, addr).Get(context.Background(), "PASSWORD", ""); err == nil {
		t.Fatalf("read %+v from a response that holds no secret", sec)
	}
}

// A name is one path segment, whatever characters it has.
func TestInfisicalEscapesTheSecretName(t *testing.T) {
	addr, got := fakeInfisical(t, `{"secret":{"secretValue":"v","version":1}}`)
	st := infisicalAt(t, addr)
	if _, err := st.Get(context.Background(), "team/A%2FB C", ""); err != nil {
		t.Fatal(err)
	}
	if want := "GET /api/v4/secrets/A%252FB%20C "; (*got)[1] != want {
		t.Fatalf("got %q, want %q", (*got)[1], want)
	}
	for _, bad := range []string{"", "/", "../PASSWORD"} {
		if _, err := st.Get(context.Background(), bad, ""); err == nil {
			t.Errorf("path %q was accepted", bad)
		}
	}
	if _, err := st.Get(context.Background(), "PASSWORD", "latest"); err == nil {
		t.Error("version \"latest\" was accepted")
	}
}

// A 307 repeats the body, and the login's body is the client secret.
func TestInfisicalDoesNotFollowARedirectToAnotherServer(t *testing.T) {
	other, got := fakeInfisical(t, `{}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	_, err := Infisical().Open(context.Background(), Settings{"address": srv.URL, "project_id": "p", "environment": "prod"},
		Identity{Method: AuthToken, Token: "shh", Settings: Settings{"client_id": "c1"}})
	if err == nil || !strings.Contains(err.Error(), "refusing a redirect") || len(*got) != 0 {
		t.Fatalf("err %v, the other server received %q", err, *got)
	}
}
