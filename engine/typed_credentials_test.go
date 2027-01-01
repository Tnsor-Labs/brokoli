package engine

import (
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

func TestACredentialInASettingIsNamed(t *testing.T) {
	const value = "s3cr3t-Value"
	for _, tc := range []struct {
		name   string
		config map[string]any
		want   string // the setting, "" when there is nothing to say
	}{
		{"a password", map[string]any{"auth_password": value}, "auth_password"},
		{"camel case", map[string]any{"clientSecret": value}, "clientSecret"},
		{"a header", map[string]any{"headers": map[string]any{"Authorization": "Bearer " + value}}, "headers.Authorization"},
		{"a header with dashes", map[string]any{"headers": map[string]any{"X-Api-Key": value}}, "headers.X-Api-Key"},
		{"a parameter", map[string]any{"params": map[string]any{"api_key": value}}, "params.api_key"},
		{"an environment value", map[string]any{"env": map[string]any{"DB_PASSWORD": value}}, "env.DB_PASSWORD"},
		{"an address", map[string]any{"uri": "postgres://loader:" + value + "@db/sales"}, "uri"},
		{"an address in a script", map[string]any{"script": "connect('postgres://loader:" + value + "@db/sales')"}, "script"},

		{"a variable", map[string]any{"auth_password": "${var.pw}"}, ""},
		{"a header with a variable", map[string]any{"headers": map[string]any{"Authorization": "Bearer ${var.token}"}}, ""},
		{"an address with a variable", map[string]any{"uri": "postgres://loader:${var.pw}@db/sales"}, ""},
		{"the address of a secret", map[string]any{"auth_password": "vault://warehouse#pw"}, ""},
		{"nothing typed", map[string]any{"auth_password": " "}, ""},
		{"an address without a password", map[string]any{"url": "https://api.example.com:8080/a@b"}, ""},
		{"a script that builds an address", map[string]any{"script": "f'postgres://{user}:{pw}@{host}/db'"}, ""},
		{"a script with a format", map[string]any{"script": "'postgres://%s:%s@%s/db'"}, ""},
		{"a number of tokens", map[string]any{"max_tokens": "400", "token_column": "user_token", "tokens": 5.0}, ""},
		{"columns with such names", map[string]any{"mapping": map[string]any{"password": "password_hash"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := models.Node{ID: "n", Name: "Load", Config: tc.config}
			for where, got := range map[string][]string{
				"the step":     credentialWarnings(step),
				"a group":      credentialWarnings(models.Node{ID: "g", Name: "Group", Nodes: []models.Node{step}}),
				"the pipeline": CredentialWarnings(&models.Pipeline{Nodes: []models.Node{step}}),
			} {
				text := strings.Join(got, "\n")
				if tc.want == "" {
					if len(got) != 0 {
						t.Errorf("%s: %q, want nothing", where, got)
					}
					continue
				}
				if len(got) != 1 || !strings.Contains(text, "'"+tc.want+"'") {
					t.Errorf("%s: %q, want one about %s", where, got, tc.want)
				}
				if strings.Contains(text, value) {
					t.Errorf("%s shows the credential: %q", where, text)
				}
				if where != "the step" && !strings.Contains(text, `Node "Load"`) {
					t.Errorf("%s does not name the step: %q", where, text)
				}
			}
		})
	}
}
