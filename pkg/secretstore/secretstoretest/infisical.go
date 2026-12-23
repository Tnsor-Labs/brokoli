package secretstoretest

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
)

// Infisical is a project on a real Infisical server, with a machine
// identity that may read it.
type Infisical struct {
	Addr         string
	ProjectID    string
	ClientID     string
	ClientSecret string

	t     *testing.T
	admin string
	org   string
}

var infisicalAdmin struct {
	sync.Mutex
	token, org string
}

// NeedInfisical returns a new project on the server that
// BROKOLI_TEST_INFISICAL_ADDR names, and skips the test when it is unset:
//
//	docker compose -f docker-compose.test.yml up -d infisical
//	BROKOLI_TEST_INFISICAL_ADDR=http://127.0.0.1:25548 go test ./pkg/secretstore ./engine -run Infisical
//
// The first call signs up the server's administrator, with a fixed test
// password, or logs in as it when an earlier run already did.
func NeedInfisical(t *testing.T) *Infisical {
	t.Helper()
	addr := strings.TrimRight(os.Getenv("BROKOLI_TEST_INFISICAL_ADDR"), "/")
	if addr == "" {
		t.Skip("BROKOLI_TEST_INFISICAL_ADDR is not set; start the infisical service in docker-compose.test.yml")
	}
	i := &Infisical{Addr: addr, t: t}
	i.signIn()

	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := "brokoli-test-" + hex.EncodeToString(suffix)
	i.ProjectID = text(t, i.call("POST", "/v2/workspace", map[string]any{"projectName": name}), "project", "id")
	identity := text(t, i.call("POST", "/v1/identities", map[string]any{"name": name, "organizationId": i.org, "role": "no-access"}), "identity", "id")
	auth := "/v1/auth/universal-auth/identities/" + identity
	i.ClientID = text(t, i.call("POST", auth, map[string]any{}), "identityUniversalAuth", "clientId")
	i.ClientSecret = text(t, i.call("POST", auth+"/client-secrets", map[string]any{}), "clientSecret")
	i.call("POST", "/v2/workspace/"+i.ProjectID+"/identity-memberships/"+identity, map[string]any{"role": "viewer"})
	return i
}

// Folder creates a folder at the root of the prod environment.
func (i *Infisical) Folder(name string) {
	i.t.Helper()
	i.call("POST", "/v1/folders", map[string]any{"workspaceId": i.ProjectID, "environment": "prod", "path": "/", "name": name})
}

// Create stores a new secret in a folder of the prod environment.
func (i *Infisical) Create(folder, name, value string) {
	i.t.Helper()
	i.call("POST", "/v4/secrets/"+url.PathEscape(name), i.secret(folder, value))
}

// Update stores a new version of a secret.
func (i *Infisical) Update(folder, name, value string) {
	i.t.Helper()
	i.call("PATCH", "/v4/secrets/"+url.PathEscape(name), i.secret(folder, value))
}

func (i *Infisical) secret(folder, value string) map[string]any {
	return map[string]any{"projectId": i.ProjectID, "environment": "prod", "secretPath": folder, "secretValue": value}
}

// signIn makes i an administrator of the server's one organization.
func (i *Infisical) signIn() {
	i.t.Helper()
	infisicalAdmin.Lock()
	defer infisicalAdmin.Unlock()
	if infisicalAdmin.token == "" {
		const email, password = "admin@example.com", "Test-only-pass-1" // #nosec G101 -- a throwaway test server
		// Refused with 400 when the server already has its administrator.
		_, _ = i.send("POST", "/v1/admin/bootstrap", map[string]any{"email": email, "password": password, "organization": "test"})
		i.admin = text(i.t, i.call("POST", "/v3/auth/login", map[string]any{"email": email, "password": password}), "accessToken")
		orgs, _ := i.call("GET", "/v1/organization", nil)["organizations"].([]any)
		if len(orgs) == 0 {
			i.t.Fatal("infisical: the administrator has no organization")
		}
		first, _ := orgs[0].(map[string]any)
		org := text(i.t, first, "id")
		infisicalAdmin.token = text(i.t, i.call("POST", "/v3/auth/select-organization", map[string]any{"organizationId": org}), "token")
		infisicalAdmin.org = org
	}
	i.admin, i.org = infisicalAdmin.token, infisicalAdmin.org
}

func (i *Infisical) send(method, path string, body any) (int, []byte) {
	i.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, i.Addr+"/api"+path, rd)
	if err != nil {
		i.t.Fatal(err)
	}
	req.Header.Set("User-Agent", "brokoli-test")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if i.admin != "" {
		req.Header.Set("Authorization", "Bearer "+i.admin)
	}
	resp, err := netguard.Policy{AllowLoopback: true}.Client(time.Minute).Do(req)
	if err != nil {
		i.t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		i.t.Fatal(err)
	}
	return resp.StatusCode, b
}

func (i *Infisical) call(method, path string, body any) map[string]any {
	i.t.Helper()
	status, b := i.send(method, path, body)
	if status != http.StatusOK {
		i.t.Fatalf("infisical: %s %s: status %d: %s", method, path, status, b)
	}
	out := map[string]any{}
	if err := json.Unmarshal(b, &out); err != nil {
		i.t.Fatalf("infisical: %s %s: %v", method, path, err)
	}
	return out
}

// text follows keys into a decoded response and returns the text there.
func text(t *testing.T, m map[string]any, keys ...string) string {
	t.Helper()
	var v any = m
	for _, k := range keys {
		next, _ := v.(map[string]any)
		v = next[k]
	}
	s, _ := v.(string)
	if s == "" {
		t.Fatalf("infisical: the response has no %s", strings.Join(keys, "."))
	}
	return s
}
