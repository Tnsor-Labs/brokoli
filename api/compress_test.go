package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

func TestAnswersAreCompressedForWhoeverAcceptsIt(t *testing.T) {
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "compress.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	script := strings.Repeat("let brokoli = 1;\n", 200)
	srv := NewServer(0, s, engine.NewEngine(s), fstest.MapFS{
		"index.html":     {Data: []byte("<html></html>")},
		"assets/app.js":  {Data: []byte(script)},
		"assets/pic.png": {Data: []byte("\x89PNG\r\n\x1a\n" + script)},
	}, nil, nil, nil, nil)
	defer close(srv.evictDone)
	hs := httptest.NewServer(srv.router)
	defer hs.Close()

	for _, c := range []struct {
		what, path, accept, rang string
		status                   int
		encoding, starts         string
	}{
		{"JSON", "/api/pipelines", "gzip", "", 200, "gzip", "["},
		{"a script", "/assets/app.js", "gzip", "", 200, "gzip", script},
		{"a client that does not ask", "/assets/app.js", "", "", 200, "", script},
		{"a picture", "/assets/pic.png", "gzip", "", 200, "", "\x89PNG"},
		{"a part of a file", "/assets/app.js", "gzip", "bytes=4-10", 206, "", "brokoli"},
	} {
		req, err := http.NewRequest(http.MethodGet, hs.URL+c.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept-Encoding", c.accept)
		if c.rang != "" {
			req.Header.Set("Range", c.rang)
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		body := io.Reader(resp.Body)
		if got := resp.Header.Get("Content-Encoding"); got != c.encoding || resp.StatusCode != c.status {
			t.Errorf("%s: status %d and encoding %q, want %d and %q", c.what, resp.StatusCode, got, c.status, c.encoding)
		}
		if resp.Header.Get("Content-Encoding") == "gzip" {
			body, err = gzip.NewReader(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
		}
		got, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(got), c.starts) {
			t.Errorf("%s: it starts with %.20q, want %.20q", c.what, got, c.starts)
		}
		_ = resp.Body.Close()
	}
}
