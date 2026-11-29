package cmd

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/store"
)

// TestReencryptHookRuns proves runReencrypt invokes an installed enterprise
// hook: BeforeSweep (to install per-tenant selection) before the sweep, and
// ExtraTables after, merging its stats into the report.
func TestReencryptHookRuns(t *testing.T) {
	db := filepath.Join(t.TempDir(), "re.db")

	// Save and restore the package-level command state the test drives.
	oldDB, oldDry, oldHook := reencryptDB, reencryptDryRun, ReencryptHook
	t.Cleanup(func() { reencryptDB, reencryptDryRun, ReencryptHook = oldDB, oldDry, oldHook })

	reencryptDB = db
	reencryptDryRun = true // read-only

	var beforeCalled, extraCalled bool
	ReencryptHook.BeforeSweep = func(_ context.Context, s store.Store, cfg *crypto.Config) error {
		beforeCalled = true
		if s == nil || cfg == nil {
			t.Fatalf("BeforeSweep got nil store/cfg")
		}
		return nil
	}
	ReencryptHook.ExtraTables = func(_ context.Context, _ store.Store, _ *crypto.Config, dryRun bool) (map[string]*store.ReencryptStats, error) {
		extraCalled = true
		if !dryRun {
			t.Fatalf("ExtraTables should see dryRun=true")
		}
		return map[string]*store.ReencryptStats{"ee_table.token": {Rewritten: 3}}, nil
	}

	if err := runReencrypt(nil, nil); err != nil {
		t.Fatalf("runReencrypt: %v", err)
	}
	if !beforeCalled {
		t.Fatalf("BeforeSweep hook was not called")
	}
	if !extraCalled {
		t.Fatalf("ExtraTables hook was not called")
	}
}
