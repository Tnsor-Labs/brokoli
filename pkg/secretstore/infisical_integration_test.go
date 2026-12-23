package secretstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/secretstore"
	"github.com/Tnsor-Labs/brokoli/pkg/secretstore/secretstoretest"
)

// Against a real Infisical server; see secretstoretest.NeedInfisical.
func TestInfisicalServerReads(t *testing.T) {
	inf := secretstoretest.NeedInfisical(t)
	t.Cleanup(netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true}))
	inf.Folder("warehouse")
	inf.Create("/", "ROOT", "at the root")
	inf.Create("/warehouse", "PASSWORD", "first")
	inf.Update("/warehouse", "PASSWORD", "second")
	inf.Create("/warehouse", "DSN", "loader:${PASSWORD}")

	ctx := context.Background()
	settings := secretstore.Settings{"address": inf.Addr, "project_id": inf.ProjectID, "environment": "prod"}
	id := secretstore.Identity{Method: secretstore.AuthToken, Token: inf.ClientSecret,
		Settings: secretstore.Settings{"client_id": inf.ClientID}}
	st, err := secretstore.Infisical().Open(ctx, settings, id)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ path, version, want, wantVersion string }{
		{"ROOT", "", "at the root", "1"},
		{"warehouse/PASSWORD", "", "second", "2"},
		{"warehouse/PASSWORD", "1", "first", "1"},
		{"warehouse/DSN", "", "loader:second", "1"},
	} {
		sec, err := st.Get(ctx, tc.path, tc.version)
		if err != nil || string(sec.Value) != tc.want || sec.Version != tc.wantVersion || sec.Fields != nil {
			t.Errorf("%s version %q: %+v %v, want %q", tc.path, tc.version, sec, err, tc.want)
		}
	}
	for _, tc := range []struct{ path, version string }{
		{"warehouse/MISSING", ""}, {"nowhere/PASSWORD", ""}, {"warehouse/PASSWORD", "9"},
	} {
		if _, err := st.Get(ctx, tc.path, tc.version); !errors.Is(err, secretstore.ErrNotFound) {
			t.Errorf("%s version %q: %v, want not found", tc.path, tc.version, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	id.Token = "wrong"
	_, err = secretstore.Infisical().Open(ctx, settings, id)
	if !errors.Is(err, secretstore.ErrPermission) || !strings.Contains(err.Error(), "Invalid credentials") {
		t.Errorf("a wrong client secret: %v", err)
	}
}

// An identity reads only the projects it belongs to.
func TestInfisicalServerRefusesAnotherProject(t *testing.T) {
	mine, other := secretstoretest.NeedInfisical(t), secretstoretest.NeedInfisical(t)
	t.Cleanup(netguard.SetOutboundForTesting(netguard.Policy{AllowLoopback: true}))
	other.Create("/", "PASSWORD", "not for you")

	ctx := context.Background()
	st, err := secretstore.Infisical().Open(ctx,
		secretstore.Settings{"address": mine.Addr, "project_id": other.ProjectID, "environment": "prod"},
		secretstore.Identity{Method: secretstore.AuthToken, Token: mine.ClientSecret,
			Settings: secretstore.Settings{"client_id": mine.ClientID}})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if sec, err := st.Get(ctx, "PASSWORD", ""); !errors.Is(err, secretstore.ErrPermission) || sec.Value != nil {
		t.Fatalf("%+v %v, want permission denied", sec, err)
	}
}
