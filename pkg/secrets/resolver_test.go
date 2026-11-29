package secrets

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/crypto"
)

func TestEnvResolver(t *testing.T) {
	os.Setenv("TEST_SECRET_123", "hunter2")
	defer os.Unsetenv("TEST_SECRET_123")
	// env:// is deny-by-default now: it used to resolve any variable of
	// the server process, including the ones holding its signing secret
	// and encryption key. An operator lists what a connection may read.
	t.Setenv(EnvRefAllowEnv, "TEST_SECRET_123")

	r := EnvResolver{}
	val, err := r.Resolve(context.Background(), Scope{}, "env://TEST_SECRET_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != "hunter2" {
		t.Fatalf("expected 'hunter2', got %q", val)
	}
}

func TestEnvResolver_Missing(t *testing.T) {
	r := EnvResolver{}
	_, err := r.Resolve(context.Background(), Scope{}, "env://NONEXISTENT_VAR_XYZ_999")
	if err == nil {
		t.Fatal("expected error for missing var")
	}
}

func TestEncryptedResolver(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	cr := &crypto.Config{Key: key}

	ciphertext, err := cr.Encrypt("my-password")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	r := NewEncryptedResolver(cr)

	// With scheme prefix
	val, err := r.Resolve(context.Background(), Scope{}, "encrypted://"+ciphertext)
	if err != nil {
		t.Fatalf("resolve with scheme: %v", err)
	}
	if val != "my-password" {
		t.Fatalf("expected 'my-password', got %q", val)
	}

	// Without scheme prefix (legacy fallback)
	val, err = r.Resolve(context.Background(), Scope{}, ciphertext)
	if err != nil {
		t.Fatalf("resolve legacy: %v", err)
	}
	if val != "my-password" {
		t.Fatalf("expected 'my-password', got %q", val)
	}
}

func TestChain_DispatchesByScheme(t *testing.T) {
	// env:// is deny-by-default; the variable this exercises is opted in.
	t.Setenv(EnvRefAllowEnv, "CHAIN_TEST_PW")
	os.Setenv("CHAIN_TEST_PW", "secret123")
	defer os.Unsetenv("CHAIN_TEST_PW")

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 10)
	}
	cr := &crypto.Config{Key: key}
	enc := NewEncryptedResolver(cr)

	chain := NewChain(enc, EnvResolver{}, enc)

	// env:// ref
	val, err := chain.Resolve(context.Background(), "env://CHAIN_TEST_PW")
	if err != nil {
		t.Fatalf("env resolve: %v", err)
	}
	if val != "secret123" {
		t.Fatalf("expected 'secret123', got %q", val)
	}

	// encrypted:// ref
	ct, _ := cr.Encrypt("enc-value")
	val, err = chain.Resolve(context.Background(), "encrypted://"+ct)
	if err != nil {
		t.Fatalf("encrypted resolve: %v", err)
	}
	if val != "enc-value" {
		t.Fatalf("expected 'enc-value', got %q", val)
	}

	// Legacy bare ciphertext (no scheme) — should hit fallback
	ct2, _ := cr.Encrypt("legacy-pw")
	val, err = chain.Resolve(context.Background(), ct2)
	if err != nil {
		t.Fatalf("fallback resolve: %v", err)
	}
	if val != "legacy-pw" {
		t.Fatalf("expected 'legacy-pw', got %q", val)
	}
}

func TestChain_UnsupportedScheme(t *testing.T) {
	chain := NewChain(nil, EnvResolver{})
	_, err := chain.Resolve(context.Background(), "vault://secret/path#key")
	if err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
}

func TestChain_EmptyRef(t *testing.T) {
	chain := NewChain(nil)
	val, err := chain.Resolve(context.Background(), "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val != "" {
		t.Fatalf("expected empty, got %q", val)
	}
}

func TestK8sResolver_NamespaceIsolation(t *testing.T) {
	r := NewK8sResolver()
	r.AllowedNamespaces = map[string]bool{"brokoli": true}

	_, err := r.Resolve(context.Background(), Scope{}, "k8s://kube-system/admin-secret/token")
	if err == nil {
		t.Fatal("expected error for disallowed namespace")
	}
	if !strings.Contains(err.Error(), "not in allowed list") {
		t.Fatalf("expected namespace error, got: %v", err)
	}
}

func TestK8sResolver_InvalidChars(t *testing.T) {
	r := NewK8sResolver()

	_, err := r.Resolve(context.Background(), Scope{}, "k8s://ns/secret/key; echo pwned")
	if err == nil {
		t.Fatal("expected error for invalid characters")
	}
}

// TestK8sResolver_RejectsLeadingHyphen pins the fix for ADR-022 finding
// #8: secretName reaches kubectl as a bare positional argument, so a ref
// whose secret name starts with '-' (a value k8sNameRE's charset alone
// permits) could be parsed as a kubectl flag instead of a resource name
// -- e.g. "--all-namespaces" is a valid, argument-free kubectl flag that
// matches the charset and would bypass AllowedNamespaces entirely. Every
// component must be rejected up front if it starts with '-', which also
// matches how real Kubernetes object names are constrained (RFC 1123:
// never a leading hyphen).
func TestK8sResolver_RejectsLeadingHyphen(t *testing.T) {
	r := NewK8sResolver()
	r.AllowedNamespaces = map[string]bool{"brokoli": true, "--all-namespaces": true}

	cases := []string{
		"k8s://brokoli/--all-namespaces/key",
		"k8s://--all-namespaces/secret/key",
		"k8s://brokoli/secret/-key",
	}
	for _, ref := range cases {
		_, err := r.Resolve(context.Background(), Scope{}, ref)
		if err == nil {
			t.Fatalf("Resolve(%q): expected error for leading-hyphen component, got nil", ref)
		}
		if !strings.Contains(err.Error(), "must not start with") {
			t.Fatalf("Resolve(%q): error = %v, want it to explain the leading-hyphen rejection", ref, err)
		}
	}
}

func TestVaultResolver_PathTraversal(t *testing.T) {
	v := &VaultResolver{
		addr:   "http://localhost:8200",
		token:  "test",
		client: &http.Client{Timeout: time.Second},
	}
	_, err := v.Resolve(context.Background(), Scope{}, "vault://../../sys/policy#data")
	if err == nil {
		t.Fatal("expected error for path traversal")
	}
	if !strings.Contains(err.Error(), "traversal") {
		t.Fatalf("expected traversal error, got: %v", err)
	}
}

func TestParseRef(t *testing.T) {
	tests := []struct {
		input  string
		scheme string
		body   string
		ok     bool
	}{
		{"env://MY_VAR", "env", "MY_VAR", true},
		{"vault://secret/data/prod#password", "vault", "secret/data/prod#password", true},
		{"k8s://brokoli/db-creds/password", "k8s", "brokoli/db-creds/password", true},
		{"encrypted://abc123==", "encrypted", "abc123==", true},
		{"bare-ciphertext-no-scheme", "", "bare-ciphertext-no-scheme", false},
		{"://missing-scheme", "", "://missing-scheme", false},
	}
	for _, tt := range tests {
		scheme, body, ok := parseRef(tt.input)
		if scheme != tt.scheme || body != tt.body || ok != tt.ok {
			t.Errorf("parseRef(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tt.input, scheme, body, ok, tt.scheme, tt.body, tt.ok)
		}
	}
}

type scopeRecorder struct{ got Scope }

func (*scopeRecorder) Scheme() string { return "rec" }
func (s *scopeRecorder) Resolve(_ context.Context, scope Scope, _ string) (string, error) {
	s.got = scope
	return "v", nil
}

// The chain hands each backend the scope it was asked for, and the
// unscoped form resolves with none (ADR-041 section 5).
func TestChainPassesTheScopeToTheBackend(t *testing.T) {
	rec := &scopeRecorder{}
	chain := NewChain(nil, rec)
	want := Scope{WorkspaceID: "ws-1", RunID: "run-1", NodeID: "node-1"}
	if _, err := chain.ResolveIn(context.Background(), want, "rec://x"); err != nil {
		t.Fatal(err)
	}
	if rec.got != want {
		t.Fatalf("backend got %+v, want %+v", rec.got, want)
	}
	if _, err := chain.Resolve(context.Background(), "rec://x"); err != nil {
		t.Fatal(err)
	}
	if rec.got != (Scope{}) {
		t.Fatalf("unscoped Resolve passed %+v, want the zero scope", rec.got)
	}
}

// memDataKeyStore is a tiny in-memory crypto.DataKeyStore for wiring a
// DEKManager in these tests.
type memDataKeyStore struct {
	rows map[uint32]crypto.DataKey
	next uint32
}

func newMemDataKeyStore() *memDataKeyStore {
	return &memDataKeyStore{rows: map[uint32]crypto.DataKey{}}
}

func (m *memDataKeyStore) ActiveDataKey(_ context.Context, tenant string) (crypto.DataKey, bool, error) {
	for _, dk := range m.rows {
		if dk.Tenant == tenant && dk.State == crypto.DataKeyActive {
			return dk, true, nil
		}
	}
	return crypto.DataKey{}, false, nil
}

func (m *memDataKeyStore) DataKeyByID(_ context.Context, id uint32) (crypto.DataKey, error) {
	dk, ok := m.rows[id]
	if !ok {
		return crypto.DataKey{}, errNoKey
	}
	return dk, nil
}

func (m *memDataKeyStore) InsertDataKey(_ context.Context, dk crypto.DataKey) (uint32, error) {
	m.next++
	dk.ID = m.next
	m.rows[m.next] = dk
	return m.next, nil
}

var errNoKey = fmtError("data key not found")

type fmtError string

func (e fmtError) Error() string { return string(e) }

// TestEncryptedResolverIsScopeBound proves the decrypt choke point passes the
// scope's workspace to the tenant binder: a blob sealed for one workspace's
// tenant resolves for that workspace and fails for another.
func TestEncryptedResolverIsScopeBound(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 3)
	}
	kek, err := crypto.NewSoftwareKeyProvider(key)
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	cr := &crypto.Config{Key: key}
	cr.UseDEKManager(crypto.NewDEKManager(newMemDataKeyStore(), kek))
	// Workspace -> org tenant + binding, the enterprise shape.
	cr.UseTenantBinder(func(_ context.Context, workspaceID string) (string, []byte, error) {
		org := map[string]string{"wsA": "orgA", "wsB": "orgB"}[workspaceID]
		if org == "" {
			org = crypto.DefaultTenant
		}
		return org, []byte(org), nil
	})

	// Seal a value for workspace A's tenant.
	blob, err := cr.EncryptInScope(context.Background(), "wsA", "token-A")
	if err != nil {
		t.Fatalf("encrypt in scope: %v", err)
	}
	r := NewEncryptedResolver(cr)

	// Resolving in workspace A's scope recovers it.
	got, err := r.Resolve(context.Background(), Scope{WorkspaceID: "wsA"}, "encrypted://"+blob)
	if err != nil || got != "token-A" {
		t.Fatalf("resolve in scope A: got %q err %v", got, err)
	}
	// Resolving in workspace B's scope must fail: the binding does not match.
	if _, err := r.Resolve(context.Background(), Scope{WorkspaceID: "wsB"}, "encrypted://"+blob); err == nil {
		t.Fatalf("a blob sealed for org A resolved in org B's scope")
	}
}
