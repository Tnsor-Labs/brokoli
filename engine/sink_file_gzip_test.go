package engine

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

func gzipSink(path string) models.Node {
	return models.Node{ID: "out", Name: "Out", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": path, "compress": "gzip"}}
}

// A compressed file holds the same bytes as the plain one, in every format
// and whether the input is in memory or streamed.
func TestSinkFileGzip(t *testing.T) {
	ds := sinkFixture()
	r := &Runner{run: &models.Run{ID: "r"}, eventCh: make(chan models.Event, 100)}
	for _, ext := range []string{"csv", "json", "sql"} {
		dir := t.TempDir()
		plain, packed := filepath.Join(dir, "orders."+ext), filepath.Join(dir, "packed", "orders."+ext+".gz")
		if _, err := r.runSinkFile(t.Context(), models.Node{ID: "out", Config: map[string]any{"path": plain}}, ds); err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(plain) //nolint:gosec // test temp file
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.runSinkFile(t.Context(), gzipSink(packed), ds); err != nil {
			t.Fatal(err)
		}
		if got := gunzipFile(t, packed); !bytes.Equal(got, want) {
			t.Errorf("%s: unpacked to %q, want %q", ext, got, want)
		}
		if !sinkFileFormatStreams(ext) {
			continue
		}
		streamed := filepath.Join(dir, "streamed."+ext+".gz")
		out, err := r.writeFileOutput(t.Context(), gzipSink(streamed), streamed, func(w io.Writer) error {
			_, err := encodeSinkFile(w, sinkFileFormat(gzipSink(streamed)), ds.Columns, batchesOf(ds, 2))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := gunzipFile(t, streamed); !bytes.Equal(got, want) {
			t.Errorf("%s streamed: unpacked to %q, want %q", ext, got, want)
		}
		if fi, err := os.Stat(streamed); err != nil || fi.Size() != out.bytes {
			t.Errorf("%s streamed: reported %d bytes, the file is %v (%v)", ext, out.bytes, fi, err)
		}
	}
}

// A write that fails halfway must not look like a whole file.
func TestSinkFileGzipFailedWriteIsNotAWholeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.csv.gz")
	boom := errors.New("boom")
	_, err := (&Runner{}).writeFileOutput(t.Context(), gzipSink(path), path, func(w io.Writer) error {
		_, _ = io.WriteString(w, "id\n1\n")
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the one of the write", err)
	}
	f, err := os.Open(path) //nolint:gosec // test temp file
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if zr, err := gzip.NewReader(f); err == nil {
		if _, err := io.ReadAll(zr); err == nil {
			t.Error("the file unpacks without an error")
		}
	}
}

func TestSinkFileRefusesUnknownCompression(t *testing.T) {
	for _, c := range []struct {
		compress any
		ok       bool
	}{{nil, true}, {"", true}, {"gzip", true}, {"zstd", false}, {true, false}} {
		errs := sinkFileErrors(models.Node{Name: "Out", Config: map[string]any{"path": "/a.csv", "compress": c.compress}})
		if ok := len(errs) == 0; ok != c.ok {
			t.Errorf("compress %v: errors %v", c.compress, errs)
		} else if !ok && !strings.Contains(errs[0], "use gzip") {
			t.Errorf("compress %v: %q does not say what to use", c.compress, errs[0])
		}
	}
}

func gunzipFile(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // test temp file
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return b
}
