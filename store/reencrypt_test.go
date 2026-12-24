package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/models"
)

// envelopeStore opens a SQLite store and returns it with a Config in envelope
// mode over its data_keys table, plus a legacy Config (no DEK manager) that
// writes the old bare format, so a test can seed legacy blobs and then sweep.
func envelopeStore(t *testing.T) (*SQLiteStore, *crypto.Config, *crypto.Config) {
	t.Helper()
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "re.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i*7 + 1)
	}
	kek, err := crypto.NewSoftwareKeyProvider(key)
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	mgr := crypto.NewDEKManager(s, kek)
	if err := mgr.EnsureDefault(context.Background()); err != nil {
		t.Fatalf("ensure default: %v", err)
	}
	env := &crypto.Config{Key: key}
	env.UseDEKManager(mgr)
	legacy := &crypto.Config{Key: key}
	return s, env, legacy
}

func legacyBlob(t *testing.T, legacy *crypto.Config, plain string) string {
	t.Helper()
	blob, err := legacy.Encrypt(plain)
	if err != nil {
		t.Fatalf("legacy encrypt: %v", err)
	}
	if crypto.IsEnvelope(blob) {
		t.Fatalf("legacy config produced an envelope blob")
	}
	return blob
}

func TestReencryptSweepRewritesLegacyAndPreservesPlaintext(t *testing.T) {
	s, env, legacy := envelopeStore(t)
	ctx := context.Background()
	db := s.RawDB().(*sql.DB)

	// A connection: password_enc bare + password_ref encrypted:// (legacy).
	passBlob := legacyBlob(t, legacy, "pg-password")
	extraBlob := legacyBlob(t, legacy, `{"sslmode":"require"}`)
	if err := s.CreateConnection(&models.Connection{
		ID: "c1", ConnID: "c1", Type: models.ConnTypePostgres, WorkspaceID: "default",
		Password: passBlob, PasswordRef: "encrypted://" + passBlob,
		Extra: extraBlob, ExtraRef: "encrypted://" + extraBlob,
	}); err != nil {
		t.Fatalf("create connection: %v", err)
	}

	// A connection whose password is an external ref -- must be left alone.
	if err := s.CreateConnection(&models.Connection{
		ID: "c2", ConnID: "c2", Type: models.ConnTypePostgres, WorkspaceID: "default",
		PasswordRef: "env://PGPASSWORD",
	}); err != nil {
		t.Fatalf("create ref connection: %v", err)
	}

	// Two secret variables with the SAME key in DIFFERENT workspaces: the
	// composite primary key (workspace_id, key) means a bare-key UPDATE would
	// clobber one with the other's ciphertext.
	vA := legacyBlob(t, legacy, "secret-A")
	vB := legacyBlob(t, legacy, "secret-B")
	if err := s.SetVariable(&models.Variable{Key: "token", Value: vA, Type: models.VarTypeSecret, WorkspaceID: "wsA"}); err != nil {
		t.Fatalf("set var A: %v", err)
	}
	if err := s.SetVariable(&models.Variable{Key: "token", Value: vB, Type: models.VarTypeSecret, WorkspaceID: "wsB"}); err != nil {
		t.Fatalf("set var B: %v", err)
	}
	// A non-secret variable with a plaintext value must never be touched.
	if err := s.SetVariable(&models.Variable{Key: "region", Value: "eu-west-1", Type: models.VarTypeString, WorkspaceID: "wsA"}); err != nil {
		t.Fatalf("set plain var: %v", err)
	}

	stats, err := s.ReencryptSecrets(ctx, env, false)
	if err != nil {
		t.Fatalf("reencrypt: %v", err)
	}

	// connections: password_enc, extra_enc, password_ref, extra_ref each
	// rewrote exactly one legacy value (c2's env:// ref is skipped).
	for _, col := range []string{"password_enc", "extra_enc", "password_ref", "extra_ref"} {
		if got := stats["connections."+col].Rewritten; got != 1 {
			t.Fatalf("connections.%s rewrote %d, want 1", col, got)
		}
	}
	if got := stats["connections.password_ref"].Skipped; got != 1 {
		t.Fatalf("env:// ref: skipped=%d, want 1", got)
	}
	if got := stats["variables.value"].Rewritten; got != 2 {
		t.Fatalf("variables.value rewrote %d, want 2", got)
	}

	// Every connection blob is now envelope format and still decrypts.
	assertEnvelopeValue(t, db, env, "SELECT password_enc FROM connections WHERE id='c1'", "", "pg-password")
	assertEnvelopeValue(t, db, env, "SELECT password_ref FROM connections WHERE id='c1'", "encrypted://", "pg-password")
	assertEnvelopeValue(t, db, env, "SELECT extra_ref FROM connections WHERE id='c1'", "encrypted://", `{"sslmode":"require"}`)

	// The external ref is untouched.
	var ref string
	if err := db.QueryRow("SELECT password_ref FROM connections WHERE id='c2'").Scan(&ref); err != nil {
		t.Fatalf("read c2: %v", err)
	}
	if ref != "env://PGPASSWORD" {
		t.Fatalf("env ref changed to %q", ref)
	}

	// Composite-key correctness: each workspace's secret keeps ITS OWN value.
	assertEnvelopeValue(t, db, env, "SELECT value FROM variables WHERE workspace_id='wsA' AND key='token'", "", "secret-A")
	assertEnvelopeValue(t, db, env, "SELECT value FROM variables WHERE workspace_id='wsB' AND key='token'", "", "secret-B")

	// Plaintext non-secret variable untouched.
	var region string
	if err := db.QueryRow("SELECT value FROM variables WHERE workspace_id='wsA' AND key='region'").Scan(&region); err != nil {
		t.Fatalf("read region: %v", err)
	}
	if region != "eu-west-1" {
		t.Fatalf("plaintext var changed to %q", region)
	}
}

func TestReencryptSweepIsIdempotent(t *testing.T) {
	s, env, legacy := envelopeStore(t)
	ctx := context.Background()

	blob := legacyBlob(t, legacy, "p")
	if err := s.CreateConnection(&models.Connection{
		ID: "c1", ConnID: "c1", Type: models.ConnTypePostgres, WorkspaceID: "default",
		Password: blob, PasswordRef: "encrypted://" + blob,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := s.ReencryptSecrets(ctx, env, false); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	stats, err := s.ReencryptSecrets(ctx, env, false)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if got := stats["connections.password_enc"].Rewritten; got != 0 {
		t.Fatalf("second sweep rewrote %d, want 0", got)
	}
	if got := stats["connections.password_enc"].AlreadyNew; got != 1 {
		t.Fatalf("second sweep already=%d, want 1", got)
	}
}

func TestReencryptDryRunWritesNothing(t *testing.T) {
	s, env, legacy := envelopeStore(t)
	ctx := context.Background()
	db := s.RawDB().(*sql.DB)

	blob := legacyBlob(t, legacy, "p")
	if err := s.CreateConnection(&models.Connection{
		ID: "c1", ConnID: "c1", Type: models.ConnTypePostgres, WorkspaceID: "default",
		Password: blob, PasswordRef: "encrypted://" + blob,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	stats, err := s.ReencryptSecrets(ctx, env, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if got := stats["connections.password_enc"].Rewritten; got != 1 {
		t.Fatalf("dry run should report 1 rewrite, got %d", got)
	}
	var stored string
	if err := db.QueryRow("SELECT password_enc FROM connections WHERE id='c1'").Scan(&stored); err != nil {
		t.Fatalf("read: %v", err)
	}
	if stored != blob {
		t.Fatalf("dry run modified the stored value")
	}
}

func TestReencryptLeavesUnreadableValuesAlone(t *testing.T) {
	s, env, _ := envelopeStore(t)
	ctx := context.Background()
	db := s.RawDB().(*sql.DB)

	// A secret variable whose value is valid base64 but not authentic
	// ciphertext: GCM must refuse it, and the sweep must leave it as is.
	garbage := base64.StdEncoding.EncodeToString([]byte("this is not real ciphertext"))
	if err := s.SetVariable(&models.Variable{Key: "bad", Value: garbage, Type: models.VarTypeSecret, WorkspaceID: "w"}); err != nil {
		t.Fatalf("set var: %v", err)
	}

	stats, err := s.ReencryptSecrets(ctx, env, false)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if got := stats["variables.value"].Unreadable; got != 1 {
		t.Fatalf("unreadable=%d, want 1", got)
	}
	if got := stats["variables.value"].Rewritten; got != 0 {
		t.Fatalf("rewrote an unreadable value: %d", got)
	}
	var stored string
	if err := db.QueryRow("SELECT value FROM variables WHERE workspace_id='w' AND key='bad'").Scan(&stored); err != nil {
		t.Fatalf("read: %v", err)
	}
	if stored != garbage {
		t.Fatalf("unreadable value was modified")
	}
}

// A value in the new format is done only if it can be read: its data key may
// be gone, after a restore that left the keys out, say.
func TestReencryptReportsValuesWhoseDataKeyIsMissing(t *testing.T) {
	s, env, _ := envelopeStore(t)
	blob, err := env.Encrypt("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetVariable(&models.Variable{Key: "k", Value: blob, Type: models.VarTypeSecret, WorkspaceID: "w"}); err != nil {
		t.Fatal(err)
	}
	stats, err := s.ReencryptSecrets(t.Context(), env, false)
	if err != nil {
		t.Fatal(err)
	}
	if st := stats["variables.value"]; st.AlreadyNew != 1 || st.Unreadable != 0 {
		t.Fatalf("with its key: %+v", *st)
	}

	// The key that sealed it is lost, and its id belongs to another one.
	if _, err := s.RawDB().(*sql.DB).Exec("DELETE FROM data_keys"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RawDB().(*sql.DB).Exec("DELETE FROM sqlite_sequence WHERE name = 'data_keys'"); err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.NewSoftwareKeyProvider(env.Key)
	if err != nil {
		t.Fatal(err)
	}
	mgr := crypto.NewDEKManager(s, kek)
	if err := mgr.EnsureDefault(t.Context()); err != nil {
		t.Fatal(err)
	}
	other := &crypto.Config{Key: env.Key}
	other.UseDEKManager(mgr)
	stats, err = s.ReencryptSecrets(t.Context(), other, false)
	if err != nil {
		t.Fatal(err)
	}
	if st := stats["variables.value"]; st.AlreadyNew != 0 || st.Unreadable != 1 {
		t.Errorf("without its key: %+v, want it unreadable", *st)
	}
}

func TestReencryptSkipsMissingTable(t *testing.T) {
	// A fresh store has no agent_triggers table (the api package creates it
	// lazily). The sweep must skip it rather than fail.
	s, env, _ := envelopeStore(t)
	stats, err := s.ReencryptSecrets(context.Background(), env, false)
	if err != nil {
		t.Fatalf("sweep with missing agent_triggers: %v", err)
	}
	if _, ok := stats["agent_triggers.secret"]; ok {
		t.Fatalf("missing agent_triggers should contribute no stats")
	}
}

func TestClassifyManaged(t *testing.T) {
	cases := []struct {
		in      string
		cipher  string
		prefix  string
		managed bool
	}{
		{"", "", "", false},
		{"********", "", "", false},
		{"env://FOO", "", "", false},
		{"vault://secret/data/x#k", "", "", false},
		{"k8s://ns/secret/key", "", "", false},
		{"encrypted://QUJD", "QUJD", "encrypted://", true},
		{"QUJDREVG", "QUJDREVG", "", true},
	}
	for _, c := range cases {
		cipher, prefix, managed := classifyManaged(c.in)
		if managed != c.managed || cipher != c.cipher || prefix != c.prefix {
			t.Fatalf("classifyManaged(%q) = (%q,%q,%v), want (%q,%q,%v)",
				c.in, cipher, prefix, managed, c.cipher, c.prefix, c.managed)
		}
	}
}

func assertEnvelopeValue(t *testing.T, db *sql.DB, cfg *crypto.Config, query, wantPrefix, wantPlain string) {
	t.Helper()
	var stored string
	if err := db.QueryRow(query).Scan(&stored); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	cipher, prefix, managed := classifyManaged(stored)
	if !managed {
		t.Fatalf("%s: stored value %q is not managed", query, stored)
	}
	if prefix != wantPrefix {
		t.Fatalf("%s: prefix %q, want %q", query, prefix, wantPrefix)
	}
	if !crypto.IsEnvelope(cipher) {
		t.Fatalf("%s: value is not envelope format after sweep", query)
	}
	got, err := cfg.Decrypt(cipher)
	if err != nil {
		t.Fatalf("%s: decrypt: %v", query, err)
	}
	if got != wantPlain {
		t.Fatalf("%s: decrypted %q, want %q", query, got, wantPlain)
	}
}

// TestReencryptMigratesToPerTenantUnderBinder proves the scope-aware sweep:
// with a workspace->org binder installed, a legacy blob and a default-tenant
// envelope blob are both re-sealed under the row's org, a value already under
// that org is left alone, and a second run is a no-op.
func TestReencryptMigratesToPerTenantUnderBinder(t *testing.T) {
	s, env, legacy := envelopeStore(t)
	ctx := context.Background()
	db := s.RawDB().(*sql.DB)

	// Before installing the binder, env.Encrypt seals under the default tenant.
	defBlob, err := env.Encrypt("conn-pw")
	if err != nil {
		t.Fatalf("default-tenant encrypt: %v", err)
	}
	if !crypto.IsEnvelope(defBlob) {
		t.Fatalf("expected an envelope blob under the default tenant")
	}
	legBlob := legacyBlob(t, legacy, "var-secret")

	// A connection in workspace wsA: password_enc default-envelope, password_ref
	// the encrypted:// form of the same.
	if err := s.CreateConnection(&models.Connection{
		ID: "c1", ConnID: "c1", Type: models.ConnTypePostgres, WorkspaceID: "wsA",
		Password: defBlob, PasswordRef: "encrypted://" + defBlob,
	}); err != nil {
		t.Fatalf("create connection: %v", err)
	}
	// A secret variable in wsA still in the legacy format.
	if err := s.SetVariable(&models.Variable{Key: "k", Value: legBlob, Type: models.VarTypeSecret, WorkspaceID: "wsA"}); err != nil {
		t.Fatalf("set var: %v", err)
	}

	// Install the per-org binder and sweep.
	org := map[string]string{"wsA": "orgA", "wsB": "orgB"}
	env.UseTenantBinder(func(_ context.Context, ws string) (string, []byte, error) {
		o := org[ws]
		if o == "" {
			o = crypto.DefaultTenant
		}
		return o, []byte(o), nil
	})

	stats, err := s.ReencryptSecrets(ctx, env, false)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if got := stats["connections.password_enc"].Rewritten; got != 1 {
		t.Fatalf("password_enc rewrote %d, want 1", got)
	}
	if got := stats["variables.value"].Rewritten; got != 1 {
		t.Fatalf("variables.value rewrote %d, want 1", got)
	}

	// The connection password is now an envelope blob under orgA and decrypts
	// under orgA's binding, to the original plaintext.
	var encNow string
	if err := db.QueryRow("SELECT password_enc FROM connections WHERE id='c1'").Scan(&encNow); err != nil {
		t.Fatalf("read: %v", err)
	}
	tenant, isEnv, err := env.BlobTenant(ctx, encNow)
	if err != nil || !isEnv || tenant != "orgA" {
		t.Fatalf("password_enc tenant = %q isEnv=%v err=%v, want orgA", tenant, isEnv, err)
	}
	if got, err := env.DecryptScoped(ctx, []byte("orgA"), encNow); err != nil || got != "conn-pw" {
		t.Fatalf("orgA decrypt: got %q err %v", got, err)
	}
	// And it no longer decrypts under the default tenant (binding moved).
	if _, err := env.DecryptScoped(ctx, nil, encNow); err == nil {
		t.Fatalf("migrated blob still decrypts with no binding")
	}

	// The legacy variable migrated straight to orgA too.
	var varNow string
	if err := db.QueryRow("SELECT value FROM variables WHERE workspace_id='wsA' AND key='k'").Scan(&varNow); err != nil {
		t.Fatalf("read var: %v", err)
	}
	if got, err := env.DecryptScoped(ctx, []byte("orgA"), varNow); err != nil || got != "var-secret" {
		t.Fatalf("orgA var decrypt: got %q err %v", got, err)
	}

	// Second run is a no-op: everything is already under orgA.
	stats2, err := s.ReencryptSecrets(ctx, env, false)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if got := stats2["connections.password_enc"].Rewritten; got != 0 {
		t.Fatalf("second run rewrote %d, want 0", got)
	}
	if got := stats2["connections.password_enc"].AlreadyNew; got != 1 {
		t.Fatalf("second run already=%d, want 1", got)
	}
}
