package fetchers

import (
	"errors"
	"testing"
)

func TestRegistrySupportedSourceTypes(t *testing.T) {
	// rest is registered and resolves to a usable fetcher.
	f, err := GetFetcher("rest")
	if err != nil || f == nil {
		t.Fatalf("GetFetcher(rest) = %v, %v", f, err)
	}
	if !SourceTypeSupported("rest") {
		t.Fatalf("SourceTypeSupported(rest) = false")
	}

	// An unregistered type is unsupported, with the sentinel error.
	if _, err := GetFetcher("graphql"); !errors.Is(err, ErrUnsupportedSourceType) {
		t.Fatalf("GetFetcher(graphql) err = %v, want ErrUnsupportedSourceType", err)
	}
	if SourceTypeSupported("graphql") {
		t.Fatalf("SourceTypeSupported(graphql) = true")
	}

	// SupportedSourceTypes names exactly what is available, sorted.
	got := SupportedSourceTypes()
	if len(got) != 1 || got[0] != "rest" {
		t.Fatalf("SupportedSourceTypes() = %v, want [rest]", got)
	}
}
