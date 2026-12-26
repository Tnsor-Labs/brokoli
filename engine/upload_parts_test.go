package engine

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// partsStore takes uploads in parts as S3 and as Azure do.
type partsStore struct {
	mu        sync.Mutex
	parts     []int64
	committed bool
}

func (s *partsStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>1</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == http.MethodPut && (q.Has("partNumber") || q.Get("comp") == "block"):
		// The length without that of the signatures in between, if any.
		size, _ := strconv.ParseInt(cmp.Or(r.Header.Get("X-Amz-Decoded-Content-Length"), r.Header.Get("Content-Length")), 10, 64)
		s.parts = append(s.parts, size)
		w.Header().Set("ETag", `"p"`)
		w.WriteHeader(map[bool]int{true: http.StatusOK, false: http.StatusCreated}[q.Has("partNumber")])
	case r.Method == http.MethodPost && q.Has("uploadId"):
		s.committed = true
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"f"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodPut && q.Get("comp") == "blocklist":
		s.committed = true
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
	}
}

func TestAFileGoesUpInPartsOfTheSizeOfTheNode(t *testing.T) {
	t.Cleanup(netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true}))
	const mb = 1 << 20
	for _, kind := range []models.ConnectionType{models.ConnTypeS3, models.ConnTypeAzureBlob} {
		for name, tc := range map[string]struct {
			setting  any
			maxParts int64 // 0 for that of the store
			size     int
			want     []int64
			err      string
		}{
			"the default":           {nil, 0, 40 * mb, []int64{16 * mb, 16 * mb, 8 * mb}, ""},
			"a setting":             {6.0, 0, 15 * mb, []int64{6 * mb, 6 * mb, 3 * mb}, ""},
			"as much as fits":       {5.0, 3, 15 * mb, []int64{5 * mb, 5 * mb, 5 * mb}, ""},
			"more than fits":        {5.0, 3, 15*mb + 1, nil, "larger than the 3 parts of 5 MiB that the store accepts; set part_size_mb on the node to more than 5"},
			"a setting that is bad": {4.0, 0, 1, nil, "part_size_mb is 4; it must be a whole number from 5 to 1024"},
		} {
			t.Run(fmt.Sprint(kind, " ", name), func(t *testing.T) {
				if tc.maxParts > 0 {
					s3Parts, azureParts := maxS3Parts, maxAzureParts
					t.Cleanup(func() { maxS3Parts, maxAzureParts = s3Parts, azureParts })
					maxS3Parts, maxAzureParts = tc.maxParts, tc.maxParts
				}
				remote := &partsStore{}
				srv := httptest.NewServer(remote)
				defer srv.Close()
				extra := `{"bucket":"bucket","region":"eu-west-1","use_path_style":true,"access_key":"k","secret_key":"s","endpoint":"` + srv.URL + `"}`
				if kind == models.ConnTypeAzureBlob {
					extra = `{"account":"acme","container":"exports","key":"a2V5","endpoint":"` + srv.URL + `/acme"}`
				}
				st, err := storetest.NewSQLiteStore(t.TempDir() + "/meta.db")
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close() //nolint:errcheck
				if err := st.CreateConnection(&models.Connection{ID: "c", ConnID: "files", Type: kind, Extra: extra}); err != nil {
					t.Fatal(err)
				}
				node := models.Node{ID: "sink", Type: models.NodeTypeSinkFile, Config: map[string]any{"conn_id": "files", "part_size_mb": tc.setting}}
				transport, err := (&Runner{connResolver: NewConnectionResolver(st, nil)}).openFileTransport(t.Context(), node)
				if err == nil {
					_, err = transport.upload(t.Context(), "out.csv", "tag", func(w io.Writer) error {
						_, err := w.Write(make([]byte, tc.size))
						return err
					})
				}
				if tc.err != "" {
					if err == nil || !strings.Contains(err.Error(), tc.err) || remote.committed {
						t.Errorf("got %v, committed %v, want %q", err, remote.committed, tc.err)
					}
					return
				}
				slices.SortFunc(remote.parts, func(a, b int64) int { return cmp.Compare(b, a) })
				if err != nil || !remote.committed || !slices.Equal(remote.parts, tc.want) {
					t.Errorf("got %v, committed %v, parts %v, want %v", err, remote.committed, remote.parts, tc.want)
				}
			})
		}
	}
}

func TestUploadPartSize(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  int64 // 0 for an error
	}{
		{nil, 16 << 20}, {"", 16 << 20}, {5.0, 5 << 20}, {64, 64 << 20}, {"64", 64 << 20}, {1024.0, 1 << 30},
		{4.0, 0}, {"4", 0}, {"99999999999999999999", 0}, {4, 0}, {0, 0}, {-8, 0}, {1025.0, 0}, {5.5, 0}, {"big", 0}, {true, 0},
	} {
		node := models.Node{Name: "Out", Config: map[string]any{"path": "a.csv", "part_size_mb": tc.value}}
		got, err := uploadPartSize(node)
		if got != tc.want || (err == nil) != (tc.want > 0) {
			t.Errorf("%v (%T): got %d, %v", tc.value, tc.value, got, err)
		}
		if errs := sinkFileErrors(node); (len(errs) == 0) != (tc.want > 0) {
			t.Errorf("%v (%T): a save says %v", tc.value, tc.value, errs)
		}
	}
}
