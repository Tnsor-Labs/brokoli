//go:build !windows

package plugins

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A plugin is third-party code: it sees what it needs to run and what the
// operator lists, never the server's own keys.
func TestThePluginEnvironment(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
printf '{"type":"record","data":{"proxy":"%s","listed":"%s","other":"%s","key":"%s","jwt":"%s","path":"%s"}}\n' \
  "$HTTPS_PROXY" "$PARTNER_REGION" "$AWS_SECRET_ACCESS_KEY" "$BROKOLI_ENCRYPTION_KEY" "$BROKOLI_JWT_SECRET" "${PATH:+set}"
`
	manifest, err := os.ReadFile(filepath.Join("testdata", "slow-plugin", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{"manifest.json": manifest, "bin": []byte(script)} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	man, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	t.Setenv("PARTNER_REGION", "eu")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws")
	t.Setenv("BROKOLI_ENCRYPTION_KEY", "key")
	t.Setenv("BROKOLI_JWT_SECRET", "jwt")

	for _, tt := range []struct{ name, pass, listed, other string }{
		{name: "nothing listed"},
		{name: "one listed", pass: "PARTNER_REGION, BROKOLI_ENCRYPTION_KEY", listed: "eu"},
		{name: "all", pass: "*", listed: "eu", other: "aws"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("BROKOLI_PLUGIN_PASS_ENV", tt.pass)
			res, err := NewRunner(man, 10*time.Second).Read(context.Background(), Config{}, "s", nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Records) != 1 {
				t.Fatalf("%d records, want 1", len(res.Records))
			}
			want := map[string]any{"proxy": "http://proxy:3128", "listed": tt.listed, "other": tt.other, "key": "", "jwt": "", "path": "set"}
			for name, value := range want {
				if got := res.Records[0][name]; got != value {
					t.Errorf("%s = %q, want %q", name, got, value)
				}
			}
		})
	}
}
