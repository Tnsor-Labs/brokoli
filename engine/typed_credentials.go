package engine

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// credentialNames end the name of a setting, header or parameter that is a
// credential. It is a shorter list than those that hide values from logs and
// answers (credentialKey, pkg/mcpserver), on purpose: hiding too much is safe,
// and a warning about "max_tokens" or "token_column" teaches people to ignore
// warnings.
var credentialNames = []string{
	"password", "passwd", "passphrase", "secret", "secret_key", "secret_access_key", "token", "api_key", "apikey",
	"authorization", "private_key", "credentials", "cookie",
}

// credentialMaps are the settings whose entries have names of their own.
var credentialMaps = []string{"headers", "params", "env", "vars"}

// urlPassword is a password in an address, unless it starts as a reference
// (${var.x}), a placeholder of a script ({password}, %s, <password>) or a
// mask does.
var urlPassword = regexp.MustCompile(`://[^/\s:@"']*:[^/\s@"'${%<*][^/\s@"']*@`)

// credentialWarnings names the settings of n, and of the steps in it, that
// have a credential written into them. Everybody who can open the pipeline
// reads it there, and it stays in the pipeline's old versions and its
// repository.
func credentialWarnings(n models.Node) []string {
	var found []string
	for _, key := range slices.Sorted(maps.Keys(n.Config)) {
		switch v := n.Config[key].(type) {
		case string:
			if namesCredential(key) && isLiteral(v) || urlPassword.MatchString(v) {
				found = append(found, key)
			}
		case map[string]any:
			if !slices.Contains(credentialMaps, key) {
				continue
			}
			for _, name := range slices.Sorted(maps.Keys(v)) {
				if s, ok := v[name].(string); ok && (namesCredential(name) && isLiteral(s) || urlPassword.MatchString(s)) {
					found = append(found, key+"."+name)
				}
			}
		}
	}
	var texts []string
	for _, setting := range found {
		texts = append(texts, fmt.Sprintf("'%s' has a credential written into it, and everybody who can open the pipeline can read it. "+
			"Keep it in a connection, or in a secret variable and write ${var.NAME} here", setting))
	}
	for _, step := range n.Nodes {
		for _, text := range credentialWarnings(step) {
			texts = append(texts, fmt.Sprintf("Node %q: %s", step.Name, text))
		}
	}
	return texts
}

// CredentialWarnings is what credentialWarnings finds in the whole pipeline,
// each text with the node it is about.
func CredentialWarnings(p *models.Pipeline) []string {
	var texts []string
	for _, n := range p.Nodes {
		for _, text := range credentialWarnings(n) {
			texts = append(texts, fmt.Sprintf("Node %q (%s): %s", n.Name, n.ID, text))
		}
	}
	return texts
}

func namesCredential(name string) bool {
	name = strings.ReplaceAll(strings.ToLower(name), "-", "_")
	return slices.ContainsFunc(credentialNames, func(end string) bool { return strings.HasSuffix(name, end) })
}

// isLiteral reports whether v is the value itself, and not ${var.x} or the
// address of a secret (vault://...).
func isLiteral(v string) bool {
	return strings.TrimSpace(v) != "" && !strings.Contains(v, "${") && !strings.Contains(v, "://")
}
