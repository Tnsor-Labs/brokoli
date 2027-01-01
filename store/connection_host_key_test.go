package store

import (
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// #651: every way of reading a connection returns its host key settings.
func TestConnectionHostKeyRoundTrips(t *testing.T) {
	for name, s := range intervalTestStores(t) {
		t.Run(name, func(t *testing.T) {
			id := common.NewID()
			slug, ws := "hk-"+id[:8], "ws-"+id[:8]
			now := time.Now().UTC().Truncate(time.Second)
			c := &models.Connection{
				ID: id, ConnID: slug, Type: models.ConnTypeSFTP, WorkspaceID: ws,
				HostKey: "SHA256:abc", CreatedAt: now, UpdatedAt: now,
			}
			if err := s.CreateConnection(c); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.DeleteConnectionIn(ws, slug) })

			check := func(want models.Connection) {
				t.Helper()
				reads := map[string]func() ([]models.Connection, error){
					"GetConnection": func() ([]models.Connection, error) {
						c, err := s.GetConnection(slug)
						if err != nil {
							return nil, err
						}
						return []models.Connection{*c}, nil
					},
					"GetConnectionIn": func() ([]models.Connection, error) {
						c, err := s.GetConnectionIn(ws, slug)
						if err != nil {
							return nil, err
						}
						return []models.Connection{*c}, nil
					},
					"ListConnections":            s.ListConnections,
					"ListConnectionsByWorkspace": func() ([]models.Connection, error) { return s.ListConnectionsByWorkspace(ws) },
					"ListConnectionsByWorkspacePaged": func() ([]models.Connection, error) {
						conns, _, err := s.ListConnectionsByWorkspacePaged(ws, 10, 0)
						return conns, err
					},
				}
				for read, fn := range reads {
					conns, err := fn()
					if err != nil {
						t.Fatalf("%s: %v", read, err)
					}
					found := false
					for _, got := range conns {
						if got.ConnID != slug {
							continue
						}
						found = true
						if got.HostKey != want.HostKey || got.SkipHostKeyCheck != want.SkipHostKeyCheck ||
							got.WorkspaceID != ws || !got.CreatedAt.Equal(now) {
							t.Errorf("%s returned %+v, want %+v", read, got, want)
						}
					}
					if !found {
						t.Errorf("%s did not return the connection", read)
					}
				}
			}
			check(*c)

			c.HostKey, c.SkipHostKeyCheck = "", true
			if err := s.UpdateConnection(c); err != nil {
				t.Fatal(err)
			}
			check(*c)
		})
	}
}
