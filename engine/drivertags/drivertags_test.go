// Package drivertags tests the driver build tags (docs/build-tags.md) from
// outside the engine, whose own tests need every driver to compile. CI runs
// it with and without -tags no_drivers.
package drivertags

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// refusal is what an omitted driver answers, whatever asks for it.
const refusal = "is not supported by this build"

func check(t *testing.T, what string, err error, wantOmitted bool) {
	t.Helper()
	if omitted := err != nil && strings.Contains(err.Error(), refusal); omitted != wantOmitted {
		t.Errorf("%s: %v; want refused as left out = %v", what, err, wantOmitted)
	}
}

func TestDatabaseDrivers(t *testing.T) {
	for uri, optional := range map[string]bool{
		"postgres://u:p@h/d":                    false,
		"mysql://u:p@h/d":                       false,
		"sqlite:///tmp/x.db":                    false,
		"clickhouse://u:p@h/d":                  true,
		"oracle://u:p@h/d":                      true,
		"sqlserver://u:p@h?database=d":          true,
		"snowflake://u:p@account/d/s":           true,
		"databricks://token:x@h.example/sql/v1": true,
	} {
		_, _, err := engine.DetectDriver(uri)
		scheme, _, _ := strings.Cut(uri, ":")
		check(t, scheme, err, optional && driversOmitted)
		if err != nil && strings.Contains(err.Error(), uri) {
			t.Errorf("%s: the error quotes the URI, which carries a password", scheme)
		}
	}
}

func TestGoogleAndAzureClients(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Settings each client refuses before it dials.
	check(t, "bigquery", engine.CheckBigQueryConnection(ctx, "bigquery://", nil, "", nil, identity.TokenRequest{}), driversOmitted)
	check(t, "gcs", engine.TestGCSConnection(ctx, "{}", nil, identity.TokenRequest{}), driversOmitted)
	check(t, "azure_blob", engine.TestAzureBlobConnection(ctx, map[string]interface{}{}), driversOmitted)
}

// A node pinned to an omitted source fails its run with the same words.
func TestARunNamesTheOmittedDriver(t *testing.T) {
	if !driversOmitted {
		t.Skip("every driver is in this build")
	}
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := engine.NewEngine(st)
	defer eng.Close(context.Background())
	for scheme, uri := range map[string]string{
		"oracle":    "oracle://u:p@127.0.0.1/d",
		"snowflake": "snowflake://u:p@account/d/s",
		"bigquery":  "bigquery://my-project/ds",
	} {
		t.Run(scheme, func(t *testing.T) {
			now := time.Now().UTC()
			p := &models.Pipeline{
				ID: "p-" + scheme, Name: scheme, Enabled: true, CreatedAt: now, UpdatedAt: now,
				Nodes: []models.Node{{
					ID: "read", Name: "read", Type: models.NodeTypeSourceDB,
					Config: map[string]interface{}{"uri": uri, "query": "SELECT 1"},
				}},
			}
			if err := st.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			run, err := eng.RunPipeline(p.ID)
			if run == nil {
				t.Fatalf("no run: %v", err)
			}
			if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, `"`+scheme+`" `+refusal) {
				t.Errorf("status %s, error %q", run.Status, run.Error)
			}
		})
	}
}
