package store

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func TestPostgresJSONReplacesOnlyTheZeroByte(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"x\u0000y"}`:   `{"a":"x\ufffdy"}`,
		`{"a":"\\u0000"}`:    `{"a":"\\u0000"}`,
		`{"a":"\\\u0000"}`:   `{"a":"\\\ufffd"}`,
		`{"a\u0000":"\u00"}`: `{"a\ufffd":"\u00"}`,
		`\u0000\`:            `\ufffd\`,
	} {
		if got := postgresJSON(in); got != want {
			t.Errorf("%s became %s, want %s", in, got, want)
		}
	}
	parts := []string{"\x00", `\`, `u0000`, `"`, "é", "\n", "x"}
	for range 20000 {
		var text strings.Builder
		for range rand.IntN(8) {
			text.WriteString(parts[rand.IntN(len(parts))])
		}
		doc, err := json.Marshal(text.String())
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if err := json.Unmarshal([]byte(postgresJSON(string(doc))), &got); err != nil || got != postgresText(text.String()) {
			t.Fatalf("%q came back as %q, %v", text.String(), got, err)
		}
	}
}

func TestPostgresArgumentsHaveNoZeroByte(t *testing.T) {
	text := "a\x00"
	for _, v := range []any{text, &text, sql.NullString{String: text, Valid: true}, jsonText(`"\u0000"`), []byte(text), (*string)(nil), 7} {
		arg := driver.NamedValue{Value: v}
		if err := (textConn{}).CheckNamedValue(&arg); err != nil {
			t.Fatal(err)
		}
		var want any
		switch v := v.(type) {
		case string, *string:
			if want = "a\uFFFD"; v == (*string)(nil) {
				want = v
			}
		case sql.NullString:
			want = sql.NullString{String: "a\uFFFD", Valid: true}
		case jsonText:
			want = `"\ufffd"`
		default: // bytes are for a BYTEA, which holds every byte
			want = v
		}
		if !reflect.DeepEqual(arg.Value, want) {
			t.Errorf("%T: %#v, want %#v", v, arg.Value, want)
		}
	}
}

// What a run hands to the store can have a zero byte anywhere: a binary column
// in a preview, a line that a script printed, the message of an error.
func TestPostgresStoresWhatHasAZeroByte(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	s, err := NewPostgresStore(uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	id := saveRunWithZeroBytes(t, s)
	if run, err := s.GetRun(id); err != nil || run.Status != models.RunStatusFailed || run.Error != "bad \uFFFD value" {
		t.Errorf("the run is %+v, %v", run, err)
	}
	if logs, err := s.GetLogs(id); err != nil || len(logs) != 1 || logs[0].Message != "one\uFFFD\\u0000" {
		t.Errorf("the log is %+v, %v", logs, err)
	}
	preview, err := s.GetNodePreview(id, "n")
	if err != nil || len(preview.Rows) != 1 || preview.Columns[0] != "b\uFFFD" || preview.Rows[0]["b\uFFFD"] != "\uFFFD\uFFFD\uFFFD" || preview.Rows[0]["text"] != `\u0000` {
		t.Errorf("the preview is %+v, %v", preview, err)
	}
	if profile, _, _, err := s.GetNodeProfile(id, "n"); err != nil || !strings.Contains(profile, "\uFFFD") {
		t.Errorf("the profile is %s, %v", profile, err)
	}

	metadata := map[string]string{"k": "a\x00b"}
	if err := s.AppendLogs([]*models.LogEntry{{RunID: id, Level: models.LogLevelInfo, Message: "two\x00", Metadata: metadata, Timestamp: time.Now()}}); err != nil {
		t.Errorf("several log lines: %v", err)
	}
	if err := s.SaveNodeProvenance(&models.NodeProvenance{RunID: id, NodeID: "n", Output: &models.DatasetFact{Node: "a\x00b"}}); err != nil {
		t.Errorf("provenance: %v", err)
	}
}

func saveRunWithZeroBytes(t *testing.T, s Store) string {
	t.Helper()
	now := time.Now().UTC()
	id := common.NewID()
	if err := s.CreatePipeline(&models.Pipeline{ID: id, Name: id, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.DeletePipeline(id) })
	run := &models.Run{ID: id, PipelineID: id, Status: models.RunStatusRunning, StartedAt: &now}
	if err := s.CreateRun(run); err != nil {
		t.Fatal(err)
	}
	run.Status, run.Error, run.FinishedAt = models.RunStatusFailed, "bad \x00 value", &now
	if err := s.UpdateRun(run); err != nil {
		t.Errorf("the end of the run: %v", err)
	}
	if err := s.AppendLog(&models.LogEntry{RunID: id, Level: models.LogLevelInfo, Message: `one` + "\x00" + `\u0000`, Timestamp: now}); err != nil {
		t.Errorf("a log line: %v", err)
	}
	if err := s.AppendEvent(&models.RunEvent{RunID: id, EventType: models.RunEventTerminal, Payload: models.RunEventPayload{Error: "bad \x00 value"}}); err != nil {
		t.Errorf("an event: %v", err)
	}
	if err := s.SaveNodePreview(id, "n", NodePreview{Columns: []string{"b\x00"}, Rows: []common.DataRow{{"b\x00": common.Binary("\xff\x00\xaa"), "text": `\u0000`}}}); err != nil {
		t.Errorf("a preview: %v", err)
	}
	if err := s.SaveNodeProfile(id, "n", `{"min_val":"\u0000"}`, `{"columns":["\u0000"]}`, `["\u0000"]`); err != nil {
		t.Errorf("a profile: %v", err)
	}
	return id
}
