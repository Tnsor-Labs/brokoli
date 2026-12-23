package fetchers

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A read that stops at the page limit has not read everything, so it must
// not pass for one that has.
func TestPaginationThatDoesNotEndIsAnError(t *testing.T) {
	defer func(n int) { maxPaginationPages = n }(maxPaginationPages)
	maxPaginationPages = 3

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		next := fmt.Sprintf("http://%s/?n=%d", r.Host, requests)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, next))
		_, _ = fmt.Fprintf(w, `{"data":[{"id":%d}],"cursor":"c%d","next":%q}`, requests, requests, next)
	}))
	defer server.Close()

	for _, pagination := range []map[string]any{
		{"strategy": "offset", "page_size": float64(1)},
		{"strategy": "numbered"},
		{"strategy": "cursor", "cursor_path": "cursor", "cursor_param": "after"},
		{"strategy": "next_link", "next_path": "next"},
		{"strategy": "link_header"},
	} {
		requests = 0
		ds, err := (&RESTFetcher{}).Fetch(server.URL, map[string]any{"records": "data", "pagination": pagination})
		if err == nil || !strings.Contains(err.Error(), "did not end after 3 pages") {
			t.Errorf("%s: dataset %v, err = %v, want the page limit", pagination["strategy"], ds, err)
		}
		if requests != 3 {
			t.Errorf("%s: %d requests, want 3", pagination["strategy"], requests)
		}

		pagination["max_records"] = float64(2)
		ds, err = (&RESTFetcher{}).Fetch(server.URL, map[string]any{"records": "data", "pagination": pagination})
		if err != nil || len(ds.Rows) != 2 {
			t.Errorf("%s with max_records: dataset %v, err = %v, want 2 rows", pagination["strategy"], ds, err)
		}
	}
}

// A server that names the page just read as the next one would send it
// again until the page limit, and every copy would be read as new rows.
func TestPaginationRefusesAPageThatFollowsItself(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		next := "http://" + r.Host + "/last"
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, next))
		_, _ = fmt.Fprintf(w, `{"data":[{"id":1}],"cursor":"last","next":%q}`, next)
	}))
	defer server.Close()

	for _, pagination := range []map[string]any{
		{"strategy": "cursor", "cursor_path": "cursor", "cursor_param": "after"},
		{"strategy": "next_link", "next_path": "next"},
		{"strategy": "link_header"},
	} {
		requests = 0
		_, err := (&RESTFetcher{}).Fetch(server.URL, map[string]any{"records": "data", "pagination": pagination})
		if !errors.Is(err, errPageRepeats) {
			t.Errorf("%s: err = %v, want %v", pagination["strategy"], err, errPageRepeats)
		}
		if requests != 2 {
			t.Errorf("%s: %d requests, want 2", pagination["strategy"], requests)
		}
	}
}
