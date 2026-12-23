package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/sftpclient/sftptest"
)

// #651: the host key is public, so it is returned, and it changes without
// the private key being entered again.
func TestTheHostKeyIsReadableAndChangesOnItsOwn(t *testing.T) {
	h, s := connRoundTripEnv(t)
	r := routeConn(h)
	const path = "/api/connections/partner"
	create := map[string]any{
		"conn_id": "partner", "type": "sftp", "host": "sftp.partner.example", "port": 22,
		"extra": `{"private_key": "stored"}`, "host_key": " SHA256:abc ",
	}
	if w := doJSON(t, r, http.MethodPost, "/api/connections", create); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	read := func() models.Connection {
		t.Helper()
		var c models.Connection
		w := doJSON(t, r, http.MethodGet, path, nil)
		if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	if got := read(); got.HostKey != "SHA256:abc" {
		t.Fatalf("host_key read back as %q", got.HostKey)
	}
	put := func(want int, change map[string]any) {
		t.Helper()
		body := map[string]any{"type": "sftp", "host": "sftp.partner.example", "port": 22}
		for k, v := range change {
			body[k] = v
		}
		if w := doJSON(t, r, http.MethodPut, path, body); w.Code != want {
			t.Fatalf("update %v: %d %s, want %d", change, w.Code, w.Body, want)
		}
	}

	put(http.StatusOK, map[string]any{"host_key": "SHA256:def"})
	stored, err := s.GetConnection("partner")
	if err != nil {
		t.Fatal(err)
	}
	if got := decryptRefForTest(t, h, stored.ExtraRef); stored.HostKey != "SHA256:def" || got != `{"private_key": "stored"}` {
		t.Fatalf("after changing the key alone: host key %q, extra %q", stored.HostKey, got)
	}

	// A client that does not know the fields does not clear them.
	put(http.StatusOK, map[string]any{"description": "changed"})
	if got := read(); got.HostKey != "SHA256:def" {
		t.Fatalf("an update without host_key changed it to %q", got.HostKey)
	}
	put(http.StatusOK, map[string]any{"host_key": "", "insecure_skip_host_key_check": true})
	put(http.StatusOK, map[string]any{"description": "again"})
	if got := read(); got.HostKey != "" || !got.SkipHostKeyCheck {
		t.Fatalf("got %+v, want the check skipped", got)
	}

	// Skipping the check was chosen for the old server, not for a new one.
	put(http.StatusOK, map[string]any{"host": "new.partner.example", "extra": `{"private_key": "new"}`})
	if got := read(); got.SkipHostKeyCheck {
		t.Fatal("a new host kept the skipped host key check")
	}

	put(http.StatusBadRequest, map[string]any{"host": "new.partner.example", "host_key": "nonsense"})
	put(http.StatusBadRequest, map[string]any{"host": "new.partner.example", "host_key": "SHA256:x", "insecure_skip_host_key_check": true})
	if w := doJSON(t, r, http.MethodPost, "/api/connections", map[string]any{
		"conn_id": "db", "type": "postgres", "host_key": "SHA256:x",
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("a postgres connection took a host key: %d %s", w.Code, w.Body)
	}
}

// The fields decide when either is set; otherwise the extra settings, where
// older connections keep them, still do.
func TestSFTPHostKeyFieldsReplaceTheOnesInExtra(t *testing.T) {
	defer netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true})()
	srv := sftptest.Start(t, sftptest.Options{})
	const wrong = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

	for name, tc := range map[string]struct {
		key   string
		skip  bool
		extra map[string]any
		want  bool
	}{
		"field":                       {key: srv.Fingerprint(), want: true},
		"field over extra":            {key: srv.Fingerprint(), extra: map[string]any{"host_key": wrong}, want: true},
		"wrong field over good extra": {key: wrong, extra: map[string]any{"host_key": srv.Fingerprint()}},
		"field over a skip in extra":  {key: wrong, extra: map[string]any{"insecure_skip_host_key_check": true}},
		"skip field":                  {skip: true, extra: map[string]any{"host_key": wrong}, want: true},
		"extra alone":                 {extra: map[string]any{"host_key": srv.Fingerprint()}, want: true},
		"neither":                     {extra: map[string]any{}},
	} {
		t.Run(name, func(t *testing.T) {
			c := sftpConnFor(srv, tc.extra)
			c.HostKey, c.SkipHostKeyCheck = tc.key, tc.skip
			if res := testSSHFor(c); res["success"] != tc.want {
				t.Fatalf("got %v, want success %v", res, tc.want)
			}
		})
	}
}
