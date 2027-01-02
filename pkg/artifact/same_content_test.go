package artifact

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
)

// Steps that run at the same time may write the same content, and others read
// it meanwhile. Windows refuses a rename onto a file that is open.
func TestManyWritersOfOneContent(t *testing.T) {
	st := NewLocalDiskStore(t.TempDir())
	content := bytes.Repeat([]byte("id,name\n1,Ana\n"), 4096)
	for range 20 {
		start := make(chan struct{})
		errs := make(chan error, 16)
		var wg sync.WaitGroup
		for range cap(errs) {
			wg.Go(func() {
				<-start
				ref, err := st.Put(context.Background(), "run", bytes.NewReader(content), PutOptions{})
				if err != nil {
					errs <- err
					return
				}
				if got, err := readAll(st, ref); err != nil {
					errs <- err
				} else if !bytes.Equal(got, content) {
					errs <- errors.New("read something else than was written")
				}
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}
}

func TestARefusedRename(t *testing.T) {
	refused := errors.New("Access is denied.")
	put := func(st *LocalDiskStore, content string) (*ArtifactRef, error) {
		return st.Put(context.Background(), "run", strings.NewReader(content), PutOptions{})
	}
	refuse := func(st *LocalDiskStore) { st.rename = func(string, string) error { return refused } }

	t.Run("is fine when the content is there", func(t *testing.T) {
		st := NewLocalDiskStore(t.TempDir())
		first, err := put(st, "same")
		if err != nil {
			t.Fatal(err)
		}
		refuse(st)
		second, err := put(st, "same")
		if err != nil {
			t.Fatal(err)
		}
		if second.URI != first.URI || second.SizeBytes != 4 {
			t.Errorf("second write gave %+v, the first %+v", second, first)
		}
		if got, err := readAll(st, second); err != nil || string(got) != "same" {
			t.Errorf("read %q, %v", got, err)
		}
		left, _ := os.ReadDir(st.namespaceDir("run"))
		if len(left) != 1 {
			t.Errorf("%d files are left, want the blob only", len(left))
		}
	})
	t.Run("is an error when nothing is there", func(t *testing.T) {
		st := NewLocalDiskStore(t.TempDir())
		refuse(st)
		if _, err := put(st, "new"); !errors.Is(err, refused) {
			t.Errorf("got %v, want the refusal", err)
		}
	})
	t.Run("replaces a file that was damaged", func(t *testing.T) {
		st := NewLocalDiskStore(t.TempDir())
		ref, err := put(st, "same")
		if err != nil {
			t.Fatal(err)
		}
		path := st.blobPath("run", strings.TrimPrefix(ref.Checksum, "sha256:"))
		if err := os.WriteFile(path, []byte("sane"), 0o600); err != nil {
			t.Fatal(err)
		}
		refuse(st)
		if _, err := put(st, "same"); err != nil {
			t.Fatal(err)
		}
		if got, err := readAll(st, ref); err != nil || string(got) != "same" {
			t.Errorf("read %q, %v", got, err)
		}
	})
}

func readAll(st *LocalDiskStore, ref *ArtifactRef) ([]byte, error) {
	r, err := st.Open(context.Background(), ref)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}
