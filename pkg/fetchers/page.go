package fetchers

import (
	"context"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// PageFetcher reads one page of a paginated source. The worker that gets a page
// uses it, so it does not need the loop that decides which pages there are.
type PageFetcher interface {
	FetchPage(ctx context.Context, source string, options map[string]any, page PageRequest) (Page, error)
}

// PageRequest is the page to read.
type PageRequest struct {
	// URL is the page's own, or empty for the one of the source.
	URL string
	// Params are added to the ones in the options.
	Params map[string]string
	// Number is the place of the page in the order they are read, from 1.
	Number int
}

// Page is what was read.
type Page struct {
	Data  *common.DataSet
	Count PageCount
}
