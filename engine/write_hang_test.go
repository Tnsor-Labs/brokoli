package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// An upload that the bucket refuses ends the write, however much is still to
// come. The write goes on in a pipe, and nobody reads that any more.
func TestS3UploadEndsWhenTheBucketRefusesIt(t *testing.T) {
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
	}))
	defer bucket.Close()
	c := &s3FileClient{bucket: "b", partSize: defaultPartSize, client: s3.New(s3.Options{Region: "eu-west-1", BaseEndpoint: aws.String(bucket.URL),
		UsePathStyle: true, Credentials: credentials.NewStaticCredentialsProvider("id", "secret", "")})}
	err := returnsInTime(t, func() error {
		_, err := c.upload(t.Context(), "out.csv", func(w io.Writer) error {
			for range 64 {
				if _, err := w.Write(make([]byte, 1<<20)); err != nil {
					return err
				}
			}
			return nil
		})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Errorf("got %v, want the refusal of the bucket", err)
	}
}

// failingBlobs is a store that reads a little and then fails, as on a full disk.
type failingBlobs struct{ artifact.Store }

func (failingBlobs) Put(_ context.Context, _ string, r io.Reader, _ artifact.PutOptions) (*artifact.ArtifactRef, error) {
	_, _ = r.Read(make([]byte, 1))
	return nil, errors.New("no space left on device")
}

func TestAStreamedOutputEndsWhenOneSideFails(t *testing.T) {
	broken := errors.New("the query failed")
	text := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": strings.Repeat("x", 1<<20)}}}
	mixed := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": "a"}, {"v": int64(1)}}}
	for name, tc := range map[string]struct {
		blobs  artifact.Store
		codec  string
		batch  *common.DataSet
		source error // after the batches
		want   string
	}{
		"the store":                 {failingBlobs{}, "", text, nil, "store streamed output: no space left on device"},
		"the store, on no rows":     {failingBlobs{}, "", nil, nil, "store streamed output: no space left on device"},
		"the source":                {NewLocalDiskArtifactStore(t.TempDir()).Blobs(), "", text, broken, "the query failed"},
		"the source, before a row":  {NewLocalDiskArtifactStore(t.TempDir()).Blobs(), "", nil, broken, "the query failed"},
		"the choice of the encoder": {NewLocalDiskArtifactStore(t.TempDir()).Blobs(), "arrow", mixed, nil, "not exactly representable as arrow"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(streamCodecEnv, tc.codec)
			outputs := newNodeOutputs(tc.blobs, "run", 1)
			err := returnsInTime(t, func() error {
				_, err := outputs.PutStream(func(emit func(*common.DataSet) error) error {
					for range 8 {
						if tc.batch == nil {
							break
						}
						if err := emit(tc.batch); err != nil {
							return fmt.Errorf("emit: %w", err)
						}
					}
					return tc.source
				}, func() []string { return []string{"v"} })
				return err
			})
			byStore := strings.HasPrefix(tc.want, "store")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.HasPrefix(err.Error(), "store") != byStore {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// A load that the server refuses early leaves nothing behind that waits to
// write the rest of the rows.
func TestARefusedBulkLoadEndsItsEncoder(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db := openFor(t, uri)
	if _, err := db.Exec(`DROP TABLE IF EXISTS refused_load; CREATE TABLE refused_load (v integer)`); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(`DROP TABLE refused_load`) //nolint:errcheck
	batch := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": strings.Repeat("x", 1<<20)}}}
	_, err := copyBatchesToPostgres(t.Context(), uri, SQLGenConfig{Table: "refused_load", Mode: "append"}, batch.Columns,
		func() (*common.DataSet, error) { return batch, nil }) // without an end
	if err == nil || !strings.Contains(err.Error(), "invalid input syntax for type integer") {
		t.Fatalf("got %v, want the refusal of the server", err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		stacks := make([]byte, 1<<20)
		if !bytes.Contains(stacks[:runtime.Stack(stacks, true)], []byte("textRowReader")) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the encoder still waits")
		}
	}
}

func returnsInTime(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("still writing")
		return nil
	}
}
