package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"google.golang.org/api/option"
	storagev1 "google.golang.org/api/storage/v1"

	"github.com/Tnsor-Labs/brokoli/models"
)

func listingOf(files ...listedFile) fileListing {
	return func(yield func(listedFile, error) bool) {
		for _, f := range files {
			if !yield(f, nil) {
				return
			}
		}
	}
}

func TestNewestFile(t *testing.T) {
	at := func(path string, minute int) listedFile {
		return listedFile{path: path, modified: time.Date(2026, 12, 1, 8, minute, 0, 0, time.UTC)}
	}
	for _, tc := range []struct {
		name, pattern string
		files         []listedFile
		want          string
		matched       int
	}{
		{"the latest, wherever it is listed", "orders_*.csv",
			[]listedFile{at("in/orders_b.csv", 1), at("in/orders_c.csv", 9), at("in/orders_a.csv", 5)}, "in/orders_c.csv", 3},
		{"a later file that does not match", "orders_*.csv",
			[]listedFile{at("in/orders_a.csv", 1), at("in/orders_a.csv.part", 5), at("in/rates.csv", 9)}, "in/orders_a.csv", 1},
		{"a tie goes to the last name", "orders_*.csv",
			[]listedFile{at("in/orders_1201.csv", 5), at("in/orders_1203.csv", 5), at("in/orders_1202.csv", 5)}, "in/orders_1203.csv", 3},
		{"no time at all", "*.csv", []listedFile{{path: "a.csv"}}, "a.csv", 1},
		{"a delivery in progress", "*", []listedFile{at("in/a.csv", 1), at("in/.b.csv.run-1.part", 9)}, "in/a.csv", 1},
		{"a hidden name asked for", ".b*", []listedFile{at("in/a.csv", 9), at("in/.b.csv", 1)}, "in/.b.csv", 1},
		{"one character and a set", "q?_[0-9].csv", []listedFile{at("q1_2.csv", 1), at("q1_x.csv", 9), at("q12_3.csv", 9)}, "q1_2.csv", 1},
		{"an escaped star", `a\*.csv`, []listedFile{at("a*.csv", 1), at("ab.csv", 9)}, "a*.csv", 1},
		{"nothing", "*.csv", []listedFile{at("in/a.json", 1)}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, matched, err := newestFile(listingOf(tc.files...), tc.pattern)
			if err != nil || got.path != tc.want || matched != tc.matched {
				t.Errorf("picked %q of %d (%v), want %q of %d", got.path, matched, err, tc.want, tc.matched)
			}
			prefix := literalPrefix(tc.pattern)
			if name := filepath.Base(got.path); matched > 0 && !strings.HasPrefix(name, prefix) {
				t.Errorf("a store listing only names that begin with %q would not have %q", prefix, name)
			}
		})
	}

	broken := errors.New("connection lost")
	half := func(yield func(listedFile, error) bool) {
		_ = yield(at("in/a.csv", 1), nil) && yield(listedFile{}, broken)
	}
	if got, _, err := newestFile(half, "*"); !errors.Is(err, broken) || got.path != "" {
		t.Errorf("a listing cut short gave %q (%v): what it did not list may be newer", got.path, err)
	}
}

func TestValidationOfPick(t *testing.T) {
	for _, tc := range []struct {
		path string
		pick interface{}
		want string
	}{
		{"in/orders_*.csv", "newest", ""},
		{"in/orders_*.csv", nil, ""},
		{"in/orders_*.csv", "", ""},
		{"in/[2026]/orders_*.csv", "newest", ""},
		{"in/${param.region}_${interval.start|date:YYYY/MM}*.csv", "newest", ""},
		{"in/orders_*.csv", "oldest", `pick "oldest" is not supported`},
		{"in/orders_*.csv", true, `pick "true" is not supported`},
		{"in/", "newest", "ends in a slash"},
		{"in/*/orders.csv", "newest", "only the file name can be a pattern"},
		{"in/orders_[.csv", "newest", "not a valid pattern"},
	} {
		node := fileNode("src", models.NodeTypeSourceFile, map[string]interface{}{"path": tc.path, "pick": tc.pick})
		var brief ValidationError
		validateNodeConfig(node, &brief)
		var detailed NodeValidationResult
		validateNodeConfigDetailed(node, &detailed)
		for _, got := range [][]string{brief.Errors, detailed.Errors} {
			if tc.want == "" && len(got) > 0 || tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want)) {
				t.Errorf("path %q, pick %v: %q, want %q", tc.path, tc.pick, got, tc.want)
			}
		}
	}
}

// aged sets a file's modification time, minutes ago.
func aged(t *testing.T, path string, minutes int) {
	t.Helper()
	at := time.Now().Add(-time.Duration(minutes) * time.Minute)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestSourceFileReadsTheNewestMatch(t *testing.T) {
	allowLoopback(t)
	for _, streamed := range []bool{false, true} {
		for _, remote := range []bool{false, true} {
			t.Run(fmt.Sprintf("streamed=%v remote=%v", streamed, remote), func(t *testing.T) {
				f := newSFTPFixture(t, streamed, nil)
				root := f.dir
				if remote {
					root = f.srv.Root
				}
				for name, minutes := range map[string]int{
					"in/orders_1.csv": 30, "in/orders_2.csv": 10, "in/orders_3.csv": 20,
					"in/rates.csv": 1, "in/.orders_4.csv": 1, "in/old/orders_5.csv": 1,
				} {
					path := filepath.Join(root, name)
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("file\n"+name+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					aged(t, path, minutes)
				}
				if err := os.Mkdir(filepath.Join(root, "in/orders_6.csv"), 0o755); err != nil {
					t.Fatal(err)
				}
				config := map[string]interface{}{"path": filepath.Join(root, "in/orders_*.csv"), "pick": "newest"}
				if remote {
					config["conn_id"], config["path"] = "partner", "in/orders_*.csv"
				}
				out := filepath.Join(f.dir, "out.csv")
				run, logs := f.run(t, chain("newest", fileNode("src", models.NodeTypeSourceFile, config),
					fileNode("out", models.NodeTypeSinkFile, map[string]interface{}{"path": out})))
				if got, _ := os.ReadFile(out); run.Status != models.RunStatusSuccess || string(got) != "file\nin/orders_2.csv\n" {
					t.Fatalf("run %s wrote %q:\n%s", run.Status, got, logs)
				}
				for _, want := range []string{"in/orders_2.csv, modified ", "the newest of 3 matching ", " columns from orders_2.csv"} {
					if !strings.Contains(logs, want) {
						t.Errorf("no %q in:\n%s", want, logs)
					}
				}

				config["path"] = strings.Replace(config["path"].(string), "orders", "refunds", 1)
				run, logs = f.run(t, chain("none", fileNode("src", models.NodeTypeSourceFile, config)))
				if run.Status != models.RunStatusFailed || !strings.Contains(logs, "no file matches "+config["path"].(string)) {
					t.Errorf("run %s with nothing to read:\n%s", run.Status, logs)
				}
			})
		}
	}
}

// Without pick, a path is one file's name whatever characters it has.
func TestAPathWithAStarIsAFileNameWithoutPick(t *testing.T) {
	f := newSFTPFixture(t, false, nil)
	f.localFile(t, "orders_1.csv", "file\nanother\n")
	path := f.localFile(t, "orders_*.csv", "file\nthis one\n")
	aged(t, path, 60)
	out := filepath.Join(f.dir, "out.csv")
	_, logs := f.run(t, chain("literal", fileNode("src", models.NodeTypeSourceFile, map[string]interface{}{"path": path}),
		fileNode("out", models.NodeTypeSinkFile, map[string]interface{}{"path": out})))
	if got, _ := os.ReadFile(out); string(got) != "file\nthis one\n" {
		t.Errorf("read %q:\n%s", got, logs)
	}
}

// A pattern must not become a way to look outside the data directories, or
// outside a connection's base directory.
func TestAPatternStaysInsideItsDirectories(t *testing.T) {
	allowLoopback(t)
	f := newSFTPFixture(t, false, nil)
	t.Setenv("BROKOLI_DATA_DIRS", f.dir)
	for _, config := range []map[string]interface{}{
		{"path": "/etc/host*", "pick": "newest"},
		{"path": f.dir + "/../*", "pick": "newest"},
		{"path": "/etc/host*", "pick": "newest", "conn_id": "partner"},
		{"path": "../*", "pick": "newest", "conn_id": "partner"},
	} {
		run, logs := f.run(t, chain(fmt.Sprintf("outside-%v-%v", config["path"], config["conn_id"]),
			fileNode("src", models.NodeTypeSourceFile, config)))
		if run.Status != models.RunStatusFailed || strings.Contains(logs, "Picked") {
			t.Errorf("%v: run %s:\n%s", config, run.Status, logs)
		}
	}
}

// checkNewestInStore holds an object store to what the pick relies on: the
// files of one directory, with the times they were written.
func checkNewestInStore(t *testing.T, store fileTransport) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for _, name := range []string{"in/", "in/orders_9.csv", "in/orders_1.csv", "in/rates.csv", "in/old/orders_5.csv", "orders_7.csv"} {
		if name == "in/rates.csv" || name == "in/orders_1.csv" {
			time.Sleep(1100 * time.Millisecond) // some stores keep whole seconds
		}
		if _, err := store.upload(ctx, name, "t", func(w io.Writer) error {
			_, err := io.WriteString(w, name)
			return err
		}); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	for _, tc := range []struct {
		dir, pattern, want string
		matched            int
	}{
		{"in/", "orders_*.csv", "in/orders_1.csv", 2},
		{"in/", "*", "in/rates.csv", 3},
		{"", "*.csv", "orders_7.csv", 1},
		{"gone/", "*", "", 0},
	} {
		got, matched, err := newestFile(store.list(ctx, tc.dir, literalPrefix(tc.pattern)), tc.pattern)
		if err != nil || got.path != tc.want || matched != tc.matched {
			t.Errorf("%s%s: picked %q of %d (%v), want %q of %d", tc.dir, tc.pattern, got.path, matched, err, tc.want, tc.matched)
		}
		if age := time.Since(got.modified); tc.matched > 0 && (age < -time.Minute || age > 5*time.Minute) {
			t.Errorf("%s was just written, and is listed as modified at %s", got.path, got.modified)
		}
	}
}

func TestS3FilePicksTheNewest(t *testing.T) {
	checkNewestInStore(t, newS3TestTransport(t))
}

// newS3TestTransport is an S3 connection to an empty bucket of its own.
func newS3TestTransport(t *testing.T) *s3Transport {
	t.Helper()
	endpoint := os.Getenv("BROKOLI_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set BROKOLI_TEST_S3_ENDPOINT to run the MinIO integration test")
	}
	allowLoopback(t)
	bucket := fmt.Sprintf("brokoli-pick-%d", time.Now().UnixNano())
	extra, _ := json.Marshal(map[string]interface{}{
		"bucket": bucket, "region": "us-east-1", "endpoint": endpoint, "use_path_style": true,
		"access_key": getenvDefault("BROKOLI_TEST_S3_ACCESS_KEY", "brokoli-test"),
		"secret_key": getenvDefault("BROKOLI_TEST_S3_SECRET_KEY", "brokoli-test-secret"),
	})
	client, err := newS3FileClient(t.Context(), &models.Connection{Extra: string(extra)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal(err)
	}
	return &s3Transport{client: client, connID: "c"}
}

func TestAzureBlobPicksTheNewest(t *testing.T) {
	f := newAzuriteFixture(t)
	checkNewestInStore(t, &azureBlobTransport{client: f.client(t, nil), connID: "c"})
}

func TestGCSPicksTheNewest(t *testing.T) {
	f := newGCSFixture(t)
	checkNewestInStore(t, &gcsTransport{client: f.client(t, nil), connID: "c"})
}

// The newest file is as likely to be on the last page as on the first.
func TestAGCSListingReadsEveryPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if q := r.URL.Query(); q.Get("prefix") != "in/o" || q.Get("delimiter") != "/" {
			http.Error(w, r.URL.RawQuery, http.StatusBadRequest)
		} else if q.Get("pageToken") == "" {
			fmt.Fprint(w, `{"nextPageToken":"2","items":[{"name":"in/o1","updated":"2026-12-01T08:00:00Z"}]}`)
		} else {
			fmt.Fprint(w, `{"items":[{"name":"in/o2","updated":"2026-12-01T09:00:00.123Z"}]}`)
		}
	}))
	defer srv.Close()
	svc, err := storagev1.NewService(t.Context(), option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	client := &gcsFileClient{svc: svc, bucket: "b"}
	if got, matched, err := newestFile(client.list(t.Context(), "in/", "o"), "o*"); err != nil || got.path != "in/o2" || matched != 2 {
		t.Errorf("picked %q of %d (%v)", got.path, matched, err)
	}
}

// The S3 console makes a "folder" by writing an empty object named as the
// directory, which S3 lists with the files in it.
func TestAnS3ListingReadsEveryPageAndNoFolder(t *testing.T) {
	allowLoopback(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		object := func(key, at string) string {
			return "<Contents><Key>" + key + "</Key><LastModified>" + at + "</LastModified></Contents>"
		}
		body := `<IsTruncated>true</IsTruncated><NextContinuationToken>2</NextContinuationToken>` +
			object("in/", "2026-12-01T10:00:00Z") + object("in/o1", "2026-12-01T08:00:00Z")
		if r.URL.Query().Get("continuation-token") == "2" {
			body = object("in/o2", "2026-12-01T09:00:00Z")
		}
		fmt.Fprint(w, `<ListBucketResult>`+body+`</ListBucketResult>`)
	}))
	defer srv.Close()
	extra, _ := json.Marshal(map[string]interface{}{
		"bucket": "folders", "region": "us-east-1", "endpoint": srv.URL, "use_path_style": true,
		"access_key": "k", "secret_key": "s",
	})
	client, err := newS3FileClient(t.Context(), &models.Connection{Extra: string(extra)})
	if err != nil {
		t.Fatal(err)
	}
	if got, matched, err := newestFile(client.list(t.Context(), "in/", ""), "*"); err != nil || got.path != "in/o2" || matched != 2 {
		t.Errorf("picked %q of %d (%v)", got.path, matched, err)
	}
}
