package crypto

import (
	"context"
	"testing"
)

// orgBinder maps a workspace id to a tenant and binding, the shape an
// enterprise build installs. Here "ws-"+org -> org, binding = org bytes.
func orgBinder(workspaceToOrg map[string]string) TenantBinder {
	return func(_ context.Context, scopeKey string) (string, []byte, error) {
		org := workspaceToOrg[scopeKey]
		if org == "" {
			// Unmapped falls back to the default tenant with no binding, the
			// shape the enterprise binder uses for a workspace with no org.
			return DefaultTenant, nil, nil
		}
		return org, []byte(org), nil
	}
}

func TestEncryptScopedCrossTenantFailsClosed(t *testing.T) {
	cfg, _ := newEnvelopeConfig(t)
	ctx := context.Background()

	enc, err := cfg.EncryptScoped(ctx, "orgA", []byte("orgA"), "secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	// Same binding round-trips.
	got, err := cfg.DecryptScoped(ctx, []byte("orgA"), enc)
	if err != nil || got != "secret" {
		t.Fatalf("same-binding decrypt: got %q err %v", got, err)
	}
	// A different binding must fail closed, not return another tenant's value.
	if _, err := cfg.DecryptScoped(ctx, []byte("orgB"), enc); err == nil {
		t.Fatalf("decrypt with a different binding succeeded")
	}
	// No binding (the core default path) must also fail on a bound blob.
	if _, err := cfg.DecryptScoped(ctx, nil, enc); err == nil {
		t.Fatalf("decrypt with no binding succeeded on a bound blob")
	}
}

// A value sealed before tenant binding existed (default tenant, no binding)
// must stay readable by a reader that now resolves a non-nil org binding, so
// an upgrade that turns the binder on does not strand existing secrets. The
// fallback accepts only a default-tenant blob: a blob bound to another org is
// still refused, so isolation is unchanged.
func TestDecryptInScopeFallsBackToDefaultTenant(t *testing.T) {
	cfg, _ := newEnvelopeConfig(t)
	ctx := context.Background()

	// Sealed under the default tenant (no binder installed yet).
	enc, err := cfg.EncryptInScope(ctx, "ws1", "legacy-secret")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	// The upgrade: a binder now maps ws1 -> orgA (a non-nil binding).
	cfg.UseTenantBinder(orgBinder(map[string]string{"ws1": "orgA", "ws2": "orgB"}))

	// The now-bound reader still reads the default-tenant blob, via fallback.
	if got, err := cfg.DecryptInScope(ctx, "ws1", enc); err != nil || got != "legacy-secret" {
		t.Fatalf("fallback read of default-tenant blob: got %q err %v", got, err)
	}

	// The fallback must not weaken isolation: a blob bound to orgB is not
	// readable under ws1's (orgA) scope, since the fallback only retries the
	// default tenant, not another org's binding.
	encB, err := cfg.EncryptInScope(ctx, "ws2", "b-secret")
	if err != nil {
		t.Fatalf("seal b: %v", err)
	}
	if _, err := cfg.DecryptInScope(ctx, "ws1", encB); err == nil {
		t.Fatalf("fallback let ws1 read orgB's bound blob")
	}
}

func TestEncryptInScopeUsesBinder(t *testing.T) {
	cfg, st := newEnvelopeConfig(t)
	cfg.UseTenantBinder(orgBinder(map[string]string{"ws1": "orgA", "ws2": "orgB"}))
	ctx := context.Background()

	encA, err := cfg.EncryptInScope(ctx, "ws1", "a-secret")
	if err != nil {
		t.Fatalf("encrypt ws1: %v", err)
	}
	encB, err := cfg.EncryptInScope(ctx, "ws2", "b-secret")
	if err != nil {
		t.Fatalf("encrypt ws2: %v", err)
	}

	// Each workspace's blob round-trips in its own scope.
	if got, err := cfg.DecryptInScope(ctx, "ws1", encA); err != nil || got != "a-secret" {
		t.Fatalf("ws1 round trip: got %q err %v", got, err)
	}
	if got, err := cfg.DecryptInScope(ctx, "ws2", encB); err != nil || got != "b-secret" {
		t.Fatalf("ws2 round trip: got %q err %v", got, err)
	}

	// A blob from org A must not decrypt in org B's scope (binding = org id).
	if _, err := cfg.DecryptInScope(ctx, "ws2", encA); err == nil {
		t.Fatalf("org A blob decrypted under org B's scope")
	}

	// Two orgs means two active data keys were provisioned.
	if _, _, err := st.ActiveDataKey(ctx, "orgA"); err != nil {
		t.Fatalf("orgA active key: %v", err)
	}
	if _, _, err := st.ActiveDataKey(ctx, "orgB"); err != nil {
		t.Fatalf("orgB active key: %v", err)
	}
}

func TestNoBinderIsDefaultTenant(t *testing.T) {
	cfg, st := newEnvelopeConfig(t) // no binder installed
	ctx := context.Background()

	enc, err := cfg.EncryptInScope(ctx, "any-workspace", "secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	// Round-trips regardless of scope key, and uses the default tenant.
	if got, err := cfg.DecryptInScope(ctx, "another-workspace", enc); err != nil || got != "secret" {
		t.Fatalf("default-tenant round trip: got %q err %v", got, err)
	}
	// Equivalent to plain Decrypt (no binding), proving no binding was applied.
	if got, err := cfg.Decrypt(enc); err != nil || got != "secret" {
		t.Fatalf("plain Decrypt of an unscoped blob: got %q err %v", got, err)
	}
	if _, ok, _ := st.ActiveDataKey(ctx, DefaultTenant); !ok {
		t.Fatalf("default tenant key not provisioned")
	}
}

func TestBinderErrorPropagates(t *testing.T) {
	cfg, _ := newEnvelopeConfig(t)
	boom := context.Canceled
	cfg.UseTenantBinder(func(_ context.Context, _ string) (string, []byte, error) {
		return "", nil, boom
	})
	if _, err := cfg.EncryptInScope(context.Background(), "ws", "x"); err == nil {
		t.Fatalf("binder error did not propagate through EncryptInScope")
	}
	if _, err := cfg.DecryptInScope(context.Background(), "ws", "QlJLMQ=="); err == nil {
		t.Fatalf("binder error did not propagate through DecryptInScope")
	}
}

func TestLegacyConfigIgnoresScope(t *testing.T) {
	// Without a DEK manager, scoped calls fall back to the legacy format and
	// ignore tenant/binding, so a core-only deployment is unchanged.
	key := randKey(t)
	cfg := &Config{Key: key}
	enc, err := cfg.EncryptScoped(context.Background(), "orgA", []byte("orgA"), "secret")
	if err != nil {
		t.Fatalf("legacy encrypt: %v", err)
	}
	if IsEnvelope(enc) {
		t.Fatalf("legacy config produced an envelope blob")
	}
	// Binding is ignored on the legacy path, so any binding decrypts it.
	if got, err := cfg.DecryptScoped(context.Background(), []byte("whatever"), enc); err != nil || got != "secret" {
		t.Fatalf("legacy decrypt: got %q err %v", got, err)
	}
}

func TestBlobTenantAndTenantForScope(t *testing.T) {
	cfg, _ := newEnvelopeConfig(t)
	cfg.UseTenantBinder(orgBinder(map[string]string{"ws1": "orgA"}))
	ctx := context.Background()

	// TenantForScope reflects the binder.
	if tn, b, err := cfg.TenantForScope(ctx, "ws1"); err != nil || tn != "orgA" || string(b) != "orgA" {
		t.Fatalf("TenantForScope(ws1) = (%q,%q,%v), want orgA", tn, b, err)
	}
	if tn, b, err := cfg.TenantForScope(ctx, "unmapped"); err != nil || tn != DefaultTenant || b != nil {
		t.Fatalf("TenantForScope(unmapped) = (%q,%v,%v), want default/nil", tn, b, err)
	}

	// BlobTenant reports the tenant an envelope blob is sealed under.
	blob, err := cfg.EncryptInScope(ctx, "ws1", "secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	tenant, isEnv, err := cfg.BlobTenant(ctx, blob)
	if err != nil || !isEnv || tenant != "orgA" {
		t.Fatalf("BlobTenant(orgA blob) = (%q,%v,%v), want orgA/true", tenant, isEnv, err)
	}

	// A legacy blob is reported as not-envelope (tenants predate it).
	legacy := &Config{Key: cfg.Key}
	leg, err := legacy.Encrypt("old")
	if err != nil {
		t.Fatalf("legacy encrypt: %v", err)
	}
	if tenant, isEnv, err := cfg.BlobTenant(ctx, leg); err != nil || isEnv || tenant != "" {
		t.Fatalf("BlobTenant(legacy) = (%q,%v,%v), want empty/false", tenant, isEnv, err)
	}
}
