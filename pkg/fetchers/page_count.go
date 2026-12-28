package fetchers

import "github.com/Tnsor-Labs/brokoli/pkg/common"

// PageCount is how many pages a source has, as far as the page that was read
// last tells.
type PageCount int

// UnknownPageCount is the count of a page that does not tell. The first page
// with no records is the end then.
const UnknownPageCount PageCount = -1

// Reached reports whether read pages are all there are.
func (c PageCount) Reached(read int) bool {
	return c != UnknownPageCount && read >= int(c)
}

// Batch is how many pages to read at once after read of them: up to limit, and
// none past the last.
func (c PageCount) Batch(limit, read int) int {
	if c == UnknownPageCount {
		return limit
	}
	return min(limit, int(c)-read)
}

// TellsPageCount reports whether the pages of a source can tell their count.
func TellsPageCount(pagination map[string]any) bool {
	return pageCountPath(pagination) != ""
}

// pageCountPath is where a page tells it: "end_flag" is true on the last one,
// and "total_pages_path" is the count itself.
func pageCountPath(pagination map[string]any) string {
	key := ""
	switch pagination["strategy"] {
	case "offset":
		key = "end_flag"
	case "numbered":
		key = "total_pages_path"
	}
	path, _ := pagination[key].(string)
	return path
}

// readPageCount reads the count from the body of page number. Pages are
// numbered from 1 in the order they are read, whatever the source calls them.
func readPageCount(pagination map[string]any, body []byte, number int) PageCount {
	path := pageCountPath(pagination)
	if path == "" {
		return UnknownPageCount
	}
	root, err := common.DecodeJSONValue(body)
	if err != nil {
		return UnknownPageCount
	}
	value, ok := common.ExtractPath(root, path)
	if !ok {
		return UnknownPageCount
	}
	if last, isFlag := value.(bool); isFlag && last && pagination["strategy"] == "offset" {
		return PageCount(number)
	}
	if total, isNumber := toFloat(value); isNumber && total >= 0 && pagination["strategy"] == "numbered" {
		return PageCount(total)
	}
	return UnknownPageCount
}
