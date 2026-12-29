package taskbundlev2

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

var validDigest = "sha256:" + strings.Repeat("0", 62) + "aa"

func validManifest() *Manifest {
	return &Manifest{
		Format:          Format,
		Name:            "score-model",
		InterfaceDigest: validDigest,
		SourceDigest:    validDigest,
		Payloads: []Payload{
			{
				ID:      "python-any",
				Runtime: RuntimePython,
				OS:      "any",
				Arch:    "any",
				Entrypoint: Entrypoint{
					Module: "tasks.score",
					Symbol: "run",
				},
				Effects:       EffectPure,
				PayloadDigest: validDigest,
			},
		},
		Files: []FileEntry{
			{Path: "manifest.json", Size: 0, SHA256: strings.Repeat("0", 62) + "aa"},
			{Path: "tasks/score.py", Size: 5, SHA256: fileDigest("hello")},
		},
	}
}

func fileDigest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func TestValidateAcceptsAWellFormedManifest(t *testing.T) {
	m := validManifest()
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateRejectsWrongFormat(t *testing.T) {
	m := validManifest()
	m.Format = "brokoli.task-bundle/v99"
	if err := m.Validate(); err == nil {
		t.Fatal("expected an unrecognized format to be rejected")
	}
}

func TestValidateRejectsMissingPayloads(t *testing.T) {
	m := validManifest()
	m.Payloads = nil
	if err := m.Validate(); err == nil {
		t.Fatal("expected zero payloads to be rejected")
	}
}

func TestValidateRejectsDuplicatePayloadID(t *testing.T) {
	m := validManifest()
	m.Payloads = append(m.Payloads, m.Payloads[0])
	if err := m.Validate(); err == nil {
		t.Fatal("expected a duplicate payload id to be rejected")
	}
}

func TestValidateRejectsContainerPayloadWithoutImage(t *testing.T) {
	m := validManifest()
	m.Payloads[0].Runtime = RuntimeContainer
	m.Payloads[0].Entrypoint = Entrypoint{Command: []string{"run"}}
	if err := m.Validate(); err == nil {
		t.Fatal("expected a container payload with no image to be rejected")
	}
	m.Payloads[0].Image = &OCIImage{Digest: validDigest}
	if err := m.Validate(); err != nil {
		t.Fatalf("expected a container payload with an image to validate, got: %v", err)
	}
}

func TestEntrypointValidateRejectsAmbiguousGrammar(t *testing.T) {
	m := validManifest()
	m.Payloads[0].Entrypoint.Executable = "run.sh" // now both managed and native are set
	if err := m.Validate(); err == nil {
		t.Fatal("expected an entrypoint satisfying two grammars at once to be rejected")
	}
}

func TestEntrypointValidateRejectsPartialManagedGrammar(t *testing.T) {
	m := validManifest()
	m.Payloads[0].Entrypoint = Entrypoint{Module: "tasks.score"} // no symbol
	if err := m.Validate(); err == nil {
		t.Fatal("expected module without symbol to be rejected")
	}
}

func TestValidateRejectsPathTraversalFileEntry(t *testing.T) {
	m := validManifest()
	m.Files = append(m.Files, FileEntry{Path: "../escape.py", SHA256: fileDigest("x")})
	if err := m.Validate(); err == nil {
		t.Fatal("expected a traversal file path to be rejected")
	}
}

// runtimes accepts payloads of these runtime classes.
func runtimes(have ...string) func(*Payload) error {
	return func(p *Payload) error {
		if !slices.Contains(have, p.Runtime) {
			return fmt.Errorf("no %s here", p.Runtime)
		}
		return nil
	}
}

func TestSelectPayloadPrefersMatchingHost(t *testing.T) {
	m := validManifest()
	got, err := SelectPayload(m, runtimes(RuntimePython))
	if err != nil {
		t.Fatalf("SelectPayload: %v", err)
	}
	if got.ID != "python-any" {
		t.Errorf("selected %q, want python-any", got.ID)
	}
}

func TestSelectPayloadSkipsUnsupportedRuntime(t *testing.T) {
	m := validManifest()
	m.Payloads[0].Runtime = RuntimeNode
	m.Payloads[0].Entrypoint = Entrypoint{Executable: "index.js"}
	if _, err := SelectPayload(m, runtimes(RuntimePython)); err == nil {
		t.Fatal("expected no python payload to be selectable")
	}
}

// A caller that supports both adapters takes whichever payload the
// manifest lists first -- manifest order is the deterministic
// tie-breaker (ADR-033 section 4), not a runtime preference baked into
// this package.
func TestSelectPayloadHonorsManifestOrderAcrossRuntimes(t *testing.T) {
	m := validManifest()
	nodeFirst := Payload{
		ID: "node-any", Runtime: RuntimeNode, OS: "any", Arch: "any",
		Entrypoint: Entrypoint{Module: "task", Symbol: "run"}, Effects: EffectPure,
		PayloadDigest: m.Payloads[0].PayloadDigest,
	}
	m.Payloads = append([]Payload{nodeFirst}, m.Payloads...)
	got, err := SelectPayload(m, runtimes(RuntimePython, RuntimeNode))
	if err != nil {
		t.Fatalf("SelectPayload: %v", err)
	}
	if got.ID != "node-any" {
		t.Errorf("selected %q, want node-any (first in manifest order)", got.ID)
	}
}

func TestSelectPayloadRejectsWrongPlatform(t *testing.T) {
	m := validManifest()
	m.Payloads[0].OS = "plan9"
	m.Payloads[0].Arch = "mips"
	if _, err := SelectPayload(m, runtimes(RuntimePython)); err == nil {
		t.Fatal("expected a platform-mismatched payload to be rejected")
	}
}

// buildTaskBundleV2Archive constructs a real gzipped tar containing
// manifest.json plus every file the manifest declares, with each file's
// content chosen so its sha256 matches the manifest's declared digest --
// exactly what a real SDK-built bundle looks like, and what Extract must
// verify against.
func buildTaskBundleV2Archive(t *testing.T, m *Manifest, fileContents map[string]string) []byte {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name string, content []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(content)), Mode: 0o644}); err != nil {
			t.Fatalf("write header %s: %v", name, err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatalf("write body %s: %v", name, err)
		}
	}
	write("manifest.json", raw)
	for path, content := range fileContents {
		write(path, []byte(content))
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestExtractRoundTripsAWellFormedBundle(t *testing.T) {
	m := validManifest()
	m.Files = []FileEntry{
		{Path: "tasks/score.py", Size: 5, SHA256: fileDigest("hello")},
	}
	archive := buildTaskBundleV2Archive(t, m, map[string]string{"tasks/score.py": "hello"})
	dest := t.TempDir()
	got, err := Extract(archive, dest)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if got.Name != m.Name {
		t.Errorf("Name = %q, want %q", got.Name, m.Name)
	}
}

func TestExtractRejectsDigestMismatch(t *testing.T) {
	m := validManifest()
	m.Files = []FileEntry{
		{Path: "tasks/score.py", Size: 5, SHA256: fileDigest("hello")},
	}
	// Archive content doesn't match the declared digest.
	archive := buildTaskBundleV2Archive(t, m, map[string]string{"tasks/score.py": "wrong"})
	dest := t.TempDir()
	if _, err := Extract(archive, dest); err == nil {
		t.Fatal("expected a content/digest mismatch to be rejected")
	}
}

func TestExtractRejectsMissingDeclaredFile(t *testing.T) {
	m := validManifest()
	m.Files = []FileEntry{
		{Path: "tasks/score.py", Size: 5, SHA256: fileDigest("hello")},
		{Path: "tasks/missing.py", Size: 1, SHA256: fileDigest("x")},
	}
	archive := buildTaskBundleV2Archive(t, m, map[string]string{"tasks/score.py": "hello"})
	dest := t.TempDir()
	if _, err := Extract(archive, dest); err == nil {
		t.Fatal("expected a manifest-declared but absent file to be rejected")
	}
}

func TestExtractRejectsInvalidManifest(t *testing.T) {
	m := validManifest()
	m.Format = "wrong"
	archive := buildTaskBundleV2Archive(t, m, nil)
	dest := t.TempDir()
	if _, err := Extract(archive, dest); err == nil {
		t.Fatal("expected an invalid manifest to be rejected")
	}
}

func TestFindPayloadReturnsTheMatchingID(t *testing.T) {
	m := validManifest()
	got, ok := FindPayload(m, "python-any")
	if !ok || got.ID != "python-any" {
		t.Fatalf("FindPayload = %+v, %v", got, ok)
	}
}

func TestFindPayloadMissingIDReturnsNotOK(t *testing.T) {
	m := validManifest()
	if _, ok := FindPayload(m, "nonexistent"); ok {
		t.Fatal("expected a missing payload ID to return ok=false")
	}
}

func TestReadManifestParsesWithoutExtracting(t *testing.T) {
	m := validManifest()
	m.Files = []FileEntry{{Path: "tasks/score.py", Size: 5, SHA256: fileDigest("hello")}}
	archive := buildTaskBundleV2Archive(t, m, map[string]string{"tasks/score.py": "hello"})
	got, err := ReadManifest(archive)
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if got.Name != m.Name || len(got.Payloads) != len(m.Payloads) {
		t.Errorf("ReadManifest returned %+v, want the manifest that was packed", got)
	}
}

// ReadManifest verifies manifest well-formedness but explicitly NOT file
// integrity -- that is Extract's job, and the doc comment promises the
// result is only safe for decisions a later Extract re-derives. A bundle
// whose declared file is absent from the archive must therefore still
// parse here, and still be rejected by Extract.
func TestReadManifestDoesNotVerifyFileContents(t *testing.T) {
	m := validManifest()
	m.Files = []FileEntry{{Path: "absent.py", Size: 3, SHA256: fileDigest("abc")}}
	archive := buildTaskBundleV2Archive(t, m, nil) // manifest.json only

	if _, err := ReadManifest(archive); err != nil {
		t.Fatalf("ReadManifest rejected a manifest whose file integrity it does not check: %v", err)
	}
	if _, err := Extract(archive, t.TempDir()); err == nil {
		t.Fatal("Extract accepted a bundle missing a declared file")
	}
}

func TestReadManifestRejectsAnArchiveWithoutAManifest(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	content := []byte("x = 1\n")
	if err := tw.WriteHeader(&tar.Header{Name: "stray.py", Size: int64(len(content)), Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(buf.Bytes()); err == nil {
		t.Fatal("expected an archive with no manifest.json to be rejected")
	}
}

func TestReadManifestRejectsNonGzip(t *testing.T) {
	if _, err := ReadManifest([]byte("not a gzip archive at all")); err == nil {
		t.Fatal("expected non-gzip input to be rejected")
	}
}

// A bundle builder that packages resources can put a user's own
// manifest.json next to the real one. Extraction used to let the second
// entry replace the first, so upload failed with an empty "format" error
// while ReadManifest accepted the same bytes (#999). Extract now refuses
// the archive and names the entry.
func TestExtractRefusesASecondManifest(t *testing.T) {
	m := validManifest()
	m.Files = nil
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, body := range [][]byte{raw, []byte(`{"name":"my web app"}`)} {
		if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = Extract(buf.Bytes(), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `more than one entry named "manifest.json"`) {
		t.Fatalf("Extract = %v, want a refusal naming manifest.json", err)
	}
}
