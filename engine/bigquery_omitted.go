//go:build no_drivers || no_bigquery

package engine

import (
	"context"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
)

var errNoBigQuery = errDriverOmitted("bigquery")

// QueryBigQuery reports that this build has no BigQuery client.
func QueryBigQuery(context.Context, string, string, map[string]interface{}, googleAuth, ...interface{}) (*common.DataSet, error) {
	return nil, errNoBigQuery
}

func bigQuerySourceSchema(context.Context, string, string, map[string]interface{}, googleAuth, ...interface{}) (columnSchema, int64, error) {
	return nil, 0, errNoBigQuery
}

func streamBigQuery(context.Context, string, string, map[string]interface{}, googleAuth, []interface{}, func(*common.DataSet) error) ([]string, error) {
	return nil, errNoBigQuery
}

// LoadBigQuery reports that this build has no BigQuery client.
func LoadBigQuery(context.Context, string, string, string, *common.DataSet, map[string]interface{}, googleAuth) error {
	return errNoBigQuery
}

// CheckBigQueryConnection reports that this build has no BigQuery client.
func CheckBigQueryConnection(context.Context, string, map[string]interface{}, string, identity.TokenSource, identity.TokenRequest) error {
	return errNoBigQuery
}
