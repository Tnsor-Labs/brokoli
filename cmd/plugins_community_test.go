package cmd

// Tests for `plugins install <name> --from community` (#1092): the CLI glue
// over the existing catalog-index machinery. Resolution, digest verification,
// and archive install are each covered in pkg/plugins; these tests exercise the
// command wiring and its error surfaces, plus one end-to-end install.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// buildHelloPyArchive packs the hello-py testdata fixture into a .bkg and
// returns its bytes and their SHA-256 (hex). The fixture lives in the plugins
// package's testdata, one directory up from cmd.
func buildHelloPyArchive(t *testing.T) (archive []byte, sha string) {
	t.Helper()
	payloadSrc := filepath.Join("..", "pkg", "plugins", "testdata", "hello-py", "payload")
	hash, err := plugins.HashPayloadTree(payloadSrc)
	if err != nil {
		t.Fatalf("hash payload: %v", err)
	}
	man := plugins.Manifest{
		ProtocolVersion:  1,
		Name:             "hello-py",
		Version:          "0.1.0",
		PackagingVersion: 1,
		NodeTypes: []plugins.NodeTypeDecl{
			{Type: "source_hello_py", Kind: plugins.KindSource, DisplayName: "Hello Py Source"},
		},
		Payloads: []plugins.Payload{{
			Runtime:    plugins.RuntimePython,
			OS:         "any",
			Arch:       "any",
			Path:       "payload",
			Entrypoint: "main.py",
			Requires:   map[string]string{"python": ">=3.8"},
			SHA256:     hash,
		}},
	}
	manifestJSON, err := json.Marshal(&man)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	writeEntry := func(name string, content []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	writeEntry("manifest.json", manifestJSON)
	err = filepath.Walk(payloadSrc, func(path string, info os.FileInfo, err error) error {
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(payloadSrc, path)
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		writeEntry("payload/"+filepath.ToSlash(rel), data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:])
}

// serveIndex starts a server exposing a .bkg at /pkg.bkg and a catalog index at
// /index.json. publishedSHA overrides the archive digest in the index when
// non-empty (to exercise verification); includeEntry controls whether the named
// plugin appears in the index at all.
func serveIndex(t *testing.T, name string, archive []byte, realSHA, publishedSHA string, includeEntry bool) string {
	t.Helper()
	sha := realSHA
	if publishedSHA != "" {
		sha = publishedSHA
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/pkg.bkg", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(archive) })
	var srv *httptest.Server
	mux.HandleFunc("/index.json", func(w http.ResponseWriter, r *http.Request) {
		idx := plugins.Index{Version: 1}
		if includeEntry {
			idx.Plugins = []plugins.IndexEntry{{
				Name:       name,
				Version:    "0.1.0",
				ArchiveURL: srv.URL + "/pkg.bkg",
				SHA256:     sha,
			}}
		}
		_ = json.NewEncoder(w).Encode(idx)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/index.json"
}

func TestCommunityInstallRejectsUnknownRegistry(t *testing.T) {
	err := runCommunityInstall(context.Background(), "github", "hello-py")
	if err == nil || !strings.Contains(err.Error(), `only "community"`) {
		t.Fatalf("want unknown-registry error, got %v", err)
	}
}

func TestCommunityInstallUnknownName(t *testing.T) {
	archive, sha := buildHelloPyArchive(t)
	indexURL := serveIndex(t, "hello-py", archive, sha, "", false)
	t.Setenv("BROKOLI_PLUGIN_INDEX", indexURL)
	t.Setenv("BROKOLI_PLUGIN_DIR", t.TempDir())
	err := runCommunityInstall(context.Background(), "community", "hello-py")
	if err == nil || !strings.Contains(err.Error(), "no plugin named") {
		t.Fatalf("want not-in-catalog error, got %v", err)
	}
}

func TestCommunityInstallDigestMismatch(t *testing.T) {
	archive, sha := buildHelloPyArchive(t)
	bogus := strings.Repeat("a", 64)
	indexURL := serveIndex(t, "hello-py", archive, sha, bogus, true)
	t.Setenv("BROKOLI_PLUGIN_INDEX", indexURL)
	t.Setenv("BROKOLI_PLUGIN_DIR", t.TempDir())
	err := runCommunityInstall(context.Background(), "community", "hello-py")
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("want digest mismatch, got %v", err)
	}
}

func TestCommunityInstallEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	archive, sha := buildHelloPyArchive(t)
	indexURL := serveIndex(t, "hello-py", archive, sha, "", true)
	dir := t.TempDir()
	t.Setenv("BROKOLI_PLUGIN_INDEX", indexURL)
	t.Setenv("BROKOLI_PLUGIN_DIR", dir)

	if err := runCommunityInstall(context.Background(), "community", "hello-py"); err != nil {
		t.Fatalf("community install: %v", err)
	}
	mgr, err := plugins.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !mgr.CanHandle("source_hello_py") {
		t.Fatal("installed community plugin's node type not registered")
	}
}
