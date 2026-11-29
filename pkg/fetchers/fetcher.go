package fetchers

import (
	"context"
	"errors"
	"sort"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

var (
	ErrUnsupportedSourceType = errors.New("unsupported source type")
)

// fetcherFactories is the registered source_api source types. A source_type
// with no entry here is unsupported, and pipeline validation rejects it up
// front (see engine.validate) rather than letting the run fail mid-flight.
var fetcherFactories = map[string]func() Fetcher{
	"rest": func() Fetcher { return &RESTFetcher{} },
}

type Fetcher interface {
	Fetch(source string, options map[string]interface{}) (*common.DataSet, error)
}

// ContextFetcher is a Fetcher that can be bounded by a context. The engine
// uses it when a fetcher offers it, so a node's deadline reaches the
// request; a Fetcher without it still works, without that bound.
type ContextFetcher interface {
	FetchContext(ctx context.Context, source string, options map[string]interface{}) (*common.DataSet, error)
}

func GetFetcher(sourceType string) (Fetcher, error) {
	if factory, ok := fetcherFactories[sourceType]; ok {
		return factory(), nil
	}
	return nil, ErrUnsupportedSourceType
}

// SupportedSourceTypes returns the registered source_api source types, sorted,
// so validation and error messages can name exactly what is available.
func SupportedSourceTypes() []string {
	types := make([]string, 0, len(fetcherFactories))
	for t := range fetcherFactories {
		types = append(types, t)
	}
	sort.Strings(types)
	return types
}

// SourceTypeSupported reports whether a fetcher is registered for sourceType.
func SourceTypeSupported(sourceType string) bool {
	_, ok := fetcherFactories[sourceType]
	return ok
}
