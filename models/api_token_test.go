package models

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A client shows "never" for a token without last_used_at, and would show the
// year 1 for one that has the zero time in it.
func TestATokenThatWasNeverUsedDoesNotSayWhen(t *testing.T) {
	token := APIToken{ID: "t", Name: "ci"}
	for _, used := range []bool{false, true} {
		if used {
			token.LastUsedAt = time.Now()
		}
		data, err := json.Marshal(token)
		if err != nil || strings.Contains(string(data), `"last_used_at"`) != used {
			t.Errorf("used %v: %s, %v", used, data, err)
		}
	}
}
