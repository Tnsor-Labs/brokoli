package artifact

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// newTestS3Store spins up an in-memory, real-HTTP fake S3 server (not a
// mocked client) so these tests exercise the actual AWS SDK request/
// response path — multipart upload, CopyObject, ListObjectsV2/
// DeleteObjects pagination shape — the same way the client behaves against
// real S3 or a real S3-compatible provider, just without a network
// dependency in CI.
func newTestS3Store(t *testing.T) *S3Store {
	t.Helper()
	return newTestS3StoreOn(t, s3mem.New(), "")
}

func newTestS3StoreOn(t *testing.T, backend gofakes3.Backend, prefix string) *S3Store {
	t.Helper()
	return newTestS3StoreServedBy(t, backend, gofakes3.New(backend).Server(), prefix)
}

func newTestS3StoreServedBy(t *testing.T, backend gofakes3.Backend, server http.Handler, prefix string) *S3Store {
	t.Helper()
	ts := httptest.NewServer(server)
	t.Cleanup(ts.Close)

	const bucket = "test-bucket"
	if err := backend.CreateBucket(bucket); err != nil && !gofakes3.HasErrorCode(err, gofakes3.ErrBucketAlreadyExists) {
		t.Fatalf("create test bucket: %v", err)
	}

	st, err := NewS3Store(context.Background(), S3StoreConfig{
		Bucket:          bucket,
		Prefix:          prefix,
		Region:          "us-east-1",
		Endpoint:        ts.URL,
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	return st
}

func TestS3Store_PutOpenRoundTrip(t *testing.T) {
	st := newTestS3Store(t)
	content := strings.Repeat("payload-", 5000) // ~40KB, past a single buffer

	ref, err := st.Put(context.Background(), "run-1", strings.NewReader(content), PutOptions{MediaType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	if ref.SizeBytes != int64(len(content)) {
		t.Errorf("size = %d, want %d", ref.SizeBytes, len(content))
	}
	if ref.MediaType != "text/plain" {
		t.Errorf("media type = %q", ref.MediaType)
	}
	if !strings.HasPrefix(ref.URI, S3Scheme+"://") {
		t.Errorf("URI = %q, want %s:// prefix", ref.URI, S3Scheme)
	}
	if err := ref.Validate(); err != nil {
		t.Errorf("Put produced a reference that does not validate: %v", err)
	}

	rc, err := st.Open(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Errorf("read back %d bytes, want %d", len(got), len(content))
	}
}

func TestS3Store_EmptyContent(t *testing.T) {
	st := newTestS3Store(t)
	ref, err := st.Put(context.Background(), "run-1", strings.NewReader(""), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ref.SizeBytes != 0 {
		t.Errorf("size = %d, want 0", ref.SizeBytes)
	}
	rc, err := st.Open(context.Background(), ref)
	if err != nil {
		t.Fatalf("could not read back an empty artifact: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("read %d bytes from an empty artifact", len(got))
	}
}

func TestS3Store_DefaultsMediaType(t *testing.T) {
	st := newTestS3Store(t)
	ref, err := st.Put(context.Background(), "run-1", strings.NewReader("x"), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ref.MediaType != MediaTypeOctetStream {
		t.Errorf("media type = %q, want %q", ref.MediaType, MediaTypeOctetStream)
	}
}

// Identical content in one namespace resolves to the same reference,
// mirroring LocalDiskStore's dedup guarantee — the interface's own
// contract, not an S3-specific extra.
func TestS3Store_DeduplicatesWithinNamespace(t *testing.T) {
	st := newTestS3Store(t)
	ctx := context.Background()

	ref1, err := st.Put(ctx, "run-1", strings.NewReader("same content"), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ref2, err := st.Put(ctx, "run-1", strings.NewReader("same content"), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ref1.URI != ref2.URI {
		t.Errorf("identical content produced different references: %q vs %q", ref1.URI, ref2.URI)
	}
}

// Identical content in different namespaces gets different references —
// namespaces are isolated, not a shared dedup pool, so DeleteNamespace on
// one can never remove data another namespace still points at.
func TestS3Store_NamespacesAreIsolated(t *testing.T) {
	st := newTestS3Store(t)
	ctx := context.Background()

	refA, err := st.Put(ctx, "run-a", strings.NewReader("shared bytes"), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	refB, err := st.Put(ctx, "run-b", strings.NewReader("shared bytes"), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if refA.URI == refB.URI {
		t.Errorf("different namespaces produced the same reference: %q", refA.URI)
	}

	if err := st.DeleteNamespace(ctx, "run-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Open(ctx, refB); err != nil {
		t.Errorf("deleting run-a's namespace affected run-b's blob: %v", err)
	}
}

func TestS3Store_DeleteNamespaceIsIdempotent(t *testing.T) {
	st := newTestS3Store(t)
	if err := st.DeleteNamespace(context.Background(), "never-written"); err != nil {
		t.Errorf("deleting an empty namespace should be a no-op, got: %v", err)
	}
}

// DeleteNamespace must reclaim every blob under a namespace even when
// there are more than one page's worth of keys — ListObjectsV2 caps a
// single response at 1000 keys, so this exercises the continuation-token
// loop, not just the single-page happy path.
func TestS3Store_DeleteNamespaceHandlesManyKeys(t *testing.T) {
	st := newTestS3Store(t)
	ctx := context.Background()

	const n = 1500
	var lastRef *ArtifactRef
	for i := range n {
		ref, err := st.Put(ctx, "big-run", strings.NewReader(uniqueContent(i)), PutOptions{})
		if err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
		lastRef = ref
	}

	if err := st.DeleteNamespace(ctx, "big-run"); err != nil {
		t.Fatalf("delete namespace with %d keys: %v", n, err)
	}
	if _, err := st.Open(ctx, lastRef); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound after namespace delete, got: %v", err)
	}
}

func uniqueContent(i int) string {
	return "content-" + string(rune('a'+i%26)) + string(rune(i))
}

func TestS3Store_OpenMissingIsNotFound(t *testing.T) {
	st := newTestS3Store(t)
	ref := &ArtifactRef{
		URI:      S3Scheme + "://" + st.namespacePrefix("run-1") + "/" + strings.Repeat("0", 64),
		Checksum: "sha256:" + strings.Repeat("0", 64),
	}
	_, err := st.Open(context.Background(), ref)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got: %v", err)
	}
}

// A caller that reads the whole stream and finds the bytes don't match
// the reference's checksum must learn about it, even though verification
// here is incremental rather than eager (see Open's doc comment).
func TestS3Store_DetectsCorruption(t *testing.T) {
	st := newTestS3Store(t)
	ctx := context.Background()

	ref, err := st.Put(ctx, "run-1", strings.NewReader("original content"), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Corrupt the reference's own checksum to simulate stored bytes no
	// longer matching what a manifest says they should be — the same
	// effect as the underlying object being altered after it was written.
	corrupted := *ref
	corrupted.Checksum = "sha256:" + strings.Repeat("f", 64)

	rc, err := st.Open(ctx, &corrupted)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	_, err = io.ReadAll(rc)
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Errorf("expected ErrChecksumMismatch, got: %v", err)
	}
	if _, err := rc.Read(make([]byte, 1)); !errors.Is(err, ErrChecksumMismatch) {
		t.Errorf("a second read reported %v, want the mismatch again", err)
	}
}

func TestS3Store_RejectsForeignURI(t *testing.T) {
	st := newTestS3Store(t)
	ref := &ArtifactRef{
		URI:      "local://deadbeef/" + strings.Repeat("0", 64),
		Checksum: "sha256:" + strings.Repeat("0", 64),
	}
	_, err := st.Open(context.Background(), ref)
	if err == nil {
		t.Fatal("expected an error opening a local:// reference against an S3Store")
	}
}

// This is the acceptance criterion Tnsor-Labs/brokoli#268 exists to prove,
// not just assert by code review: a large Put must never hand the whole
// value to a single Read call the way io.ReadAll(r)-then-upload would.
// maxReadReader records the biggest single []byte a caller ever requested;
// a genuinely streaming multipart upload reads in bounded, part-sized
// chunks (uploadPart), while a buffer-then-upload implementation
// would drive its reader to fill one allocation sized for the whole input.
// Four parts and a half are comfortably more than one, so this also exercises a
// real multi-part upload, not just a single-part happy path.
type maxReadReader struct {
	r       io.Reader
	maxRead int
}

func (m *maxReadReader) Read(p []byte) (int, error) {
	if len(p) > m.maxRead {
		m.maxRead = len(p)
	}
	return m.r.Read(p)
}

func TestS3Store_PutStreamsRatherThanBuffers(t *testing.T) {
	st := newTestS3Store(t)
	const size = uploadPart * 9 / 2

	tracked := &maxReadReader{r: io.LimitReader(zeroReader{}, size)}
	ref, err := st.Put(context.Background(), "run-1", tracked, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ref.SizeBytes != size {
		t.Fatalf("size = %d, want %d", ref.SizeBytes, size)
	}

	// A single-shot io.ReadAll(r)-then-PutObject implementation would
	// eventually request a read sized for (close to) the whole remaining
	// input as its internal buffer grows to fit it. Requiring the largest
	// single request stay well under the total size is a direct,
	// deterministic (no GC-timing-dependent memory sampling) signal that
	// the SDK is consuming this reader in bounded chunks instead.
	if tracked.maxRead > uploadPart {
		t.Errorf("largest single Read request was %d bytes (%.1f%% of the %d-byte payload) — looks like the whole value was buffered instead of streamed in bounded chunks",
			tracked.maxRead, 100*float64(tracked.maxRead)/float64(size), size)
	}
}

// zeroReader is an infinite source of zero bytes, wrapped in io.LimitReader
// above — avoids allocating a buffer of that size in the test itself just to
// prove the code under test doesn't allocate one either.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestS3Store_PutRejectsEmptyNamespace(t *testing.T) {
	st := newTestS3Store(t)
	_, err := st.Put(context.Background(), "", strings.NewReader("x"), PutOptions{})
	if err == nil {
		t.Fatal("expected an error for an empty namespace")
	}
}

func TestS3Store_HonoursContextCancellation(t *testing.T) {
	st := newTestS3Store(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := st.Put(ctx, "run-1", strings.NewReader("x"), PutOptions{}); err == nil {
		t.Error("expected Put to fail with a cancelled context")
	}
	if err := st.DeleteNamespace(ctx, "run-1"); err == nil {
		t.Error("expected DeleteNamespace to fail with a cancelled context")
	}
}

// A caller-supplied CredentialsProvider must take precedence over
// AccessKeyID/SecretAccessKey — the whole point of exposing it is to let
// a caller hand through credentials (e.g. an STS-minted, auto-refreshing
// session) it already resolved itself, not have this package silently
// prefer a static pair set alongside it by mistake.
func TestNewS3Store_CredentialsProviderTakesPrecedence(t *testing.T) {
	backend := s3mem.New()
	faker := gofakes3.New(backend)
	ts := httptest.NewServer(faker.Server())
	defer ts.Close()
	if err := backend.CreateBucket("bucket"); err != nil {
		t.Fatalf("create test bucket: %v", err)
	}

	provider := credentials.NewStaticCredentialsProvider("from-provider", "from-provider-secret", "")
	st, err := NewS3Store(context.Background(), S3StoreConfig{
		Bucket:              "bucket",
		Region:              "us-east-1",
		Endpoint:            ts.URL,
		UsePathStyle:        true,
		AccessKeyID:         "from-static-fields",
		SecretAccessKey:     "from-static-fields-secret",
		CredentialsProvider: provider,
	})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	got, err := st.client.Options().Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("retrieve resolved credentials: %v", err)
	}
	if got.AccessKeyID != "from-provider" {
		t.Errorf("resolved AccessKeyID = %q, want %q (the injected CredentialsProvider, not the static fields)", got.AccessKeyID, "from-provider")
	}
}

func TestNewS3Store_RequiresBucket(t *testing.T) {
	_, err := NewS3Store(context.Background(), S3StoreConfig{})
	if err == nil {
		t.Fatal("expected an error for a missing bucket")
	}
}

// The property the capability blob endpoint needs: given only a
// namespace and a content digest, reach the bytes. api/handlers_blobs.go
// type-asserts DigestResolver and answers 500 when it fails, so without
// this S3Store was a valid Store that could not serve a capability read
// and the data plane was local-disk-only regardless of configuration.
func TestS3Store_ResolveDigestOpensTheBlob(t *testing.T) {
	st := newTestS3Store(t)
	content := "the bytes a worker will fetch by digest"

	put, err := st.Put(context.Background(), "run-7", strings.NewReader(content), PutOptions{MediaType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}

	// Nothing here carries a location: a namespace and a checksum only,
	// which is all a capability names.
	resolved, err := st.ResolveDigest("run-7", put.Checksum)
	if err != nil {
		t.Fatalf("ResolveDigest: %v", err)
	}
	if resolved.URI != put.URI {
		t.Errorf("resolved URI = %q, want the one Put returned, %q", resolved.URI, put.URI)
	}

	rc, err := st.Open(context.Background(), resolved)
	if err != nil {
		t.Fatalf("open the resolved ref: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Errorf("read %q, want %q", got, content)
	}
}

// A digest resolved in the wrong namespace must not reach another
// tenant's blob. The namespace is part of the key, so this is a
// not-found rather than a cross-namespace read.
func TestS3Store_ResolveDigestIsNamespaced(t *testing.T) {
	st := newTestS3Store(t)
	put, err := st.Put(context.Background(), "tenant-a", strings.NewReader("a secret"), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}

	other, err := st.ResolveDigest("tenant-b", put.Checksum)
	if err != nil {
		t.Fatalf("ResolveDigest: %v", err)
	}
	if other.URI == put.URI {
		t.Fatal("the same digest resolved to the same object across namespaces")
	}
	if _, err := st.Open(context.Background(), other); !errors.Is(err, ErrNotFound) {
		t.Errorf("open across namespaces = %v, want ErrNotFound", err)
	}
}

func TestS3Store_ResolveDigestRejectsMalformedInput(t *testing.T) {
	st := newTestS3Store(t)
	for name, tc := range map[string]struct{ ns, sum string }{
		"no namespace":   {"", "sha256:" + strings.Repeat("a", 64)},
		"no prefix":      {"run-1", strings.Repeat("a", 64)},
		"not hex":        {"run-1", "sha256:" + strings.Repeat("z", 64)},
		"empty checksum": {"run-1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := st.ResolveDigest(tc.ns, tc.sum); err == nil {
				t.Error("accepted a reference it cannot have produced")
			}
		})
	}
}

// Every key a store touches is under its prefix, since credentials for one
// prefix are refused elsewhere.
func TestS3Store_StaysUnderItsPrefix(t *testing.T) {
	backend := s3mem.New()
	keys := func() (all []string) {
		list, err := backend.ListBucket("test-bucket", nil, gofakes3.ListBucketPage{})
		if err != nil {
			t.Fatal(err)
		}
		for _, object := range list.Contents {
			all = append(all, object.Key)
		}
		return all
	}
	put := func(st *S3Store) *ArtifactRef {
		ref, err := st.Put(t.Context(), "run-1", strings.NewReader("content"), PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	a, b := newTestS3StoreOn(t, backend, "/tenants/a b+c%2F/"), newTestS3StoreOn(t, backend, "tenants/other")
	ref := put(a)
	if got := keys(); len(got) != 1 || !strings.HasPrefix(got[0], "tenants/a b+c%2F/") {
		t.Fatalf("keys %q", got)
	}
	if strings.Contains(ref.URI, "tenants") {
		t.Errorf("the reference %s holds the prefix", ref.URI)
	}
	if rc, err := b.Open(t.Context(), ref); !errors.Is(err, ErrNotFound) {
		t.Errorf("another prefix has the blob: %v, %v", rc, err)
	}
	put(b)
	if err := b.DeleteNamespace(t.Context(), "run-1"); err != nil {
		t.Fatal(err)
	}
	resolved, err := a.ResolveDigest("run-1", ref.Checksum)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := a.Open(t.Context(), resolved)
	if err != nil {
		t.Fatalf("the other store deleted it: %v", err)
	}
	defer rc.Close()
	if got, err := io.ReadAll(rc); err != nil || string(got) != "content" {
		t.Errorf("read %q, %v", got, err)
	}
	if err := a.DeleteNamespace(t.Context(), "run-1"); err != nil || len(keys()) != 0 {
		t.Errorf("left %q, %v", keys(), err)
	}
}

// S3 answers 200 to a request that deletes many objects, and says in the body
// which of them it did not delete.
func TestS3Store_DeleteNamespaceReportsWhatRemains(t *testing.T) {
	st := newTestS3StoreOn(t, refusesDeletes{s3mem.New()}, "")
	if _, err := st.client.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(st.bucket), Key: aws.String(st.blobKey(st.namespacePrefix("run-1"), "00")), Body: strings.NewReader("x"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteNamespace(t.Context(), "run-1"); err == nil || !strings.Contains(err.Error(), "1 of 1 remain, the first with AccessDenied") {
		t.Errorf("got %v", err)
	}
}

type refusesDeletes struct{ *s3mem.Backend }

func (refusesDeletes) DeleteMultiVersions(_ string, objects ...gofakes3.ObjectID) (result gofakes3.MultiDeleteResult, err error) {
	for _, object := range objects {
		result.Error = append(result.Error, gofakes3.ErrorResult{Key: object.Key, Code: "AccessDenied", Message: "Access Denied"})
	}
	return result, nil
}

// partCopies adds to gofakes3 what a copy in parts needs, and like S3 it does
// not copy an object over the limit in one request.
type partCopies struct {
	http.Handler
	backend gofakes3.Backend
	source  string // what the parts hold
	refuse  string // the range that it does not copy

	mu      sync.Mutex
	parts   map[string]string
	aborted bool
}

func (b *partCopies) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	refused := func() { http.Error(w, `<Error><Code>InvalidRequest</Code></Error>`, http.StatusBadRequest) }
	b.mu.Lock()
	defer b.mu.Unlock()
	switch q, part := r.URL.Query(), r.URL.Query().Get("partNumber"); {
	case q.Has("uploads"):
		_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>`)
	case part != "":
		var first, last int
		span := r.Header.Get("X-Amz-Copy-Source-Range")
		if _, err := fmt.Sscanf(span, "bytes=%d-%d", &first, &last); err != nil || span == b.refuse || !strings.Contains(r.Header.Get("X-Amz-Copy-Source"), "/.incoming/") {
			refused()
			return
		}
		b.parts[part] = b.source[first : last+1]
		_, _ = fmt.Fprintf(w, `<CopyPartResult><ETag>"tag%s"</ETag></CopyPartResult>`, part)
	case q.Has("uploadId") && r.Method == http.MethodDelete:
		b.aborted = true
		w.WriteHeader(http.StatusNoContent)
	case q.Has("uploadId"):
		var list struct {
			Part []struct{ PartNumber, ETag string }
		}
		_ = xml.NewDecoder(r.Body).Decode(&list)
		var whole string
		for _, p := range list.Part {
			if p.ETag == `"tag`+p.PartNumber+`"` {
				whole += b.parts[p.PartNumber]
			}
		}
		bucket, key, _ := strings.Cut(r.URL.Path[1:], "/")
		if _, err := b.backend.PutObject(bucket, key, nil, strings.NewReader(whole), int64(len(whole)), nil); err != nil {
			refused()
			return
		}
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"w"</ETag></CompleteMultipartUploadResult>`)
	case r.Header.Get("X-Amz-Copy-Source") != "" && int64(len(b.source)) > maxCopy:
		refused()
	default:
		b.Handler.ServeHTTP(w, r)
	}
}

func TestS3Store_PublishesWhatS3DoesNotCopyInOneRequest(t *testing.T) {
	limit, part := maxCopy, copiedPart
	t.Cleanup(func() { maxCopy, copiedPart = limit, part })
	maxCopy, copiedPart = 40, 7
	for name, tc := range map[string]struct {
		size   int
		refuse string
		parts  int
	}{
		"in one request":          {40, "", 0},
		"in parts":                {80, "", 12},
		"in parts that are whole": {84, "", 12},
		"with a part refused":     {80, "bytes=77-79", -1},
	} {
		t.Run(name, func(t *testing.T) {
			content := strings.Repeat("0123456789abc", 7)[:tc.size]
			backend := s3mem.New()
			bucket := &partCopies{Handler: gofakes3.New(backend).Server(), backend: backend, source: content, refuse: tc.refuse, parts: map[string]string{}}
			st := newTestS3StoreServedBy(t, backend, bucket, "")
			ref, err := st.Put(t.Context(), "run", strings.NewReader(content), PutOptions{})
			if tc.parts < 0 {
				if err == nil || !bucket.aborted {
					t.Errorf("got %v, aborted: %v", err, bucket.aborted)
				}
			} else {
				if err != nil || bucket.aborted || len(bucket.parts) != tc.parts {
					t.Fatalf("got %v, aborted: %v, %d parts, want %d", err, bucket.aborted, len(bucket.parts), tc.parts)
				}
				rc, err := st.Open(t.Context(), ref)
				if err != nil {
					t.Fatal(err)
				}
				defer rc.Close() //nolint:errcheck
				if got, err := io.ReadAll(rc); err != nil || string(got) != content {
					t.Errorf("read %q, %v, want %q", got, err, content)
				}
			}
			left, err := backend.ListBucket("test-bucket", &gofakes3.Prefix{}, gofakes3.ListBucketPage{})
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range left.Contents {
				if strings.Contains(o.Key, "/.incoming/") {
					t.Errorf("left %s behind", o.Key)
				}
			}
		})
	}
}
