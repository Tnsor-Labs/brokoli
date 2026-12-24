package engine

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/api/option"
	storagev1 "google.golang.org/api/storage/v1"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// checkMoveInStore moves a file in a real store: with a name that needs
// escaping, onto a taken name, and after it has changed.
func checkMoveInStore(t *testing.T, files fileTransport) {
	t.Helper()
	ctx := t.Context()
	put := func(path, content string) {
		t.Helper()
		if _, err := files.upload(ctx, path, "test", func(w io.Writer) error {
			_, err := io.WriteString(w, content)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	version := func(path string) string {
		t.Helper()
		v, err := files.version(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	read := func(path string) string {
		t.Helper()
		local, _, _, err := files.download(ctx, path, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(local)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	from, to := "in/orders 1+2 100%é.csv", "archive/2026/orders 1+2 100%é.csv"
	if v := version(from); v != "" {
		t.Fatalf("a file that is not there has the version %q", v)
	}
	put(from, "id\n1\n")
	if err := files.move(ctx, from, to, version(from)); err != nil {
		t.Fatal(err)
	}
	if version(from) != "" || read(to) != "id\n1\n" {
		t.Errorf("after the move the original is still there, or its copy differs")
	}

	put("in/b.csv", "first")
	before := version("in/b.csv")
	put("in/b.csv", "second, longer")
	if version("in/b.csv") == before {
		t.Errorf("two contents share the version %q", before)
	}
	// The Cloud Storage emulator and some S3 servers ignore conditions; what
	// is sent to those is checked in TestAnS3MoveIsConditional and its GCS
	// twin. AWS Emulator honours them.
	honours := files.scheme() != "gs" && (files.scheme() != "s3" || os.Getenv("BROKOLI_TEST_S3_CONDITIONS") == "true")
	if files.scheme() != "sftp" { // it has no conditions, and the caller compares versions
		if err := files.move(ctx, "in/b.csv", "archive/b.csv", before); honours && (err == nil || version("archive/b.csv") != "") {
			t.Errorf("moved a file that changed since it was read")
		}
	}
	if err := files.move(ctx, "in/b.csv", to, version("in/b.csv")); honours && (err == nil || read(to) != "id\n1\n") {
		t.Errorf("moved onto a file that was there")
	}
	if s3, ok := files.(*s3Transport); ok && honours {
		put("in/c.csv", "copied")
		copied := version("in/c.csv")
		put("in/c.csv", "newer than the copy")
		if err := s3.client.deleteVersion(ctx, "in/c.csv", copied); err == nil || read("in/c.csv") != "newer than the copy" {
			t.Errorf("deleted a file that is newer than its copy: %v", err)
		}
	}
}

func TestAnS3MoveIsConditional(t *testing.T) {
	allowLoopback(t)
	refuse, size, deleted := false, "10", 0
	knows := true // conditions on the destination and the delete
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", size)
		case http.MethodPut:
			if src, match := r.Header.Get("X-Amz-Copy-Source"), r.Header.Get("X-Amz-Copy-Source-If-Match"); src != "bucket/in/a" || match != `"v1"` {
				t.Errorf("copies %q if it matches %q", src, match)
			}
			if refuse {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			if free := r.Header.Get("If-None-Match"); !knows && free != "" {
				w.WriteHeader(http.StatusNotImplemented)
				fmt.Fprint(w, `<Error><Code>NotImplemented</Code></Error>`)
				return
			} else if knows && free != "*" {
				t.Errorf("copies whatever is there: %q", free)
			}
			fmt.Fprint(w, `<CopyObjectResult></CopyObjectResult>`)
		case http.MethodDelete:
			if match := r.Header.Get("If-Match"); !knows && match != "" {
				w.WriteHeader(http.StatusNotImplemented)
				fmt.Fprint(w, `<Error><Code>NotImplemented</Code></Error>`)
				return
			} else if knows && match != `"v1"` {
				t.Errorf("deletes if it matches %q", match)
			}
			deleted++
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	client, err := newS3FileClient(t.Context(), &models.Connection{Extra: `{"bucket":"bucket","region":"us-east-1","endpoint":"` + srv.URL +
		`","use_path_style":true,"access_key":"k","secret_key":"s"}`})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.move(t.Context(), "in/a", "done/a", `"v1"`); err != nil || deleted != 1 {
		t.Errorf("move: %v, %d deleted", err, deleted)
	}
	refuse = true
	if err := client.move(t.Context(), "in/a", "done/a", `"v1"`); err == nil || deleted != 1 {
		t.Errorf("a refused copy: %v, %d deleted", err, deleted)
	}
	refuse, size = false, strconv.Itoa(maxS3Copy+1)
	if err := client.move(t.Context(), "in/a", "done/a", `"v1"`); err == nil || !strings.Contains(err.Error(), "over 5 GB") || deleted != 1 {
		t.Errorf("an object too large to copy: %v, %d deleted", err, deleted)
	}
	knows, size = false, "10"
	if err := client.move(t.Context(), "in/a", "done/a", `"v1"`); err != nil || deleted != 2 {
		t.Errorf("on a service without conditions: %v, %d deleted", err, deleted)
	}
}

// A large object is copied over several requests, each on the condition that
// the destination is free and the source is the generation that was read.
func TestAGCSMoveIsConditional(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		requests = append(requests, strings.Join([]string{r.Method, q.Get("sourceGeneration"), q.Get("ifGenerationMatch"), q.Get("rewriteToken")}, " "))
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && q.Get("rewriteToken") == "" {
			fmt.Fprint(w, `{"done":false,"rewriteToken":"more"}`)
		} else {
			fmt.Fprint(w, `{"done":true}`)
		}
	}))
	defer srv.Close()
	svc, err := storagev1.NewService(t.Context(), option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	if err := (&gcsFileClient{svc: svc, bucket: "b"}).move(t.Context(), "in/a", "done/a", "7"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"POST 7 0 ", "POST 7 0 more", "DELETE  7 "}; !slices.Equal(requests, want) {
		t.Errorf("requests %q, want %q", requests, want)
	}
}

func TestS3FileMoves(t *testing.T) { checkMoveInStore(t, newS3TestTransport(t)) }

func TestAzureBlobMoves(t *testing.T) {
	checkMoveInStore(t, &azureBlobTransport{client: newAzuriteFixture(t).client(t, nil), connID: "c"})
}

func TestGCSMoves(t *testing.T) {
	checkMoveInStore(t, &gcsTransport{client: newGCSFixture(t).client(t, nil), connID: "c"})
}

func TestSFTPMoves(t *testing.T) {
	allowLoopback(t)
	f := newSFTPFixture(t, false, nil)
	r := NewRunner(f.st, nil, &models.Pipeline{ID: "p"}, nil, f.eng.ConnResolver, nil, nil, "", nil)
	files, err := r.openFileTransport(t.Context(), models.Node{ID: "n", Config: map[string]any{"conn_id": "partner"}})
	if err != nil {
		t.Fatal(err)
	}
	defer files.close()
	checkMoveInStore(t, files)
}

// archiveFixture is a pipeline that reads the newest order file and writes
// it out, with the files on this server or at an SFTP connection.
type archiveFixture struct {
	*sftpFixture
	t      *testing.T
	root   string // where the files are, on this machine
	source map[string]any
}

func newArchiveFixture(t *testing.T, remote, streamed bool) *archiveFixture {
	t.Helper()
	allowLoopback(t)
	f := &archiveFixture{sftpFixture: newSFTPFixture(t, streamed, nil), t: t}
	f.eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(f.dir, "artifacts"))
	f.root = filepath.Join(f.dir, "files")
	prefix := f.root + "/"
	f.source = map[string]any{}
	if remote {
		f.root, prefix = f.srv.Root, ""
		f.source["conn_id"] = "partner"
	}
	f.source["path"] = prefix + "in/orders_*.csv"
	f.source["pick"] = "newest"
	f.source["after_read"] = map[string]any{"move_to": prefix + "done"}
	f.put("in/orders_1.csv", 9)
	f.put("in/orders_2.csv", 5)
	return f
}

// put writes a file last modified some minutes ago.
func (f *archiveFixture) put(rel string, minutes int) {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("file\n"+rel+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	aged(f.t, p, minutes)
}

func (f *archiveFixture) want(rels ...string) {
	f.t.Helper()
	var got []string
	for _, dir := range []string{"in", "done"} {
		entries, err := os.ReadDir(filepath.Join(f.root, dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			f.t.Fatal(err)
		}
		for _, e := range entries {
			got = append(got, dir+"/"+e.Name())
		}
	}
	slices.Sort(got)
	slices.Sort(rels)
	if !slices.Equal(got, rels) {
		f.t.Errorf("files are %v, want %v", got, rels)
	}
}

func (f *archiveFixture) pipeline(id string, between ...models.Node) *models.Pipeline {
	nodes := append([]models.Node{fileNode("src", models.NodeTypeSourceFile, f.source)}, between...)
	return chain(id, append(nodes, fileNode("out", models.NodeTypeSinkFile, map[string]any{"path": filepath.Join(f.dir, "out", id+".csv")}))...)
}

func TestAFileMovesOnceTheRunHasDeliveredIt(t *testing.T) {
	for name, tc := range map[string]struct{ remote, streamed bool }{
		"on this server": {}, "on this server, streamed": {streamed: true},
		"over sftp": {remote: true}, "over sftp, streamed": {remote: true, streamed: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newArchiveFixture(t, tc.remote, tc.streamed)
			f.put("done/orders_1.csv", 60) // an earlier delivery of that name

			for _, id := range []string{"first", "second"} {
				run, logs := f.run(t, f.pipeline(id))
				if run.Status != models.RunStatusSuccess {
					t.Fatalf("run %s\n%s", run.Status, logs)
				}
				if id == "first" {
					f.want("in/orders_1.csv", "done/orders_1.csv", "done/orders_2.csv")
				} else {
					f.want("done/orders_1.csv", "done/orders_1-"+run.ID+".csv", "done/orders_2.csv")
				}
				if !strings.Contains(logs, "Moved ") {
					t.Errorf("the log does not say the file moved:\n%s", logs)
				}
			}
		})
	}
}

func TestAFileStaysUntilAResumedRunDeliversIt(t *testing.T) {
	f := newArchiveFixture(t, false, false)
	blocked := f.localFile(t, "out", "in the way")
	run, logs := f.run(t, f.pipeline("p"))
	if run.Status != models.RunStatusFailed {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	f.want("in/orders_1.csv", "in/orders_2.csv")

	// A newer file arrives. The resumed run delivers the rows of the one
	// that was read, so that is the one to move.
	f.put("in/orders_3.csv", 1)
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	resumed, err := resumeAndWait(t, f.eng, run.ID, "")
	if err != nil || resumed.Status != models.RunStatusSuccess {
		t.Fatalf("resumed run %+v: %v", resumed, err)
	}
	f.want("in/orders_1.csv", "in/orders_3.csv", "done/orders_2.csv")
}

// A resumed run that reads again, or a retried node, may read another file
// than the first time.
func TestTheFileOfTheLastAttemptMoves(t *testing.T) {
	f := newArchiveFixture(t, false, false)
	r := NewRunner(f.st, nil, f.pipeline("p"), nil, nil, nil, nil, "", nil)
	if err := f.st.CreatePipeline(r.pipe); err != nil {
		t.Fatal(err)
	}
	before := &models.Run{ID: "before", PipelineID: "p", Status: models.RunStatusFailed}
	run := &models.Run{ID: "run", PipelineID: "p", Status: models.RunStatusRunning, ResumedFromRunID: "before"}
	for i, attempt := range []struct {
		run      *models.Run
		delivery string
	}{{before, ""}, {run, "in/orders_3.csv"}, {run, "in/orders_4.csv"}} {
		if r.run != attempt.run {
			r.run = attempt.run
			if err := f.st.CreateRun(r.run); err != nil {
				t.Fatal(err)
			}
		}
		if attempt.delivery != "" {
			f.put(attempt.delivery, 4-i)
		}
		_, done, err := r.openSourceFile(t.Context(), r.pipe.Nodes[0], f.source["path"].(string))
		if err != nil {
			t.Fatal(err)
		}
		done()
	}
	r.archiveFiles(t.Context())
	f.want("in/orders_1.csv", "in/orders_2.csv", "in/orders_3.csv", "done/orders_4.csv")
}

func TestAFileReplacedWhileTheRunWentOnStays(t *testing.T) {
	f := newArchiveFixture(t, false, false)
	run, logs := f.run(t, f.pipeline("p", models.Node{ID: "slow", Name: "slow", Type: models.NodeTypeCode, Config: map[string]any{
		"script": "open('" + f.root + "/in/orders_2.csv', 'w').write('file\\nnot read yet\\n')\noutput_data = {'columns': columns, 'rows': rows}",
	}}))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	f.want("in/orders_1.csv", "in/orders_2.csv")
	if !strings.Contains(logs, "it changed after this run read it") {
		t.Errorf("nothing says why the file stayed:\n%s", logs)
	}
}

func TestAFileThatCannotMoveDoesNotFailTheRun(t *testing.T) {
	f := newArchiveFixture(t, false, false)
	if err := os.WriteFile(filepath.Join(f.root, "done"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	run, logs := f.run(t, f.pipeline("p"))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if !strings.Contains(logs, "the next run may read it again") {
		t.Errorf("no warning:\n%s", logs)
	}
}

func TestAPreviewMovesNothing(t *testing.T) {
	for _, remote := range []bool{false, true} {
		f := newArchiveFixture(t, remote, false)
		preview, err := f.eng.PreviewPipeline(t.Context(), f.pipeline("p"), 10)
		if err != nil || preview.Error != "" {
			t.Fatalf("preview: %v %+v", err, preview)
		}
		f.want("in/orders_1.csv", "in/orders_2.csv")
	}
}

// Recovery runs before the server serves, so it moves nothing and says so.
func TestRecoverySaysTheFileWasNotMoved(t *testing.T) {
	f := newArchiveFixture(t, false, false)
	p := f.pipeline("p")
	if err := f.st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run := seedOrphanedRun(t, f.st, "p", "orphan", models.RunStatusRunning)
	appendRecoveryEvent(t, f.st, &models.RunEvent{RunID: run.ID, EventType: models.RunEventCreated,
		Payload: models.RunEventPayload{Status: models.RunStatusRunning, PipelineID: "p", StartedAt: run.StartedAt}})
	for _, id := range []string{"src", "out"} {
		appendRecoveryEvent(t, f.st, &models.RunEvent{RunID: run.ID, NodeID: id, Attempt: new(0), EventType: models.AttemptStarted,
			Payload: models.RunEventPayload{Status: models.RunStatusRunning, NodeRunID: id + "-nr"}})
		appendRecoveryEvent(t, f.st, &models.RunEvent{RunID: run.ID, NodeID: id, Attempt: new(0), EventType: models.AttemptCompleted,
			Payload: models.RunEventPayload{Status: models.RunStatusSuccess, NodeRunID: id + "-nr"}})
	}
	f.eng.RecoveryMinRunAge = 0 // the process of this run is dead already
	if _, err := f.eng.RecoverNonTerminalRuns(); err != nil {
		t.Fatal(err)
	}
	logs, err := f.st.GetLogs(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0].NodeID != "src" || !strings.Contains(logs[0].Message, "the next run may read it again") {
		t.Errorf("logs %+v", logs)
	}
	f.want("in/orders_1.csv", "in/orders_2.csv")
}

// writeOnlyEvents is a store as a remote worker sees it: it can add to a
// run's events and not read them.
type writeOnlyEvents struct{ store.Store }

func (writeOnlyEvents) ListEventsByRun(string) ([]models.RunEvent, error) {
	return nil, errors.New("not available on a worker")
}

func TestAWorkerThatCannotReadEventsMovesWhatItRead(t *testing.T) {
	f := newArchiveFixture(t, false, false)
	p := f.pipeline("p")
	if err := f.st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := NewRunner(writeOnlyEvents{f.st}, nil, p, nil, nil, nil, nil, "", nil).Execute()
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run %+v: %v", run, err)
	}
	f.want("in/orders_1.csv", "done/orders_2.csv")
}

func TestValidationOfAfterRead(t *testing.T) {
	for _, tc := range []struct {
		path  string
		after any
		want  string
	}{
		{"in/a.csv", map[string]any{"move_to": "done/"}, ""},
		{"in/a.csv", map[string]any{"move_to": "in/done"}, ""},
		{"in/${date}.csv", map[string]any{"move_to": "in/${date}"}, ""},
		{"in/a.csv", "done/", "must be an object"},
		{"in/a.csv", map[string]any{}, "must name the directory"},
		{"in/a.csv", map[string]any{"move_to": " "}, "must name the directory"},
		{"in/a.csv", map[string]any{"delete": true}, "after_read.delete is not supported"},
		{"in/a.csv", map[string]any{"move_to": "in/../../done"}, "'..' is not allowed"},
		{"in/a.csv", map[string]any{"move_to": "./in/"}, "is the directory the file is read from"},
	} {
		node := fileNode("src", models.NodeTypeSourceFile, map[string]any{"path": tc.path, "after_read": tc.after})
		var brief ValidationError
		validateNodeConfig(node, &brief)
		var detailed NodeValidationResult
		validateNodeConfigDetailed(node, &detailed)
		for _, got := range [][]string{brief.Errors, detailed.Errors} {
			if tc.want == "" && len(got) > 0 || tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want)) {
				t.Errorf("path %q, after_read %v: %q, want %q", tc.path, tc.after, got, tc.want)
			}
		}
	}

	group := models.Node{ID: "g", Name: "g", Type: models.NodeTypeGroup, Collect: models.CollectNone,
		Config: map[string]any{"map": map[string]any{"over": "x"}},
		Nodes: []models.Node{fileNode("src", models.NodeTypeSourceFile, map[string]any{
			"path": "in/a.csv", "after_read": map[string]any{"move_to": "done"}})}}
	if got := strings.Join(mappedGroupErrors(group), "; "); !strings.Contains(got, "its items would each move the file") {
		t.Errorf("a group whose items would each move the file: %q", got)
	}
}
