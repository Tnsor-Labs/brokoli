//go:build !windows

package plugins

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scriptPlugin is a plugin that is this shell script.
func scriptPlugin(t *testing.T, script string) *Manifest {
	t.Helper()
	dir := t.TempDir()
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
	return man
}

// A plugin that does not read its settings answers with its exit status. One
// that ends before it has read the records it was to write has failed. The
// settings here are more than a pipe holds, so writing them always breaks.
func TestAPluginThatDoesNotReadItsInput(t *testing.T) {
	large := Config{"text": strings.Repeat("x", 1<<20)}
	const answer = `printf '{"type":"record","data":{"n":1}}\n'`

	res, err := NewRunner(scriptPlugin(t, "#!/bin/sh\n"+answer+"\n"), 10*time.Second).Read(context.Background(), large, "s", nil)
	if err != nil || len(res.Records) != 1 {
		t.Errorf("it answered and exited with 0: %v", err)
	}
	_, err = NewRunner(scriptPlugin(t, "#!/bin/sh\nexit 3\n"), 10*time.Second).Read(context.Background(), large, "s", nil)
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("it exited with 3: %v", err)
	}
	_, err = NewRunner(scriptPlugin(t, "#!/bin/sh\n"+answer+"\n"), 10*time.Second).
		Run(context.Background(), CmdWrite, []byte(`{"text":"`+strings.Repeat("x", 1<<20)+`"}`), strings.NewReader("{}\n"))
	if err == nil {
		t.Errorf("it did not read the records, and that went unnoticed")
	}
}

// A plugin is third-party code: it sees what it needs to run and what the
// operator lists, never the server's own keys.
func TestThePluginEnvironment(t *testing.T) {
	script := `#!/bin/sh
printf '{"type":"record","data":{"proxy":"%s","listed":"%s","other":"%s","key":"%s","jwt":"%s","path":"%s"}}\n' \
  "$HTTPS_PROXY" "$PARTNER_REGION" "$AWS_SECRET_ACCESS_KEY" "$BROKOLI_ENCRYPTION_KEY" "$BROKOLI_JWT_SECRET" "${PATH:+set}"
`
	man := scriptPlugin(t, script)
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
