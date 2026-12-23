package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The login screen shows which version it is about to sign in to, also
// before the first administrator exists (#319). Only the version is public:
// /api/system/info stays closed, since it also tells how busy the server is.
func TestTheVersionIsReadableBeforeSigningIn(t *testing.T) {
	original := buildVersion
	t.Cleanup(func() { buildVersion = original })
	SetBuildVersion("v1.2.3")

	us := newTestUserStore(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/methods", authMethodsHandler)
	mux.HandleFunc("/api/system/info", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	server := JWTAuth(us)(mux)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	check := func(t *testing.T, infoStatus int) {
		t.Helper()
		rec := get("/api/auth/methods")
		var got struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.Version != "v1.2.3" {
			t.Errorf("methods answered %d %s (%v)", rec.Code, rec.Body, err)
		}
		if rec := get("/api/system/info"); rec.Code != infoStatus {
			t.Errorf("system info answered %d, want %d", rec.Code, infoStatus)
		}
	}

	t.Run("fresh install", func(t *testing.T) { check(t, http.StatusServiceUnavailable) })
	if _, err := us.CreateUser("ada", "ValidPass123!", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	t.Run("signed out", func(t *testing.T) { check(t, http.StatusUnauthorized) })
}
