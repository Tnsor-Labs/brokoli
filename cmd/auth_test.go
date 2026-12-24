package cmd

import (
	"testing"

	"github.com/spf13/cobra"
)

// The token that login stored is for the server it stored, and a server given
// on the command line is the one that is used.
func TestResolveAuth(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := saveConfig(&cliConfig{Server: "https://brokoli.example.com", Token: "stored"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args          []string
		server, token string
	}{
		{nil, "https://brokoli.example.com", "stored"},
		{[]string{"--server", "https://brokoli.example.com/"}, "https://brokoli.example.com", "stored"},
		{[]string{"--server", "http://localhost:8080"}, "http://localhost:8080", ""},
		{[]string{"--server", "https://other.example.com"}, "https://other.example.com", ""},
		{[]string{"--server", "https://other.example.com", "--api-key", "given"}, "https://other.example.com", "given"},
		{[]string{"--api-key", "given"}, "https://brokoli.example.com", "given"},
	} {
		cmd := &cobra.Command{}
		cmd.Flags().String("server", "http://localhost:8080", "")
		cmd.Flags().String("api-key", "", "")
		if err := cmd.ParseFlags(c.args); err != nil {
			t.Fatal(err)
		}
		if server, token := resolveAuth(cmd); server != c.server || token != c.token {
			t.Errorf("%q: %s with token %q, want %s with %q", c.args, server, token, c.server, c.token)
		}
	}
}
