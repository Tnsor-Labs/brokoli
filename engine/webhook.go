package engine

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
)

// GenerateWebhookToken creates a secure random token for pipeline webhook triggers.
// The token is prefixed with "whk_" for easy identification.
func GenerateWebhookToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "whk_" + hex.EncodeToString(b), nil
}

// ValidateWebhookToken performs a constant-time comparison of the provided
// token against the stored token, preventing timing attacks.
func ValidateWebhookToken(provided, stored string) bool {
	return subtle.ConstantTimeCompare([]byte(provided), []byte(stored)) == 1
}

// ── Lifecycle Hooks ─────────────────────────────────────────

func (r *Runner) fireHook(hookName string, extra map[string]string) {
	if r.pipe.Hooks == nil {
		return
	}
	hook, ok := r.pipe.Hooks[hookName]
	if !ok || !hook.Enabled || hook.URL == "" {
		return
	}

	payload := map[string]any{
		"event":       hookName,
		"pipeline_id": r.pipe.ID,
		"pipeline":    r.pipe.Name,
		"run_id":      r.run.ID,
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	}
	for k, v := range extra {
		payload[k] = v
	}

	data, _ := json.Marshal(payload)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", hook.URL, strings.NewReader(string(data)))
	if err != nil {
		r.log("", models.LogLevelWarning, "Hook %s: failed to create request: %v", hookName, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	// hook.URL is arbitrary pipeline-editor-supplied config
	// (models.Pipeline.Hooks), so it must use the operator-configured
	// outbound policy. There was no SSRF protection here previously.
	client := netguard.Outbound().Client(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		r.log("", models.LogLevelWarning, "Hook %s: request failed: %v", hookName, err)
		return
	}
	resp.Body.Close()
	r.log("", models.LogLevelInfo, "Hook %s fired: HTTP %d", hookName, resp.StatusCode)
}
