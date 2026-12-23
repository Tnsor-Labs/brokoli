package engine

import "strings"

func isBigQueryURI(uri string) bool {
	return strings.HasPrefix(uri, "bigquery://")
}
