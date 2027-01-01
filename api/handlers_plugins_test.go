package api

// Tests for the plugin management API (#110 M2). They drive real
// .bkg archives through the handler against a real Manager rooted in a
// temp dir, and assert the hot-reload, archive round-trip, and error
// shapes. The Python end-to-end path is skipped where python3 is absent.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/go-chi/chi/v5"
)

func pythonAvailable() bool {
	_, err := exec.LookPath("python3")
	return err == nil
}

// helloPyArchive builds a .bkg from the plugins package testdata sample.
func helloPyArchive(t *testing.T) []byte { return helloPyArchiveDescribed(t, "") }

// helloPyArchiveDescribed is the same plugin repackaged with a description,
// so its archive has a digest of its own.
func helloPyArchiveDescribed(t *testing.T, description string) []byte {
	t.Helper()
	payloadSrc := filepath.Join("..", "pkg", "plugins", "testdata", "hello-py", "payload")
	hash, err := plugins.HashPayloadTree(payloadSrc)
	if err != nil {
		t.Fatal(err)
	}
	m := plugins.Manifest{
		ProtocolVersion:  1,
		Name:             "hello-py",
		Version:          "0.1.0",
		Description:      description,
		PackagingVersion: 1,
		NodeTypes:        []plugins.NodeTypeDecl{{Type: "source_hello_py", Kind: plugins.KindSource}},
		Payloads: []plugins.Payload{{
			Runtime: plugins.RuntimePython, OS: "any", Arch: "any",
			Path: "payload", Entrypoint: "main.py",
			Requires: map[string]string{"python": ">=3.8"}, SHA256: hash,
		}},
	}
	mj, _ := json.Marshal(&m)

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	write("manifest.json", mj)
	filepath.Walk(payloadSrc, func(path string, info os.FileInfo, err error) error {
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(payloadSrc, path)
		data, _ := os.ReadFile(path)
		write("payload/"+filepath.ToSlash(rel), data)
		return nil
	})
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func newPluginHandler(t *testing.T) (*PluginHandler, *plugins.Manager) {
	t.Helper()
	mgr, err := plugins.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return NewPluginHandler(mgr), mgr
}

func TestPluginInstallListRemoveLifecycle(t *testing.T) {
	if !pythonAvailable() {
		t.Skip("python3 not on PATH")
	}
	h, mgr := newPluginHandler(t)

	// Install from a raw-body upload.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/plugins", bytes.NewReader(helloPyArchive(t)))
	h.Install(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("install status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Hot reload: node type is resolvable immediately, no restart.
	if !mgr.CanHandle("source_hello_py") {
		t.Fatal("installed node type not hot-reloaded into the manager")
	}

	// List shows it, marked packaged with a digest.
	rec = httptest.NewRecorder()
	h.List(rec, httptest.NewRequest(http.MethodGet, "/api/plugins", nil))
	var listed []pluginDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Name != "hello-py" || !listed[0].Packaged || listed[0].ArchiveSHA == "" {
		t.Fatalf("unexpected list: %+v", listed)
	}
	// brokoli#110 M3: the list response carries each plugin's payloads
	// (runtime/os/arch/requires) so a caller -- a worker checking its own
	// feasibility -- can call plugins.SelectPayload against them without
	// downloading the archive first.
	if len(listed[0].Payloads) != 1 {
		t.Fatalf("Payloads = %+v, want the one payload the fixture declares", listed[0].Payloads)
	}
	if p := listed[0].Payloads[0]; p.Runtime != plugins.RuntimePython || p.Requires["python"] != ">=3.8" {
		t.Fatalf("Payloads[0] = %+v, want runtime=python requires.python>=3.8", p)
	}

	// Archive round-trips with the advertised digest.
	rec = httptest.NewRecorder()
	areq := withURLParam(httptest.NewRequest(http.MethodGet, "/api/plugins/hello-py/archive", nil), "name", "hello-py")
	h.Archive(rec, areq)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Content-SHA256") != listed[0].ArchiveSHA {
		t.Fatalf("archive status=%d sha=%q want %q", rec.Code, rec.Header().Get("X-Content-SHA256"), listed[0].ArchiveSHA)
	}
	if len(rec.Body.Bytes()) == 0 {
		t.Fatal("archive body empty")
	}

	// Remove hot-reloads it away.
	rec = httptest.NewRecorder()
	rreq := withURLParam(httptest.NewRequest(http.MethodDelete, "/api/plugins/hello-py", nil), "name", "hello-py")
	h.Remove(rec, rreq)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	if mgr.CanHandle("source_hello_py") {
		t.Fatal("node type still resolvable after remove")
	}
}

// Installing over a plugin upgrades it in the running server, from either
// install route, and rolling back returns to the version before.
func TestPluginUpgradeAndRollback(t *testing.T) {
	if !pythonAvailable() {
		t.Skip("python3 not on PATH")
	}
	h, mgr := newPluginHandler(t)
	call := func(handler http.HandlerFunc, name string, body []byte, want int) (out pluginDTO) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler(rec, withURLParam(httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), "name", name))
		if rec.Code != want {
			t.Fatalf("answered %d, want %d: %s", rec.Code, want, rec.Body.String())
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	const name = "hello-py"
	call(h.Rollback, name, nil, http.StatusNotFound)
	if first := call(h.Install, "", helloPyArchive(t), http.StatusCreated); first.PreviousVersion != "" {
		t.Errorf("a new plugin has a previous version %q", first.PreviousVersion)
	}
	call(h.Rollback, name, nil, http.StatusConflict)

	if got := call(h.Install, "", helloPyArchiveDescribed(t, "second"), http.StatusOK); got.Descr != "second" || got.PreviousVersion != "0.1.0" || !got.Packaged {
		t.Errorf("upgraded to %+v", got)
	}
	third := helloPyArchiveDescribed(t, "third")
	digest := sha256.Sum256(third)
	serveIndexAndArchive(t, name, third, hex.EncodeToString(digest[:]))
	call(h.InstallByName, name, nil, http.StatusOK)
	if got := mgr.Get(name).Description; got != "third" {
		t.Errorf("the server runs %q, want third", got)
	}
	call(h.Rollback, name, nil, http.StatusOK)
	if got := mgr.Get(name).Description; got != "second" {
		t.Errorf("rolled back to %q, want second", got)
	}

	call(h.Install, "", []byte("not an archive"), http.StatusBadRequest)
	if got := mgr.Get(name).Description; got != "second" || !mgr.CanHandle("source_hello_py") {
		t.Errorf("after a failed upgrade the server runs %q", got)
	}
}

func TestPluginInstallRejectsTamperedArchive(t *testing.T) {
	h, _ := newPluginHandler(t)
	archive := helloPyArchive(t)
	// Corrupt a byte deep in the gzip stream.
	archive[len(archive)/2] ^= 0xff
	rec := httptest.NewRecorder()
	h.Install(rec, httptest.NewRequest(http.MethodPost, "/api/plugins", bytes.NewReader(archive)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("tampered archive status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPluginArchiveMissingIsNotFound(t *testing.T) {
	h, _ := newPluginHandler(t)
	rec := httptest.NewRecorder()
	req := withURLParam(httptest.NewRequest(http.MethodGet, "/api/plugins/ghost/archive", nil), "name", "ghost")
	h.Archive(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404", rec.Code)
	}
}

func TestPluginArchiveConditionalGET(t *testing.T) {
	if !pythonAvailable() {
		t.Skip("python3 not on PATH")
	}
	h, _ := newPluginHandler(t)
	install := httptest.NewRecorder()
	h.Install(install, httptest.NewRequest(http.MethodPost, "/api/plugins", bytes.NewReader(helloPyArchive(t))))
	var dto pluginDTO
	json.Unmarshal(install.Body.Bytes(), &dto)

	req := withURLParam(httptest.NewRequest(http.MethodGet, "/api/plugins/hello-py/archive", nil), "name", "hello-py")
	req.Header.Set("If-None-Match", `"`+dto.ArchiveSHA+`"`)
	rec := httptest.NewRecorder()
	h.Archive(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional GET status=%d, want 304", rec.Code)
	}
}

func TestPluginNilManagerIs503(t *testing.T) {
	h := NewPluginHandler(nil)
	rec := httptest.NewRecorder()
	h.List(rec, httptest.NewRequest(http.MethodGet, "/api/plugins", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503", rec.Code)
	}
}

func withURLParam(r *http.Request, key, val string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add(key, val)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
}

func TestPluginIndex_BrowsesCatalog(t *testing.T) {
	idxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":1,"plugins":[` +
			`{"name":"hello","version":"1.0.0","archive_url":"https://ex/hello.bkg","sha256":"abc"}]}`))
	}))
	defer idxSrv.Close()
	t.Setenv(plugins.IndexEnvVar, idxSrv.URL)

	h, _ := newPluginHandler(t)
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, "/api/plugins/index", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200: %s", rec.Code, rec.Body.String())
	}
	var idx plugins.Index
	if err := json.Unmarshal(rec.Body.Bytes(), &idx); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	if len(idx.Plugins) != 1 || idx.Plugins[0].Name != "hello" {
		t.Errorf("index = %+v, want the one hello entry", idx.Plugins)
	}
}

func TestPluginIndex_FetchFailureIs502(t *testing.T) {
	// Point the override at a closed server so the fetch fails.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := dead.URL
	dead.Close()
	t.Setenv(plugins.IndexEnvVar, url)

	h, _ := newPluginHandler(t)
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, "/api/plugins/index", nil))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502", rec.Code)
	}
}

func TestPluginIndex_NilManagerIs503(t *testing.T) {
	h := NewPluginHandler(nil)
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, "/api/plugins/index", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503", rec.Code)
	}
}

// serveIndexAndArchive stands up one test server that serves the plugin
// index at /index.json and the archive bytes at /a.bkg, and points
// BROKOLI_PLUGIN_INDEX at it. The index entry's sha256 is `digest` so
// tests can drive both the match and mismatch paths.
func serveIndexAndArchive(t *testing.T, name string, archive []byte, digest string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/a.bkg", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	})
	var base string
	mux.HandleFunc("/index.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":1,"plugins":[{"name":"` + name +
			`","version":"0.1.0","archive_url":"` + base + `/a.bkg","sha256":"` + digest + `"}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	base = srv.URL
	t.Setenv(plugins.IndexEnvVar, srv.URL+"/index.json")
}

func TestPluginInstallByName_InstallsVerifiedArchive(t *testing.T) {
	if !pythonAvailable() {
		t.Skip("python3 not on PATH")
	}
	archive := helloPyArchive(t)
	sum := sha256.Sum256(archive)
	serveIndexAndArchive(t, "hello-py", archive, hex.EncodeToString(sum[:]))

	h, mgr := newPluginHandler(t)
	rec := httptest.NewRecorder()
	req := withURLParam(httptest.NewRequest(http.MethodPost, "/api/plugins/index/hello-py", nil), "name", "hello-py")
	h.InstallByName(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d, want 201: %s", rec.Code, rec.Body.String())
	}
	if mgr.Get("hello-py") == nil {
		t.Error("plugin was not installed into the manager")
	}
}

// Both ways to install ask the host, and its reason reaches the person.
func TestPluginThatTheHostRefusesIs403(t *testing.T) {
	if !pythonAvailable() {
		t.Skip("python3 not on PATH")
	}
	archive := helloPyArchive(t)
	sum := sha256.Sum256(archive)
	serveIndexAndArchive(t, "hello-py", archive, hex.EncodeToString(sum[:]))
	plugins.Admission = func(string, *plugins.Manifest) error { return errors.New("nobody reviewed it") }
	t.Cleanup(func() { plugins.Admission = nil })

	h, mgr := newPluginHandler(t)
	for name, install := range map[string]func(w http.ResponseWriter){
		"upload": func(w http.ResponseWriter) {
			h.Install(w, httptest.NewRequest(http.MethodPost, "/api/plugins", bytes.NewReader(archive)))
		},
		"by name": func(w http.ResponseWriter) {
			h.InstallByName(w, withURLParam(httptest.NewRequest(http.MethodPost, "/api/plugins/index/hello-py", nil), "name", "hello-py"))
		},
	} {
		rec := httptest.NewRecorder()
		install(rec)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "nobody reviewed it") {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if mgr.Get("hello-py") != nil {
		t.Error("the refused plugin is installed")
	}
}

func TestPluginInstallByName_DigestMismatchIs422(t *testing.T) {
	archive := helloPyArchive(t)
	serveIndexAndArchive(t, "hello-py", archive, "not-the-real-digest")

	h, _ := newPluginHandler(t)
	rec := httptest.NewRecorder()
	req := withURLParam(httptest.NewRequest(http.MethodPost, "/api/plugins/index/hello-py", nil), "name", "hello-py")
	h.InstallByName(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status=%d, want 422 for a digest mismatch: %s", rec.Code, rec.Body.String())
	}
}

func TestPluginInstallByName_UnknownNameIs404(t *testing.T) {
	serveIndexAndArchive(t, "hello-py", []byte("x"), "abc")

	h, _ := newPluginHandler(t)
	rec := httptest.NewRecorder()
	req := withURLParam(httptest.NewRequest(http.MethodPost, "/api/plugins/index/ghost", nil), "name", "ghost")
	h.InstallByName(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404 for a name not in the index", rec.Code)
	}
}

// curl sends --data-binary as a form unless it is told a content type.
func TestPluginUploadWithCurlsContentType(t *testing.T) {
	archive := helloPyArchive(t)
	for _, contentType := range []string{"", "application/x-www-form-urlencoded", "application/octet-stream"} {
		req := httptest.NewRequest(http.MethodPost, "/api/plugins", bytes.NewReader(archive))
		req.Header.Set("Content-Type", contentType)
		got, err := io.ReadAll(archiveReader(req))
		if err != nil || !bytes.Equal(got, archive) {
			t.Errorf("%q: read %d of %d bytes, %v", contentType, len(got), len(archive), err)
		}
	}

	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	part, err := w.CreateFormFile("file", "p.bkg")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(archive)
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/plugins", &form)
	req.Header.Set("Content-Type", w.FormDataContentType())
	if got, err := io.ReadAll(archiveReader(req)); err != nil || !bytes.Equal(got, archive) {
		t.Errorf("a form with a file: read %d of %d bytes, %v", len(got), len(archive), err)
	}
}
