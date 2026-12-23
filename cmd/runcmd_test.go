package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// runServer answers for one run: each poll of the run gets the next status,
// and the last one repeats.
func runServer(t *testing.T, statuses []string, logs func(poll int) string) string {
	t.Helper()
	defer func(d time.Duration) { t.Cleanup(func() { runPollInterval = d }) }(runPollInterval)
	runPollInterval = time.Millisecond
	poll := 0
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/runs/r1", func(w http.ResponseWriter, _ *http.Request) {
		status := statuses[min(poll, len(statuses)-1)]
		poll++
		if status == "404" || status == "502" || status == "403" {
			var code int
			_, _ = fmt.Sscan(status, &code)
			http.Error(w, "no", code)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"r1","status":%q,"error":"boom"}`, status)
	})
	mux.HandleFunc("GET /api/runs/r1/logs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, logs(poll))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

func TestWaitForRunFollowsTheLog(t *testing.T) {
	line := func(second int, node, message string) string {
		return fmt.Sprintf(`{"node_id":%q,"level":"info","message":%q,"timestamp":"2026-01-02T03:04:%02dZ"}`, node, message, second)
	}
	url := runServer(t, []string{"404", "running", "502", "running", "success"}, func(poll int) string {
		switch poll {
		case 2:
			return "[" + line(1, "a", "first") + "," + line(9, "a", "third") + "]"
		default:
			// A line from another machine arrives late, with an earlier time.
			return "[" + line(1, "a", "first") + "," + line(5, "b", "second") + "," + line(9, "a", "third") + "," + line(10, "", "last") + "]"
		}
	})
	var out strings.Builder
	if err := waitForRun(t.Context(), &out, url, "", "r1", true); err != nil {
		t.Fatal(err)
	}
	var got []string
	for l := range strings.Lines(out.String()) {
		if _, after, ok := strings.Cut(l, "info    "); ok {
			got = append(got, strings.TrimSpace(after))
		}
	}
	if want := "[a] first|[a] third|[b] second|last"; strings.Join(got, "|") != want {
		t.Errorf("printed %q, want %q", strings.Join(got, "|"), want)
	}
}

func TestWaitForRunReportsHowTheRunEnded(t *testing.T) {
	for status, want := range map[string]string{
		"failed":    "run failed: boom",
		"cancelled": "run was cancelled",
		"blocked":   "run blocked: boom",
		"403":       "read run r1: HTTP 403: no",
	} {
		err := waitForRun(t.Context(), &strings.Builder{}, runServer(t, []string{"running", status}, nil), "", "r1", false)
		if err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", status, err, want)
		}
	}
}

func TestWaitForRunStopsAtTheTimeout(t *testing.T) {
	late := errors.New("no result after 1s")
	ctx, cancel := context.WithTimeoutCause(t.Context(), 30*time.Millisecond, late)
	defer cancel()
	err := waitForRun(ctx, &strings.Builder{}, runServer(t, []string{"running"}, nil), "", "r1", false)
	if !errors.Is(err, late) {
		t.Errorf("err = %v, want %v", err, late)
	}
}
