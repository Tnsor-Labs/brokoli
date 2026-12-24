package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultDatabasePath(t *testing.T) {
	t.Setenv("BROKOLI_DB_URL", "postgres://example.invalid/brokoli")
	if got := defaultDatabasePath(); got != "postgres://example.invalid/brokoli" {
		t.Fatalf("defaultDatabasePath() = %q", got)
	}

	t.Setenv("BROKOLI_DB_URL", "")
	if got := defaultDatabasePath(); got != "./brokoli.db" {
		t.Fatalf("defaultDatabasePath() = %q", got)
	}
}

func TestInstanceDispatchEnabled(t *testing.T) {
	t.Setenv("BROKOLI_INSTANCE_DISPATCH", "")
	if instanceDispatchEnabled() {
		t.Fatal("expected instance dispatch to stay off by default")
	}

	t.Setenv("BROKOLI_INSTANCE_DISPATCH", "true")
	if instanceDispatchEnabled() {
		t.Fatal("expected only the exact value \"1\" to enable instance dispatch")
	}

	t.Setenv("BROKOLI_INSTANCE_DISPATCH", "1")
	if !instanceDispatchEnabled() {
		t.Fatal("expected BROKOLI_INSTANCE_DISPATCH=1 to enable instance dispatch")
	}
}

func TestEncryptionKeyPathDoesNotContainDatabaseCredentials(t *testing.T) {
	if got := encryptionKeyPath("postgres://user:secret@db/brokoli"); got != "./brokoli.db.key" {
		t.Fatalf("encryptionKeyPath(Postgres) = %q", got)
	}
	if got := encryptionKeyPath("/data/brokoli.db"); got != "/data/brokoli.db.key" {
		t.Fatalf("encryptionKeyPath(SQLite) = %q", got)
	}
}

func TestSyncPortEnvForSelfReferences_SetsPortWhenNeitherConfigured(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("BROKOLI_SERVER_URL", "")
	syncPortEnvForSelfReferences("", 9091)
	if got := os.Getenv("PORT"); got != "9091" {
		t.Fatalf("PORT = %q, want 9091", got)
	}
}

func TestSyncPortEnvForSelfReferences_DoesNotOverrideExplicitPort(t *testing.T) {
	t.Setenv("PORT", "7000")
	t.Setenv("BROKOLI_SERVER_URL", "")
	syncPortEnvForSelfReferences("", 9091)
	if got := os.Getenv("PORT"); got != "7000" {
		t.Fatalf("PORT = %q, want unchanged 7000", got)
	}
}

func TestSyncPortEnvForSelfReferences_DoesNotOverrideExplicitServerURL(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("BROKOLI_SERVER_URL", "https://brokoli.example.com")
	syncPortEnvForSelfReferences("", 9091)
	if got := os.Getenv("PORT"); got != "" {
		t.Fatalf("PORT = %q, want left unset when BROKOLI_SERVER_URL is already configured", got)
	}
}

func TestPlatformServicesRunOnceInDistributedMode(t *testing.T) {
	for _, mode := range []string{"all", "scheduler"} {
		if !shouldStartPlatformServices(mode) {
			t.Fatalf("platform services disabled in %s mode", mode)
		}
	}
	for _, mode := range []string{"api", "worker"} {
		if shouldStartPlatformServices(mode) {
			t.Fatalf("platform services enabled in %s mode", mode)
		}
	}
}

// #754: serve used to replace a key it could not load with 32 zero bytes
// and start anyway.
func TestLoadEncryptionKeyRefusesToStartWithoutTheKey(t *testing.T) {
	t.Setenv("BROKOLI_ENCRYPTION_KEY", "not-base64!!")
	cfg, err := loadEncryptionKey(filepath.Join(t.TempDir(), "brokoli.db"))
	if err == nil {
		t.Fatalf("an invalid BROKOLI_ENCRYPTION_KEY gave a key: %x", cfg.Key)
	}
	if !strings.Contains(err.Error(), "BROKOLI_ENCRYPTION_KEY") {
		t.Errorf("error = %q, want it to name the setting to fix", err)
	}
}

func TestSyncPortEnvForSelfReferences_NamesAHostThatLoopbackDoesNotReach(t *testing.T) {
	for host, want := range map[string]string{"10.0.0.5": "http://10.0.0.5:9091", "fd00::5": "http://[fd00::5]:9091", "127.0.0.1": "", "0.0.0.0": ""} {
		t.Setenv("PORT", "")
		t.Setenv("BROKOLI_SERVER_URL", "")
		syncPortEnvForSelfReferences(host, 9091)
		if got := os.Getenv("BROKOLI_SERVER_URL"); got != want {
			t.Errorf("host %s: BROKOLI_SERVER_URL = %q, want %q", host, got, want)
		}
	}
}
