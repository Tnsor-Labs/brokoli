package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// world is one organization with two workspaces, and a second
// organization, each holding one pipeline.
type world struct {
	st                  *SQLiteStore
	pipeA, pipeB, pipe2 string // org1/wsA, org1/wsB, org2/wsX
}

func newWorld(t *testing.T) world {
	t.Helper()
	st := newTestStore(t)
	mk := func(org, ws string) string {
		p := &models.Pipeline{ID: common.NewID(), Name: "p-" + ws, OrgID: org, WorkspaceID: ws, Enabled: true,
			CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := st.CreatePipeline(p); err != nil {
			t.Fatalf("CreatePipeline: %v", err)
		}
		return p.ID
	}
	return world{st: st, pipeA: mk("org1", "wsA"), pipeB: mk("org1", "wsB"), pipe2: mk("org2", "wsX")}
}

// seeders put one row of each registered resource under a pipeline and
// answer its id. A resource registered without one fails the test below,
// so registering a resource is not enough to skip its isolation test.
var seeders = map[string]func(t *testing.T, w world, pipelineID, org string) string{
	"pipelines": func(t *testing.T, w world, pipelineID, _ string) string { return pipelineID },
	"runs": func(t *testing.T, w world, pipelineID, org string) string {
		r := &models.Run{ID: common.NewID(), PipelineID: pipelineID, Status: models.RunStatusSuccess, OrgID: org, StartedAt: new(time.Now())}
		if err := w.st.CreateRun(r); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		return r.ID
	},
	"dead_letter_queue": func(t *testing.T, w world, pipelineID, _ string) string {
		id := common.NewID()
		if _, err := w.st.db.Exec(`INSERT INTO dead_letter_queue (id, pipeline_id, run_id, error, created_at) VALUES (?, ?, 'r', 'boom', '2026-11-01T00:00:00Z')`, id, pipelineID); err != nil {
			t.Fatal(err)
		}
		return id
	},
	"alerts": func(t *testing.T, w world, pipelineID, org string) string {
		a := &models.Alert{ID: common.NewID(), OrgID: org, Kind: "run_failed", Severity: "error", Title: "x", PipelineID: pipelineID, CreatedAt: time.Now()}
		if err := w.st.CreateAlert(a); err != nil {
			t.Fatalf("CreateAlert: %v", err)
		}
		return a.ID
	},
}

// ADR-049 section 5: every registered resource, list and by id, for a
// member of one workspace, a member of both, and another organization.
func TestEveryRegisteredResourceIsIsolated(t *testing.T) {
	onlyA := tenancy.New("org1", "wsA", []string{"wsA"}, tenancy.ActorPerson)
	bothInB := tenancy.New("org1", "wsB", []string{"wsA", "wsB"}, tenancy.ActorPerson)
	other := tenancy.New("org2", "wsX", []string{"wsX"}, tenancy.ActorPerson)

	for _, res := range tenancy.Resources() {
		if len(res) > 2 && res[:2] == "t_" {
			continue // the tenancy package's own test fixtures
		}
		seed, ok := seeders[res]
		if !ok {
			t.Errorf("%s is registered but this test has no seeder for it: add one", res)
			continue
		}
		t.Run(res, func(t *testing.T) {
			w := newWorld(t)
			inA, inB, in2 := seed(t, w, w.pipeA, "org1"), seed(t, w, w.pipeB, "org1"), seed(t, w, w.pipe2, "org2")

			byID := []struct {
				scope tenancy.Scope
				id    string
				want  bool
				what  string
			}{
				{onlyA, inA, true, "member of A, a row in A"},
				{onlyA, inB, false, "member of A only, a row in B"},
				{onlyA, in2, false, "member of A, another organization's row"},
				{bothInB, inA, true, "member of both, a row in A while in B"},
				{other, inA, false, "another organization, a row in A"},
				{tenancy.Scope{}, inA, false, "no scope at all"},
			}
			for _, c := range byID {
				if got := Scoped(w.st, c.scope).Visible(res, c.id); got != c.want {
					t.Errorf("by id, %s: visible = %v, want %v", c.what, got, c.want)
				}
			}
			if Scoped(w.st, onlyA).Visible(res, "no-such-id") {
				t.Error("a missing id is visible")
			}

			list := func(s tenancy.Scope) map[string]bool {
				filter, args, err := s.ListFilter(res, "")
				if err != nil {
					t.Fatal(err)
				}
				rows, err := w.st.db.Query(fmt.Sprintf("SELECT id FROM %s WHERE %s", tenancy.Table(res), filter), args...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				got := map[string]bool{}
				for rows.Next() {
					var id string
					_ = rows.Scan(&id)
					got[id] = true
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				return got
			}
			if got := list(onlyA); !got[inA] || got[inB] || got[in2] || len(got) != 1 {
				t.Errorf("list for a member of A: %v, want only %s", got, inA)
			}
			// A member of both sees the current workspace's rows in a list,
			// not every workspace they belong to.
			if got := list(bothInB); !got[inB] || got[inA] || len(got) != 1 {
				t.Errorf("list in B for a member of both: %v, want only %s", got, inB)
			}
			if got := list(other); !got[in2] || len(got) != 1 {
				t.Errorf("list for the other organization: %v, want only %s", got, in2)
			}
		})
	}
}

// An alert of a deleted pipeline is visible to nobody; an alert about no
// pipeline is the organization's, visible in each of its workspaces.
func TestAlertsWithoutAPipeline(t *testing.T) {
	w := newWorld(t)
	onlyA := tenancy.New("org1", "wsA", []string{"wsA"}, tenancy.ActorPerson)
	orgWide := seeders["alerts"](t, w, "", "org1")
	orphan := seeders["alerts"](t, w, "deleted-pipeline", "org1")
	if !Scoped(w.st, onlyA).Visible("alerts", orgWide) {
		t.Error("an organization-level alert is not visible in its workspace")
	}
	if Scoped(w.st, onlyA).Visible("alerts", orphan) {
		t.Error("an alert of a deleted pipeline is visible")
	}
	got, err := Scoped(w.st, onlyA).Alerts(AlertQuery{OrgID: "org1"})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, a := range got {
		ids[a.ID] = true
	}
	if !ids[orgWide] || ids[orphan] {
		t.Errorf("scoped alert list %v: want the org-level alert and not the orphan", ids)
	}
}

// The scoped list methods the handlers use apply the same filter.
func TestScopedListMethods(t *testing.T) {
	w := newWorld(t)
	onlyA := tenancy.New("org1", "wsA", []string{"wsA"}, tenancy.ActorPerson)
	runA := seeders["runs"](t, w, w.pipeA, "org1")
	runB := seeders["runs"](t, w, w.pipeB, "org1")
	for _, id := range []string{runA, runB} {
		if err := w.st.SetRunAttribution(id, &models.RunAttribution{Kind: models.RunTriggerKindUser, UserID: "u1"}); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := Scoped(w.st, onlyA).RunIDsStartedBy("u1", 10)
	if err != nil || len(ids) != 1 || ids[0] != runA {
		t.Fatalf("runs started by u1 in A: %v %v, want [%s]", ids, err, runA)
	}
	seeders["alerts"](t, w, w.pipeA, "org1")
	seeders["alerts"](t, w, w.pipeB, "org1")
	n, err := Scoped(w.st, onlyA).CountUnreadAlerts("u1")
	if err != nil || n != 1 {
		t.Fatalf("unread in A: %d %v, want 1", n, err)
	}
	alerts, _ := Scoped(w.st, onlyA).Alerts(AlertQuery{OrgID: "org1", UserID: "u1"})
	if len(alerts) != 1 || alerts[0].PipelineID != w.pipeA {
		t.Fatalf("alerts in A: %+v", alerts)
	}
}

//go:fix inline
func ptrTime(t time.Time) *time.Time { return new(t) }

// Pipelines read, changed and listed through the scope (ADR-049): a member
// of both workspaces, working in wsA, reads wsB's pipeline but changes only
// wsA's, and no write moves a pipeline out of the workspace.
func TestScopedPipelines(t *testing.T) {
	w := newWorld(t)
	inA := Scoped(w.st, tenancy.New("org1", "wsA", []string{"wsA", "wsB"}, tenancy.ActorPerson))
	for _, c := range []struct {
		name, id     string
		read, change error
	}{
		{"wsA's", w.pipeA, nil, nil},
		{"wsB's", w.pipeB, nil, ErrOutsideScope},
		{"the other organization's", w.pipe2, ErrOutsideScope, ErrOutsideScope},
		{"a missing", "no-such-id", ErrNotVisible, ErrNotVisible},
	} {
		if _, err := inA.Pipeline(c.id); err != c.read {
			t.Errorf("read %s pipeline: %v, want %v", c.name, err, c.read)
		}
		if _, err := inA.PipelineToChange(c.id); err != c.change {
			t.Errorf("read %s pipeline to change it: %v, want %v", c.name, err, c.change)
		}
	}
	if !errors.Is(ErrOutsideScope, ErrNotVisible) || ErrOutsideScope.Error() != ErrNotVisible.Error() {
		t.Error("ErrOutsideScope must be an ErrNotVisible and read the same")
	}
	if _, err := Scoped(w.st, tenancy.Scope{}).Pipeline(w.pipeA); err != ErrNotVisible {
		t.Errorf("read with no scope: %v, want ErrNotVisible", err)
	}

	page, more, err := inA.PipelinesAfter("", 10)
	if err != nil || more || len(page) != 1 || page[0].ID != w.pipeA {
		t.Errorf("list in wsA: %d pipelines, more %v, %v; want wsA's only", len(page), more, err)
	}

	mine, err := w.st.GetPipeline(w.pipeA)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := w.st.GetPipeline(w.pipeB)
	if err != nil {
		t.Fatal(err)
	}
	moved, claimed := *mine, *theirs
	moved.WorkspaceID = "wsB"   // wsA's pipeline, sent to wsB
	claimed.WorkspaceID = "wsA" // wsB's pipeline, passed off as wsA's
	for name, p := range map[string]*models.Pipeline{"moving a pipeline out": &moved, "claiming another's": &claimed, "editing another's": theirs} {
		if err := inA.UpdatePipeline(p); err != ErrOutsideScope {
			t.Errorf("%s: %v, want ErrOutsideScope", name, err)
		}
	}
	mine.Name = "renamed"
	if err := inA.UpdatePipeline(mine); err != nil {
		t.Errorf("update of wsA's pipeline: %v", err)
	}

	created := &models.Pipeline{ID: common.NewID(), Name: "new", OrgID: "org1", WorkspaceID: "wsB", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := inA.CreatePipeline(created); err != ErrOutsideScope {
		t.Errorf("create in wsB: %v, want ErrOutsideScope", err)
	}
	created.WorkspaceID = "wsA"
	if err := inA.CreatePipeline(created); err != nil {
		t.Errorf("create in wsA: %v", err)
	}
}

// A pipeline to change may be named by its pipeline_id: the current
// workspace's wins over the same name elsewhere, and one that only another
// workspace or organization has is not found.
func TestScopedPipelineToChangeByName(t *testing.T) {
	w := newWorld(t)
	slug := func(id, name string) {
		t.Helper()
		p, err := w.st.GetPipeline(id)
		if err != nil {
			t.Fatal(err)
		}
		p.PipelineID = name
		if err := w.st.UpdatePipeline(p); err != nil {
			t.Fatal(err)
		}
	}
	slug(w.pipeA, "daily")
	slug(w.pipeB, "daily")
	slug(w.pipe2, "theirs")
	member := []string{"wsA", "wsB"}
	for _, c := range []struct {
		ws, ref, want string
		err           error
	}{
		{"wsA", w.pipeA, w.pipeA, nil},
		{"wsA", "daily", w.pipeA, nil},
		{"wsB", "daily", w.pipeB, nil},
		{"wsA", w.pipeB, "", ErrOutsideScope},
		{"wsC", "daily", "", ErrNotVisible}, // two workspaces have it
		{"wsA", "theirs", "", ErrNotVisible},
		{"wsA", "", "", ErrNotVisible},
	} {
		p, err := Scoped(w.st, tenancy.New("org1", c.ws, append(member, "wsC"), tenancy.ActorPerson)).PipelineToChangeNamed(c.ref)
		if err != c.err || (p != nil) != (c.want != "") || (p != nil && p.ID != c.want) {
			t.Errorf("%q from %s: %+v, %v; want %q, %v", c.ref, c.ws, p, err, c.want, c.err)
		}
	}
	// A name only another of the caller's workspaces has is found, and not
	// theirs to change from here.
	slug(w.pipeB, "weekly")
	if _, err := Scoped(w.st, tenancy.New("org1", "wsA", member, tenancy.ActorPerson)).PipelineToChangeNamed("weekly"); err != ErrOutsideScope {
		t.Errorf("wsB's pipeline by name from wsA: %v, want ErrOutsideScope", err)
	}
}
