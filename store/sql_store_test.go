package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// What both stores answer must be the same, so each of these runs on both.

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err error, text string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), text) {
		t.Errorf("error %v, want %q", err, text)
	}
}

// testTime has a time zone and a fraction, which both databases must keep.
var testTime = time.Date(2026, 3, 1, 23, 30, 0, 123456000, time.FixedZone("", 2*3600))

func seedWorkspace(t *testing.T, s Store, id, name string) {
	t.Helper()
	must(t, s.CreateWorkspace(&models.Workspace{ID: id, Name: name, Slug: id, Description: "d", CreatedAt: testTime, UpdatedAt: testTime.Add(time.Hour)}))
	t.Cleanup(func() { _ = s.DeleteWorkspace(id) })
}

func TestWorkspacesOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		a, b := prefix+"ws-a", prefix+"ws-b"
		seedWorkspace(t, s, b, prefix+"B")
		seedWorkspace(t, s, a, prefix+"A")

		got, err := s.GetWorkspace(a)
		must(t, err)
		if got.Name != prefix+"A" || got.Description != "d" || !got.CreatedAt.Equal(testTime) || !got.UpdatedAt.Equal(testTime.Add(time.Hour)) {
			t.Errorf("read back %+v", got)
		}
		if got, err := s.GetWorkspace(prefix + "none"); got != nil || !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a workspace that does not exist: %+v, %v", got, err)
		}
		all, err := s.ListWorkspaces()
		must(t, err)
		var mine string
		for _, w := range all {
			if w.ID == a || w.ID == b {
				mine += strings.TrimPrefix(w.Name, prefix)
			}
		}
		if mine != "AB" {
			t.Errorf("listed %q, want both by name", mine)
		}

		user := prefix + "user"
		for _, ws := range []string{b, a} {
			must(t, s.AddWorkspaceMember(&models.WorkspaceMember{WorkspaceID: ws, UserID: user, Username: "zoe", Role: models.WsRoleViewer, JoinedAt: testTime}))
		}
		must(t, s.AddWorkspaceMember(&models.WorkspaceMember{WorkspaceID: a, UserID: prefix + "other", Username: "adam", Role: models.WsRoleOwner, JoinedAt: testTime}))
		member := func() models.WorkspaceMember {
			t.Helper()
			members, err := s.ListWorkspaceMembers(a)
			must(t, err)
			if len(members) != 2 || members[0].Username != "adam" {
				t.Fatalf("members %+v, want two by name", members)
			}
			return members[1]
		}
		// Adding a member again changes the role and not when they joined.
		must(t, s.AddWorkspaceMember(&models.WorkspaceMember{WorkspaceID: a, UserID: user, Role: models.WsRoleAdmin, JoinedAt: testTime.Add(time.Hour)}))
		if m := member(); m.Role != models.WsRoleAdmin || m.Username != "zoe" || !m.JoinedAt.Equal(testTime) {
			t.Errorf("after a change of role: %+v", m)
		}
		must(t, s.AddWorkspaceMember(&models.WorkspaceMember{WorkspaceID: a, UserID: user, Username: "zoey", Role: models.WsRoleAdmin, JoinedAt: testTime}))
		if m := member(); m.Username != "zoey" {
			t.Errorf("a new username was not kept: %+v", m)
		}

		of, err := s.GetUserWorkspaces(user)
		must(t, err)
		if len(of) != 2 || of[0].ID != a || of[1].ID != b {
			t.Errorf("workspaces of the user %+v, want both by name", of)
		}
		must(t, s.RemoveWorkspaceMember(b, user))
		if of, _ = s.GetUserWorkspaces(user); len(of) != 1 {
			t.Errorf("after leaving one: %+v", of)
		}

		must(t, s.DeleteWorkspace(b))
		wantError(t, s.DeleteWorkspace(b), "workspace not found")
		wantError(t, s.DeleteWorkspace(models.DefaultWorkspaceID), "cannot delete default workspace")
		if _, err := s.GetWorkspace(models.DefaultWorkspaceID); err != nil {
			t.Errorf("the default workspace: %v", err)
		}
	})
}

func TestAPITokensOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		ws := prefix + "ws-tokens"
		seedWorkspace(t, s, ws, ws)
		for i, id := range []string{"t1", "t2"} {
			must(t, s.CreateAPIToken(&models.APIToken{ID: prefix + id, Name: id, TokenHash: prefix + "hash-" + id, WorkspaceID: ws, UserID: "u",
				Role: "editor", ExpiresAt: testTime.Add(24 * time.Hour), CreatedAt: testTime.Add(time.Duration(i) * time.Minute)}))
		}
		st := sqlStoreOf(t, s)
		_, err := st.exec(`UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, st.at(testTime.Add(time.Hour)), prefix+"t1")
		must(t, err)

		tokens, err := s.ListAPITokens(ws)
		must(t, err)
		if len(tokens) != 2 || tokens[0].Name != "t2" || tokens[1].Name != "t1" {
			t.Fatalf("tokens %+v, want the newest first", tokens)
		}
		if !tokens[0].LastUsedAt.IsZero() || !tokens[1].LastUsedAt.Equal(testTime.Add(time.Hour)) {
			t.Errorf("last used %v and %v, want never and an hour after", tokens[0].LastUsedAt, tokens[1].LastUsedAt)
		}
		if tokens[0].TokenHash != "" || !tokens[0].ExpiresAt.Equal(testTime.Add(24*time.Hour)) {
			t.Errorf("listed %+v: want no hash, and the time it expires", tokens[0])
		}
		got, err := s.GetAPITokenByHash(prefix + "hash-t1")
		must(t, err)
		if got.ID != prefix+"t1" || got.TokenHash != prefix+"hash-t1" || got.WorkspaceID != ws || got.Role != "editor" {
			t.Errorf("found %+v", got)
		}
		must(t, s.DeleteAPIToken(prefix+"t1"))
		if got, err := s.GetAPITokenByHash(prefix + "hash-t1"); got != nil || !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a deleted token: %+v, %v", got, err)
		}
	})
}

func sqlStoreOf(t *testing.T, s Store) sqlStore {
	t.Helper()
	switch s := s.(type) {
	case *SQLiteStore:
		return s.sqlStore
	case *PostgresStore:
		return s.sqlStore
	}
	t.Fatalf("no SQL store: %T", s)
	return sqlStore{}
}

func TestConnectionsAndVariablesOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		ws := prefix + "ws-conn"
		names := []string{"c1", "c2", "c3"}
		for _, n := range names {
			must(t, s.CreateConnection(&models.Connection{ID: prefix + n, ConnID: prefix + n, Type: "postgres", Host: "h", Port: 5432, Schema: "db", Login: "l",
				Password: "enc-" + n, WorkspaceID: ws, CreatedAt: testTime, UpdatedAt: testTime, MaxConcurrent: 3, SkipHostKeyCheck: true}))
			must(t, s.SetVariable(&models.Variable{Key: n, Value: "v", Type: "string", WorkspaceID: ws, CreatedAt: testTime, UpdatedAt: testTime}))
		}
		t.Cleanup(func() {
			for _, n := range names {
				_ = s.DeleteConnectionIn(ws, prefix+n)
				_ = s.DeleteVariable(ws, n)
			}
		})

		c, err := s.GetConnectionIn(ws, prefix+"c1")
		must(t, err)
		if c.PasswordRef != "encrypted://enc-c1" || c.Password != "enc-c1" || c.ExtraRef != "" || c.Port != 5432 || c.Schema != "db" ||
			c.MaxConcurrent != 3 || !c.SkipHostKeyCheck || !c.CreatedAt.Equal(testTime) || c.WorkspaceID != ws {
			t.Errorf("read back %+v", c)
		}
		c.Host, c.PasswordRef, c.UpdatedAt = "h2", "secret://x/y", testTime.Add(time.Hour)
		must(t, s.UpdateConnection(c))
		c, err = s.GetConnection(prefix + "c1")
		must(t, err)
		if c.Host != "h2" || c.PasswordRef != "secret://x/y" || !c.UpdatedAt.Equal(testTime.Add(time.Hour)) {
			t.Errorf("after the update %+v", c)
		}
		other := *c
		other.WorkspaceID = ws + "-other"
		wantError(t, s.UpdateConnection(&other), "connection not found")
		wantError(t, s.DeleteConnectionIn(ws+"-other", prefix+"c1"), "connection not found")

		for _, page := range []struct {
			limit, offset int
			want          string
		}{{2, 0, "c1c2"}, {2, 2, "c3"}, {2, 9, ""}} {
			conns, total, err := s.ListConnectionsByWorkspacePaged(ws, page.limit, page.offset)
			must(t, err)
			vars, varTotal, err := s.ListVariablesByWorkspacePaged(ws, page.limit, page.offset)
			must(t, err)
			var gotConns, gotVars string
			for _, c := range conns {
				gotConns += strings.TrimPrefix(c.ConnID, prefix)
			}
			for _, v := range vars {
				gotVars += v.Key
			}
			if gotConns != page.want || gotVars != page.want || total != 3 || varTotal != 3 {
				t.Errorf("page %+v: connections %q of %d, variables %q of %d", page, gotConns, total, gotVars, varTotal)
			}
		}
		conns, err := s.ListConnectionsByWorkspace(ws)
		must(t, err)
		vars, err := s.ListVariablesByWorkspace(ws)
		must(t, err)
		if len(conns) != 3 || len(vars) != 3 || !vars[0].CreatedAt.Equal(testTime) {
			t.Errorf("%d connections and %d variables, want 3 of each", len(conns), len(vars))
		}
		wantError(t, s.DeleteVariable(ws, "none"), "variable not found")
	})
}

func TestRolesOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		id := prefix + "auditor"
		must(t, s.CreateRole(&models.Role{ID: id, Name: id, Permissions: []models.Permission{models.PermRunsView}}))
		t.Cleanup(func() { _ = s.DeleteRole(id) })
		r, err := s.GetRole(id)
		must(t, err)
		created, err := time.Parse(time.RFC3339, r.CreatedAt)
		if err != nil || time.Since(created).Abs() > time.Minute || r.IsSystem || len(r.Permissions) != 1 {
			t.Errorf("a role created without a time: %+v (%v)", r, err)
		}
		r.Description = "reads runs"
		must(t, s.UpdateRole(r))
		roles, err := s.ListRoles()
		must(t, err)
		found, systemAfter := false, false
		for _, r := range roles {
			found = found || r.ID == id && r.Description == "reads runs"
			systemAfter = systemAfter || found && r.IsSystem
		}
		if !found || systemAfter {
			t.Errorf("found %v, a system role after it %v", found, systemAfter)
		}
		wantError(t, s.DeleteRole("admin"), "cannot delete system role")
		wantError(t, s.UpdateRole(&models.Role{ID: "admin", Name: "x"}), "cannot modify system role")
		must(t, s.DeleteRole(id))
		wantError(t, s.DeleteRole(id), "role not found")
	})
}

func TestSettingsAndLoginAttemptsOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		key := prefix + "key"
		if v, err := s.GetSetting(key); v != "" || err != nil {
			t.Errorf("a setting never made: %q, %v", v, err)
		}
		must(t, s.SetSetting(key, "1"))
		must(t, s.SetSetting(key, "2"))
		if v, err := s.GetSetting(key); v != "2" || err != nil {
			t.Errorf("setting %q, %v, want 2", v, err)
		}

		user := prefix + "login"
		for _, ok := range []bool{false, false, true} {
			must(t, s.RecordLoginAttempt(user, "192.0.2.1", ok))
		}
		for since, want := range map[time.Duration]int{-time.Minute: 2, time.Minute: 0} {
			if n, err := s.GetRecentFailedAttempts(user, time.Now().Add(since)); n != want || err != nil {
				t.Errorf("failed since %v: %d, %v, want %d", since, n, err, want)
			}
		}
		must(t, s.ClearLoginAttempts(user))
		if n, _ := s.GetRecentFailedAttempts(user, time.Now().Add(-time.Minute)); n != 0 {
			t.Errorf("%d attempts after clearing them", n)
		}
	})
}

// A database that does not answer is not a setting that was never made.
func TestASettingThatCannotBeReadIsAnError(t *testing.T) {
	s := aggregateTestStore(t)
	must(t, s.Close())
	if v, err := s.GetSetting("slack_webhook"); err == nil {
		t.Errorf("read %q from a closed database", v)
	}
}

func TestDeadLettersAndVersionsOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		pipe, org, ws := prefix+"dlq", prefix+"org", prefix+"ws"
		must(t, s.CreatePipeline(&models.Pipeline{ID: pipe, Name: "Orders", OrgID: org, WorkspaceID: ws, Nodes: []models.Node{}, Edges: []models.Edge{}, CreatedAt: testTime, UpdatedAt: testTime}))
		t.Cleanup(func() { _ = s.DeletePipeline(pipe) })
		for i := range 3 {
			must(t, s.AddToDLQ(pipe, fmt.Sprint("r", i), "n", "node", "broke", "{}"))
		}
		scoped, ok := s.(interface {
			ListDLQIn(tenancy.Scope, bool, int) ([]DLQEntry, error)
		})
		if !ok {
			t.Fatal("no scoped list")
		}
		lists := map[string]func(resolved bool, limit int) ([]DLQEntry, error){
			"pipeline":     func(r bool, n int) ([]DLQEntry, error) { return s.ListDLQ(pipe, r, n) },
			"organization": func(r bool, n int) ([]DLQEntry, error) { return s.ListDLQByOrg(org, r, n) },
			"scope": func(r bool, n int) ([]DLQEntry, error) {
				return scoped.ListDLQIn(tenancy.New(org, ws, []string{ws}, tenancy.ActorPerson), r, n)
			},
		}
		first, err := s.ListDLQ(pipe, false, 10)
		must(t, err)
		if len(first) != 3 || first[0].RunID != "r2" || first[0].PipelineName != "Orders" || first[0].Resolved || first[0].ResolvedAt != "" {
			t.Fatalf("entries %+v, want three, the newest first", first)
		}
		if _, err := time.Parse(time.RFC3339, first[0].CreatedAt); err != nil {
			t.Error(err)
		}
		must(t, s.ResolveDLQ(first[1].ID))
		for name, list := range lists {
			open, err := list(false, 10)
			must(t, err)
			all, err := list(true, 10)
			must(t, err)
			one, err := list(true, 1)
			must(t, err)
			if len(open) != 2 || len(all) != 3 || len(one) != 1 {
				t.Errorf("%s: %d open of %d, %d with a limit of one", name, len(open), len(all), len(one))
				continue
			}
			if _, err := time.Parse(time.RFC3339, all[1].ResolvedAt); err != nil || !all[1].Resolved {
				t.Errorf("%s: resolved %+v (%v)", name, all[1], err)
			}
		}
		if none, err := scoped.ListDLQIn(tenancy.New(org, ws+"-other", []string{ws + "-other"}, tenancy.ActorPerson), true, 10); err != nil || none == nil || len(none) != 0 {
			t.Errorf("another workspace: %v, %v, want an empty list", none, err)
		}

		for want := 1; want <= 2; want++ {
			if v, err := s.SavePipelineVersion(pipe, fmt.Sprintf(`{"v":%d}`, want), "m"); v != want || err != nil {
				t.Fatalf("version %d, %v, want %d", v, err, want)
			}
		}
		versions, err := s.ListPipelineVersions(pipe)
		must(t, err)
		if len(versions) != 2 || versions[0].Version != 2 {
			t.Fatalf("versions %+v, want the newest first", versions)
		}
		if _, err := time.Parse(time.RFC3339, versions[0].CreatedAt); err != nil {
			t.Error(err)
		}
		// PostgreSQL keeps it as JSON and not as the text it was given.
		if snapshot, err := s.GetPipelineVersion(pipe, 1); strings.ReplaceAll(snapshot, " ", "") != `{"v":1}` || err != nil {
			t.Errorf("snapshot %q, %v", snapshot, err)
		}
	})
}

func TestUpdatingANodeRunThatDoesNotExistFails(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		wantError(t, s.UpdateNodeRun(&models.NodeRun{ID: prefix + common.NewID(), Status: models.RunStatusSuccess}), "not found")
	})
}

// A row that cannot be read fails the list. It used to come back empty.
func TestCollectFailsOnARowItCannotRead(t *testing.T) {
	st := sqlStoreOf(t, aggregateTestStore(t))
	if got, err := collect(st, scanWorkspace, `SELECT NULL, 'n', 's', 'd', '', ''`); err == nil {
		t.Errorf("read %+v", got)
	}
}
