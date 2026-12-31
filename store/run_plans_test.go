package store

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundle"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
)

func TestPlansAndPreviewsOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		seedRecentRuns(t, s, prefix, testTime, []seededRun{{"p", "r", 0}})
		run, db := prefix+"r", sqlStoreOf(t, s)

		if _, err := db.GetRunPlan(run); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a plan that was not made: %v", err)
		}
		must(t, db.SaveRunPlan(run, `{"v":1}`))
		must(t, db.SaveRunPlan(run, `{"v":2}`))
		if plan, err := db.GetRunPlan(run); plan != `{"v":2}` || err != nil {
			t.Errorf("plan %q, %v", plan, err)
		}

		started := testTime
		instances := []models.PhysicalInstance{
			{LogicalNodeID: "a", Kind: models.WorkUnitKind("map"), InstanceKey: "a:0", Status: models.RunStatusSuccess, RowCount: 7, StartedAt: &started, DurationMs: 12, Attempt: 2},
			{LogicalNodeID: "a", Kind: models.WorkUnitKind("map"), InstanceKey: "a:1", Index: 1, Status: models.RunStatusFailed, Error: "no"},
		}
		must(t, db.SavePhysicalInstances(run, instances))
		instances[1].Status, instances[1].Error = models.RunStatusSuccess, ""
		must(t, db.SavePhysicalInstances(run, instances[1:]))
		got, err := db.ListPhysicalInstances(run)
		must(t, err)
		if len(got) == 2 && got[0].StartedAt != nil && got[0].StartedAt.Equal(started) {
			got[0].StartedAt = &started
		}
		if !reflect.DeepEqual(got, instances) {
			t.Errorf("instances %+v, want %+v", got, instances)
		}

		if _, err := s.GetNodePreview(run, "a"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a preview that was not made: %v", err)
		}
		must(t, s.SaveNodePreview(run, "a", NodePreview{Columns: []string{"id"}, Rows: make([]common.DataRow, NodePreviewRowLimit+1)}))
		p, err := s.GetNodePreview(run, "a")
		must(t, err)
		if len(p.Rows) != NodePreviewRowLimit || !p.Truncated || p.TotalRows == nil || *p.TotalRows != NodePreviewRowLimit+1 {
			t.Errorf("%d rows, truncated %v, total %v", len(p.Rows), p.Truncated, p.TotalRows)
		}
		tooFew := int64(1)
		must(t, s.SaveNodePreview(run, "a", NodePreview{Rows: make([]common.DataRow, NodePreviewRowLimit+1), TotalRows: &tooFew}))
		if p, err = s.GetNodePreview(run, "a"); err != nil || !p.Truncated {
			t.Errorf("a preview that was cut says it is whole: %v, %v", p.Truncated, err)
		}
		must(t, s.SaveNodePreview(run, "a", NodePreview{Columns: []string{"id"}, Rows: []common.DataRow{{"id": int64(1<<53 + 1)}}}))
		p, err = s.GetNodePreview(run, "a")
		must(t, err)
		if want := (NodePreview{Columns: []string{"id"}, Rows: []common.DataRow{{"id": int64(1<<53 + 1)}}}); !reflect.DeepEqual(p, want) {
			t.Errorf("preview %+v, want %+v", p, want)
		}
	})
}

func TestTaskBundlesOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		db, org := sqlStoreOf(t, s), prefix+"org"
		t.Cleanup(func() {
			for _, b := range []taskBundles{taskBundlesV1, taskBundlesV2} {
				_, _ = db.exec(`DELETE FROM `+b.table+` WHERE org_id = ?`, org)
			}
		})
		archives := map[string][]byte{taskBundlesV1.table: testBundles(t), taskBundlesV2.table: testBundlesV2(t)}
		for _, b := range []taskBundles{taskBundlesV1, taskBundlesV2} {
			archive := archives[b.table]
			digest := b.digestOf(archive)
			for _, want := range []bool{true, false} {
				if made, err := db.putBundle(b, org, digest, archive); made != want || err != nil {
					t.Errorf("%s: made %v (%v), want %v", b.table, made, err, want)
				}
			}
			if got, err := db.getBundle(b, org, digest); string(got) != string(archive) || err != nil {
				t.Errorf("%s: read back %q, %v", b.table, got, err)
			}
			if _, err := db.getBundle(b, org+"2", digest); !errors.Is(err, b.notFound) {
				t.Errorf("%s: another organization's archive: %v", b.table, err)
			}
			other := archives[taskBundlesV1.table]
			if b.table == taskBundlesV1.table {
				other = archives[taskBundlesV2.table]
			}
			for name, tc := range map[string]struct {
				archive []byte
				digest  string
				problem string
			}{
				"too large":      {make([]byte, b.maxBytes+1), "", "the limit is"},
				"another digest": {other, digest, "and not " + digest},
				"no archive":     {[]byte("text"), "", "gzip"},
				"another format": {other, "", "manifest"},
			} {
				if tc.digest == "" {
					tc.digest = b.digestOf(tc.archive)
				}
				_, err := db.putBundle(b, org, tc.digest, tc.archive)
				if !errors.Is(err, ErrTaskBundleInvalid) || !strings.Contains(err.Error(), tc.problem) {
					t.Errorf("%s, %s: %v", b.table, name, err)
				}
				if _, err := db.getBundle(b, org, b.digestOf(tc.archive)); !errors.Is(err, b.notFound) {
					t.Errorf("%s, %s: it was stored: %v", b.table, name, err)
				}
			}

			_, err := db.exec(`UPDATE `+b.table+` SET archive = ? WHERE org_id = ?`, []byte("other"), org)
			must(t, err)
			if _, err := db.putBundle(b, org, digest, archive); !errors.Is(err, b.collision) {
				t.Errorf("%s: another archive is under the digest: %v", b.table, err)
			}
		}
		if _, err := db.GetTaskBundleV2(org, taskBundlesV1.digestOf(archives[taskBundlesV1.table])); !errors.Is(err, ErrTaskBundleV2NotFound) {
			t.Errorf("an archive of the first format is found as the second: %v", err)
		}
	})
}

func TestBundlesByReference(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		db, org := sqlStoreOf(t, s), prefix+"org"
		t.Cleanup(func() {
			for _, b := range []taskBundles{taskBundlesV1, taskBundlesV2} {
				_, _ = db.exec(`DELETE FROM `+b.table+` WHERE org_id = ?`, org)
			}
		})
		one, two := testBundles(t), testBundlesV2(t)
		v1 := models.TaskBundleRef{Digest: taskbundle.DigestOf(one), Format: taskbundle.Format}
		v2 := models.TaskBundleRef{Digest: taskbundlev2.DigestOf(two), Format: taskbundlev2.Format}
		swapped := models.TaskBundleRef{Digest: v1.Digest, Format: v2.Format}
		unknown := models.TaskBundleRef{Digest: v1.Digest, Format: "task-bundle/9"}
		all := []models.TaskBundleRef{unknown, v2, swapped, v1}

		missing := func(org string, want ...models.TaskBundleRef) {
			t.Helper()
			if got, err := db.MissingBundles(org, all); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("missing %v (%v), want %v", got, err, want)
			}
		}
		missing(org, all...)
		for ref, archive := range map[models.TaskBundleRef][]byte{v1: one, v2: two} {
			must(t, CheckBundle(ref, archive))
		}
		missing(org, all...) // a check stores nothing
		for ref, archive := range map[models.TaskBundleRef][]byte{v1: one, v2: two} {
			if created, err := db.PutBundle(org, ref, archive); !created || err != nil {
				t.Errorf("%s: created %v, %v", ref.Format, created, err)
			}
		}
		missing(org, unknown, swapped)
		missing(org+"2", all...)

		for _, ref := range []models.TaskBundleRef{unknown, swapped} {
			if _, err := db.PutBundle(org, ref, one); !errors.Is(err, ErrTaskBundleInvalid) {
				t.Errorf("%s was stored: %v", ref.Format, err)
			}
			if err := CheckBundle(ref, one); !errors.Is(err, ErrTaskBundleInvalid) {
				t.Errorf("%s passes the check: %v", ref.Format, err)
			}
		}
	})
}

func TestTemplatesOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		id := prefix + "tpl"
		want := models.PipelineTemplate{ID: id, Name: "n", Description: "d", Icon: "i",
			Nodes: []models.Node{{ID: "a", Name: "A"}}, Edges: []models.Edge{{From: "a", To: "b"}}, CreatedAt: testTime, UpdatedAt: testTime}
		must(t, s.CreatePipelineTemplate(&want))
		t.Cleanup(func() { _ = s.DeletePipelineTemplate(id) })
		want.Name, want.UpdatedAt = "n2", testTime.Add(time.Hour)
		must(t, s.UpdatePipelineTemplate(&want))

		got, err := s.GetPipelineTemplate(id)
		must(t, err)
		if got.Name != "n2" || got.Icon != "i" || !got.CreatedAt.Equal(testTime) || !got.UpdatedAt.Equal(want.UpdatedAt) ||
			len(got.Nodes) != 1 || got.Nodes[0].Name != "A" || len(got.Edges) != 1 || got.Edges[0].To != "b" {
			t.Errorf("read back %+v", got)
		}
		all, err := s.ListPipelineTemplates()
		must(t, err)
		if len(all) == 0 || all[0].ID != id {
			t.Errorf("the oldest template is not listed first: %+v", all)
		}

		must(t, s.DeletePipelineTemplate(id))
		wantError(t, s.DeletePipelineTemplate(id), "template not found")
		wantError(t, s.UpdatePipelineTemplate(&want), "template not found")
		if _, err := s.GetPipelineTemplate(id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a deleted template: %v", err)
		}
	})
}
