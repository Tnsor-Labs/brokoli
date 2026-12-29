package fetchers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"rows":[{"asked":%q}],"last":true,"pages":9}`, r.URL.String())
	}))
	defer server.Close()

	for _, c := range []struct {
		name       string
		pagination map[string]any
		page       PageRequest
		asked      string
		count      PageCount
	}{
		{"the source, with the page's parameters", nil,
			PageRequest{Params: map[string]string{"page": "3"}, Number: 3}, "/?page=3&size=50", UnknownPageCount},
		{"the page's own address", nil,
			PageRequest{URL: server.URL + "/next", Number: 2}, "/next?size=50", UnknownPageCount},
		{"a number of pages", map[string]any{"strategy": "numbered", "total_pages_path": "pages"},
			PageRequest{Number: 2}, "/?size=50", 9},
		{"the last page", map[string]any{"strategy": "offset", "end_flag": "last"},
			PageRequest{Number: 4}, "/?size=50", 4},
		{"a field of the other strategy", map[string]any{"strategy": "offset", "total_pages_path": "pages"},
			PageRequest{Number: 4}, "/?size=50", UnknownPageCount},
		{"a path that is not there", map[string]any{"strategy": "numbered", "total_pages_path": "meta.pages"},
			PageRequest{Number: 4}, "/?size=50", UnknownPageCount},
	} {
		page, err := (&RESTFetcher{}).FetchPage(t.Context(), server.URL+"/", map[string]any{
			"records": "rows", "params": map[string]any{"size": "50"}, "pagination": c.pagination,
		}, c.page)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := page.Data.Rows[0]["asked"]; got != c.asked || page.Count != c.count {
			t.Errorf("%s: asked for %v, count %d, want %s and %d", c.name, got, page.Count, c.asked, c.count)
		}
	}
}
