package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

const catchUpDir, catchUpPort = "BROKOLI_TEST_CATCH_UP_DIR", "BROKOLI_TEST_CATCH_UP_PORT"

// Not a test of its own: the server TestAMissedRunReadsItsSecrets starts.
func TestServeAllProcess(t *testing.T) {
	dir := os.Getenv(catchUpDir)
	if dir == "" {
		t.Skip("run by the test that needs a server process")
	}
	rootCmd.SetArgs([]string{"serve", "--db", filepath.Join(dir, "brokoli.db"), "--host", "127.0.0.1", "--port", os.Getenv(catchUpPort)})
	if err := rootCmd.Execute(); err != nil {
		t.Fatal(err)
	}
}

// A run that was missed while the server was down starts with the server. It
// used to start before the key was loaded, and sent the encrypted password.
func TestAMissedRunReadsItsSecrets(t *testing.T) {
	asked := make(chan string, 16)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, _ := r.BasicAuth()
		asked <- password
		_, _ = w.Write([]byte(`[{"id":1}]`))
	}))
	defer source.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "brokoli.db")
	st, err := storetest.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.LoadOrCreateKey(encryptionKeyPath(path))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := (&crypto.Config{Key: key}).Encrypt("open sesame")
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.CreateConnection(&models.Connection{ID: "c", ConnID: "api", Type: models.ConnTypeHTTP, Host: "127.0.0.1", Login: "ada", Password: sealed, WorkspaceID: models.DefaultWorkspaceID}))
	must(st.CreatePipeline(&models.Pipeline{
		ID: "p", Name: "missed", Enabled: true, Schedule: "*/5 * * * *", WorkspaceID: models.DefaultWorkspaceID,
		Nodes: []models.Node{{ID: "read", Type: models.NodeTypeSourceAPI, Name: "read", Config: map[string]any{"conn_id": "api", "url": source.URL + "/rows"}}},
	}))
	before := time.Now().Add(-time.Hour).UTC()
	must(st.CreateRun(&models.Run{ID: "earlier", PipelineID: "p", Status: models.RunStatusSuccess, StartedAt: &before, FinishedAt: &before}))
	must(st.Close())

	var log bytes.Buffer
	server := exec.Command(os.Args[0], "-test.run=^TestServeAllProcess$", "-test.v")
	server.Env = append(os.Environ(), catchUpDir+"="+dir, catchUpPort+"="+strconv.Itoa(freePort(t)), "HOME="+dir, "BROKOLI_OUTBOUND_ALLOW_LOOPBACK=1", "BROKOLI_JWT_SECRET=a-secret-for-this-test-0123456789abcdef")
	server.Dir, server.Stdout, server.Stderr = dir, &log, &log
	must(server.Start())
	defer func() {
		_ = server.Process.Kill()
		_ = server.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	}()

	select {
	case password := <-asked:
		if password != "open sesame" {
			t.Fatalf("the source was asked with the password %q", password)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the missed run never asked its source")
	}
}
