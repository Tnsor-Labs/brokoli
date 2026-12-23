//go:build !no_drivers && !no_bigquery

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	googlehttp "cloud.google.com/go/auth/httptransport"
	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

const bigQueryDefaultMaxBytes = int64(10 << 30)

// bigQueryProjectID is a Google Cloud project ID, optionally prefixed by a
// domain as older projects are ("example.com:project").
var bigQueryProjectID = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]*[a-z0-9]:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// bigQueryQuotaProject returns the URI's billing_project, the project that
// pays for and is charged quota for the jobs, or "" to bill the resource
// project. It becomes a request header, so it must look like a project ID.
func bigQueryQuotaProject(uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid BigQuery URI")
	}
	project := u.Query().Get("billing_project")
	if project != "" && !bigQueryProjectID.MatchString(project) {
		return "", fmt.Errorf("BigQuery billing_project %q is not a Google Cloud project ID", project)
	}
	return project, nil
}

// bigQueryClient opens a client for uri with the connection's settings.
//
// settings is the connection's extra document, resolved where the node runs
// by bigQuerySettings: a service-account key, or an object carrying one under
// "credentials" beside the other settings. It is passed here and nowhere
// else, so the key never enters a node's config, a log line or a work order
// (ADR-042 section 1). Empty settings mean the machine's own identity, which
// is refused where ambient identity is denied.
func bigQueryClient(ctx context.Context, uri string, auth googleAuth) (*bigquery.Client, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid BigQuery URI")
	}
	project := u.Hostname()
	if project == "" {
		return nil, fmt.Errorf("BigQuery URI has no project")
	}

	// Every request, and every token fetch, goes through the outbound policy.
	httpClient := netguard.Outbound().Client(30 * time.Minute)
	if endpoint := os.Getenv("BROKOLI_BIGQUERY_ENDPOINT"); endpoint != "" {
		// Test-only endpoint for the local emulator. The production path never
		// uses an endpoint from connection data, and the emulator has no auth.
		return bigquery.NewClient(ctx, project, option.WithHTTPClient(httpClient),
			option.WithEndpoint(endpoint), option.WithoutAuthentication())
	}

	creds, err := googleCredentials("BigQuery", auth, httpClient, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, err
	}
	// The credentials have to be applied to the HTTP client itself.
	// option.WithHTTPClient "takes precedent over all other supplied
	// options", so passing it beside WithAuthCredentials sent every request
	// without credentials. Google's authenticating transport is layered over
	// the outbound-policy transport instead, and that one client is all the
	// BigQuery client gets.
	// The billing project is a header on the authenticated client, where
	// Google's transport reads it as the quota project. It cannot be
	// option.WithQuotaProject: beside WithHTTPClient the library refuses to
	// build a client at all ("WithHTTPClient is incompatible with
	// QuotaProject"). An explicit billing_project takes precedence over a
	// quota project embedded in a service-account key.
	quotaProject, err := bigQueryQuotaProject(uri)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	if quotaProject != "" {
		headers.Set("X-Goog-User-Project", quotaProject)
	}
	authClient, err := googlehttp.NewClient(&googlehttp.Options{
		BaseRoundTripper: httpClient.Transport,
		Credentials:      creds,
		Headers:          headers,
	})
	if err != nil {
		return nil, fmt.Errorf("BigQuery authenticated client: %w", err)
	}
	authClient.Timeout = httpClient.Timeout
	opts := []option.ClientOption{option.WithHTTPClient(authClient)}
	if bigQueryAPIEndpoint != "" {
		opts = append(opts, option.WithEndpoint(bigQueryAPIEndpoint))
	}
	return bigquery.NewClient(ctx, project, opts...)
}

// bigQueryAPIEndpoint replaces BigQuery's API endpoint on the authenticated
// path. Tests only, to see the credentials a request carries; a connection
// cannot set it.
var bigQueryAPIEndpoint string

func bigQueryQueryConfig(client *bigquery.Client, uri, query string, config map[string]interface{}, settings string, args ...interface{}) (*bigquery.Query, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("invalid BigQuery URI: %w", err)
	}
	q := client.Query(query)
	q.UseLegacySQL = false
	// Positional parameters: the ? placeholders bindSQLParams wrote.
	for _, arg := range args {
		q.Parameters = append(q.Parameters, bigquery.QueryParameter{Value: arg})
	}
	q.MaxBytesBilled = bigQueryDefaultMaxBytes
	q.Labels = map[string]string{"brokoli": "true"}
	q.DefaultProjectID = u.Hostname()
	if dataset := strings.TrimPrefix(u.Path, "/"); dataset != "" {
		q.DefaultDatasetID = dataset
	}
	if value := u.Query().Get("location"); value != "" {
		q.Location = value
	}
	if value, ok := config["run_id"].(string); ok && value != "" {
		q.Labels["brokoli_run"] = bigQueryLabel(value)
	}
	if value, ok := config["node_id"].(string); ok && value != "" {
		q.Labels["brokoli_node"] = bigQueryLabel(value)
	}
	if settings != "" {
		var parsed map[string]interface{}
		if json.Unmarshal([]byte(settings), &parsed) == nil {
			if value, ok := parsed["maximum_bytes_billed"].(float64); ok && value >= 1 {
				q.MaxBytesBilled = int64(value)
			}
		}
	}
	return q, nil
}

// bigQueryLabel makes text fit for a label value. BigQuery refuses a job with
// any other character, and a node's ID may have them.
func bigQueryLabel(text string) string {
	label := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(text))
	return label[:min(len(label), 63)]
}

// DryRunBigQuery validates a query and returns its result schema without
// scanning or charging for data. The byte estimate is retained for the caller
// to apply a cost policy before the real query runs.
func DryRunBigQuery(ctx context.Context, uri, query string, config map[string]interface{}, auth googleAuth, args ...interface{}) (bigquery.Schema, int64, error) {
	client, err := bigQueryClient(ctx, uri, auth)
	if err != nil {
		return nil, 0, err
	}
	defer client.Close()
	q, err := bigQueryQueryConfig(client, uri, query, config, auth.settings, args...)
	if err != nil {
		return nil, 0, err
	}
	q.DryRun = true
	job, err := q.Run(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("BigQuery dry run: %w", err)
	}
	status := job.LastStatus()
	if status == nil {
		return nil, 0, fmt.Errorf("BigQuery dry run returned no status")
	}
	if err := status.Err(); err != nil {
		return nil, 0, fmt.Errorf("BigQuery dry run: %w", err)
	}
	if status.Statistics == nil {
		return nil, 0, fmt.Errorf("BigQuery dry run returned no statistics")
	}
	stats, ok := status.Statistics.Details.(*bigquery.QueryStatistics)
	if !ok || stats == nil {
		return nil, status.Statistics.TotalBytesProcessed, fmt.Errorf("BigQuery dry run returned no query schema")
	}
	return stats.Schema, stats.TotalBytesProcessed, nil
}

// bigQuerySourceSchema returns a query's column types and how many bytes it
// would read, without running it.
func bigQuerySourceSchema(ctx context.Context, uri, query string, config map[string]interface{}, auth googleAuth, args ...interface{}) (columnSchema, int64, error) {
	schema, bytesProcessed, err := DryRunBigQuery(ctx, uri, query, config, auth, args...)
	if err != nil {
		return nil, bytesProcessed, err
	}
	return bigQueryColumnSchema(schema), bytesProcessed, nil
}

func bigQueryColumnSchema(schema bigquery.Schema) columnSchema {
	out := make(columnSchema, len(schema))
	for _, field := range schema {
		ct := dbdialect.ColumnType{Nullable: !field.Required}
		switch strings.ToUpper(string(field.Type)) {
		case "STRING", "GEOGRAPHY", "JSON":
			ct.Class = dbdialect.TypeText
		case "BOOL", "BOOLEAN":
			ct.Class = dbdialect.TypeBool
		case "INT64", "INTEGER":
			ct.Class, ct.Bits = dbdialect.TypeInt, 64
		case "FLOAT64", "FLOAT":
			ct.Class, ct.Bits = dbdialect.TypeFloat, 64
		case "NUMERIC", "BIGNUMERIC":
			ct.Class = dbdialect.TypeDecimal
		case "BYTES":
			ct.Class = dbdialect.TypeBytes
		case "DATE":
			ct.Class = dbdialect.TypeDate
		case "TIME": // no class of its own, and not a timestamp
			ct.Class = dbdialect.TypeText
		case "DATETIME":
			ct.Class = dbdialect.TypeTimestamp
		case "TIMESTAMP":
			ct.Class = dbdialect.TypeTimestampTZ
		default:
			ct.Class = dbdialect.TypeUnknown
		}
		out[field.Name] = ct
	}
	return out
}

func bigQueryLoadSchema(data *common.DataSet) bigquery.Schema {
	fields := make(bigquery.Schema, 0, len(data.Columns))
	for _, name := range data.Columns {
		field := &bigquery.FieldSchema{Name: name, Type: bigquery.StringFieldType}
		for _, row := range data.Rows {
			value := row[name]
			if value == nil {
				continue
			}
			switch value.(type) {
			case int, int8, int16, int32, int64, uint8, uint16, uint32:
				field.Type = bigquery.IntegerFieldType
			case float32, float64:
				field.Type = bigquery.FloatFieldType
			case bool:
				field.Type = bigquery.BooleanFieldType
			case []byte:
				field.Type = bigquery.BytesFieldType
			case time.Time:
				field.Type = bigquery.TimestampFieldType
			}
			break
		}
		fields = append(fields, field)
	}
	return fields
}

// QueryBigQuery runs query and returns its whole result.
func QueryBigQuery(ctx context.Context, uri, query string, config map[string]interface{}, auth googleAuth, args ...interface{}) (*common.DataSet, error) {
	rows := []common.DataRow{}
	columns, err := streamBigQuery(ctx, uri, query, config, auth, args, func(batch *common.DataSet) error {
		rows = append(rows, batch.Rows...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &common.DataSet{Columns: columns, Rows: rows}, nil
}

// streamBigQuery runs query and hands its rows to emit in batches, then
// returns the column order. emit must not keep a batch: the next one reuses
// its slice.
func streamBigQuery(ctx context.Context, uri, query string, config map[string]interface{}, auth googleAuth, args []interface{}, emit func(*common.DataSet) error) ([]string, error) {
	client, err := bigQueryClient(ctx, uri, auth)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	q, err := bigQueryQueryConfig(client, uri, query, config, auth.settings, args...)
	if err != nil {
		return nil, err
	}
	it, err := q.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("BigQuery query: %w", err)
	}
	batch := &common.DataSet{Rows: make([]common.DataRow, 0, streamBatchRows)}
	flush := func() error {
		if len(batch.Rows) == 0 {
			return nil
		}
		err := emit(batch)
		batch.Rows = batch.Rows[:0]
		return err
	}
	var schema bigquery.Schema
	for {
		var values []bigquery.Value
		err := it.Next(&values)
		if err != nil && err != iterator.Done {
			return nil, fmt.Errorf("BigQuery rows: %w", err)
		}
		if schema == nil {
			// Asked for only now: the iterator may learn it with the first row.
			schema = it.Schema
			if len(schema) == 0 {
				schema, _, _ = DryRunBigQuery(ctx, uri, query, config, auth, args...)
			}
			if len(schema) == 0 {
				schema = positionalSchema(len(values))
			}
			for _, field := range schema {
				batch.Columns = append(batch.Columns, field.Name)
			}
		}
		if err == iterator.Done {
			return batch.Columns, flush()
		}
		batch.Rows = append(batch.Rows, bigQueryRow(values, schema))
		if len(batch.Rows) == streamBatchRows {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
}

// positionalSchema names the columns of a result that came without names.
func positionalSchema(width int) bigquery.Schema {
	schema := make(bigquery.Schema, width)
	for i := range schema {
		schema[i] = &bigquery.FieldSchema{Name: fmt.Sprintf("column_%d", i+1)}
	}
	return schema
}

func bigQueryRow(values []bigquery.Value, schema bigquery.Schema) common.DataRow {
	row := make(common.DataRow, len(schema))
	for i, field := range schema {
		if i < len(values) {
			row[field.Name] = bigQueryValue(values[i], field)
		}
	}
	return row
}

// bigQueryValue turns a value of the BigQuery client into what the other
// databases' drivers give for the same type. The client's own types would
// not do: a NUMERIC is a *big.Rat, whose text is the fraction 5/4.
func bigQueryValue(v bigquery.Value, field *bigquery.FieldSchema) interface{} {
	switch v := v.(type) {
	case *big.Rat:
		text := bigquery.BigNumericString(v) // exact: NUMERIC has fewer digits
		return decodeDecimalText(strings.TrimSuffix(strings.TrimRight(text, "0"), "."))
	case civil.Date:
		return v.In(time.UTC)
	case civil.DateTime:
		return v.In(time.UTC)
	case civil.Time:
		return v.String()
	case *bigquery.IntervalValue:
		return v.String()
	case *bigquery.RangeValue:
		return map[string]interface{}{"start": bigQueryValue(v.Start, field), "end": bigQueryValue(v.End, field)}
	case []bigquery.Value:
		if !field.Repeated {
			return map[string]interface{}(bigQueryRow(v, field.Schema))
		}
		one := *field
		one.Repeated = false
		items := make([]interface{}, len(v))
		for i, item := range v {
			items[i] = bigQueryValue(item, &one)
		}
		return items
	}
	return v
}

// CheckBigQueryConnection runs SELECT 1 with the connection's settings. For
// auth_method "oidc" it takes a token from tokens with req, so a connection
// test exercises the same federation a run does.
func CheckBigQueryConnection(ctx context.Context, uri string, config map[string]interface{}, settings string, tokens identity.TokenSource, req identity.TokenRequest) error {
	auth := googleAuth{settings: settings, tokens: tokens, request: req}
	client, err := bigQueryClient(ctx, uri, auth)
	if err != nil {
		return err
	}
	defer client.Close()
	q, err := bigQueryQueryConfig(client, uri, "SELECT 1", config, auth.settings)
	if err != nil {
		return err
	}
	job, err := q.Run(ctx)
	if err != nil {
		return fmt.Errorf("BigQuery connection test: %w", err)
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return fmt.Errorf("BigQuery connection test: %w", err)
	}
	return status.Err()
}

func LoadBigQuery(ctx context.Context, uri, table, mode string, data *common.DataSet, config map[string]interface{}, auth googleAuth) error {
	if strings.EqualFold(strings.TrimSpace(mode), ModeUpsert) {
		return fmt.Errorf("BigQuery does not support upsert in this build")
	}
	u, err := url.Parse(uri)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("invalid BigQuery URI")
	}
	dataset := strings.TrimPrefix(u.Path, "/")
	if dataset == "" {
		return fmt.Errorf("BigQuery URI has no dataset")
	}
	client, err := bigQueryClient(ctx, uri, auth)
	if err != nil {
		return err
	}
	defer client.Close()

	reader, writer := io.Pipe()
	defer reader.Close() // ends the encoder if the load stops early
	go func() {
		enc := json.NewEncoder(writer)
		for _, row := range data.Rows {
			if err := enc.Encode(row); err != nil {
				_ = writer.CloseWithError(err)
				return
			}
		}
		_ = writer.Close()
	}()
	source := bigquery.NewReaderSource(reader)
	source.SourceFormat = bigquery.JSON
	source.Schema = bigQueryLoadSchema(data)
	loader := client.Dataset(dataset).Table(table).LoaderFrom(source)
	loader.CreateDisposition = bigquery.CreateIfNeeded
	loader.WriteDisposition = bigquery.WriteAppend
	if strings.EqualFold(strings.TrimSpace(mode), ModeOverwrite) || strings.EqualFold(strings.TrimSpace(mode), "replace") {
		loader.WriteDisposition = bigquery.WriteTruncateData
	}
	loader.Labels = map[string]string{"brokoli": "true"}
	loader.Location = u.Query().Get("location")
	if value, ok := config["run_id"].(string); ok && value != "" {
		loader.Labels["brokoli_run"] = bigQueryLabel(value)
	}
	job, err := loader.Run(ctx)
	if err != nil {
		return fmt.Errorf("BigQuery load: %w", err)
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return fmt.Errorf("BigQuery load wait: %w", err)
	}
	if status.Err() != nil {
		return fmt.Errorf("BigQuery load: %w", status.Err())
	}
	return nil
}
