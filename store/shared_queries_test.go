package store

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

func TestNodeWatermarks(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(interface {
			GetNodeWatermark(pipelineID, nodeID string) (string, bool, error)
			SetNodeWatermark(pipelineID, nodeID, value string) error
			DeleteNodeWatermark(pipelineID, nodeID string) error
		})
		want := func(node, value string, there bool) {
			t.Helper()
			got, ok, err := s.GetNodeWatermark(prefix+"p", node)
			if got != value || ok != there || err != nil {
				t.Errorf("%s: %q, %v, %v; want %q, %v", node, got, ok, err, value, there)
			}
		}
		want("a", "", false)
		must(t, s.SetNodeWatermark(prefix+"p", "a", "10"))
		must(t, s.SetNodeWatermark(prefix+"p", "b", "7"))
		must(t, s.SetNodeWatermark(prefix+"p", "a", "11"))
		want("a", "11", true)
		must(t, s.DeleteNodeWatermark(prefix+"p", "a"))
		must(t, s.DeleteNodeWatermark(prefix+"p", "a"))
		want("a", "", false)
		want("b", "7", true)
		must(t, s.DeleteNodeWatermark(prefix+"p", "b"))
	})
}

func TestDataKeysOfATenant(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s, ctx := st.(interface {
			crypto.DataKeyStore
			crypto.DataKeyRewrapper
		}), context.Background()
		db := sqlStoreOf(t, st)
		tenant := prefix + "tenant"
		t.Cleanup(func() { _, _ = db.exec(`DELETE FROM data_keys WHERE tenant = ?`, tenant) })
		if _, ok, err := s.ActiveDataKey(ctx, tenant); ok || err != nil {
			t.Errorf("without a key: %v, %v", ok, err)
		}

		retired := crypto.DataKey{Tenant: tenant, WrappedDEK: []byte{0, 1, 255}, KEKID: "k1", State: crypto.DataKeyRetiring}
		active := crypto.DataKey{Tenant: tenant, WrappedDEK: []byte{2}, KEKID: "k1", State: crypto.DataKeyActive}
		var err error
		retired.ID, err = s.InsertDataKey(ctx, retired)
		must(t, err)
		active.ID, err = s.InsertDataKey(ctx, active)
		must(t, err)
		if _, err := s.InsertDataKey(ctx, active); err == nil {
			t.Error("a tenant has two active keys")
		}

		must(t, s.UpdateDataKeyWrapping(ctx, active.ID, []byte{3, 0}, "k2"))
		active.WrappedDEK, active.KEKID = []byte{3, 0}, "k2"
		if got, ok, err := s.ActiveDataKey(ctx, tenant); !reflect.DeepEqual(got, active) || !ok || err != nil {
			t.Errorf("active: %+v, %v, %v", got, ok, err)
		}
		if got, err := s.DataKeyByID(ctx, retired.ID); !reflect.DeepEqual(got, retired) || err != nil {
			t.Errorf("by id: %+v, %v", got, err)
		}
		_, err = s.DataKeyByID(ctx, 4_000_000_000)
		wantError(t, err, "data key 4000000000 not found")

		all, err := s.ListDataKeys(ctx)
		must(t, err)
		all = slices.DeleteFunc(all, func(dk crypto.DataKey) bool { return dk.Tenant != tenant })
		if !reflect.DeepEqual(all, []crypto.DataKey{retired, active}) {
			t.Errorf("listed %+v", all)
		}
		var created, rotated time.Time
		must(t, db.queryRow(`SELECT created_at, rotated_at FROM data_keys WHERE id = ?`, int64(active.ID)).Scan(dbTime{&created}, dbTime{&rotated}))
		if time.Since(created).Abs() > time.Minute || time.Since(rotated).Abs() > time.Minute {
			t.Errorf("created %v, rotated %v", created, rotated)
		}
	})
}

// Two workspaces may each have a secret with the same name, so the sweep has
// to change a row by its whole key.
func TestReencryptChangesTheRowItRead(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s, ctx := st.(interface {
			crypto.DataKeyStore
			SecretReencryptor
		}), context.Background()
		db := sqlStoreOf(t, st)
		// A key of its own: rows other tests left in a shared database do
		// not decrypt under it, and the sweep leaves them alone.
		key := []byte(strings.Repeat("k", 31) + "1")
		copy(key, prefix)
		kek, err := crypto.NewSoftwareKeyProvider(key)
		must(t, err)
		tenant := prefix + "tenant"
		t.Cleanup(func() { _, _ = db.exec(`DELETE FROM data_keys WHERE tenant = ?`, tenant) })
		legacy, env := &crypto.Config{Key: key}, &crypto.Config{Key: key}
		env.UseDEKManager(crypto.NewDEKManager(s, kek))
		env.UseTenantBinder(func(context.Context, string) (string, []byte, error) { return tenant, nil, nil })

		plain := map[string]string{prefix + "w1": "one", prefix + "w2": "two"}
		for ws, secret := range plain {
			sealed, err := legacy.Encrypt(secret)
			must(t, err)
			must(t, st.SetVariable(&models.Variable{Key: "token", WorkspaceID: ws, Type: "secret", Value: sealed, CreatedAt: testTime, UpdatedAt: testTime}))
			t.Cleanup(func() { _, _ = db.exec(`DELETE FROM variables WHERE workspace_id = ?`, ws) })
		}
		for _, sweep := range []struct {
			dryRun             bool
			rewritten, already int
		}{{true, 2, 0}, {false, 2, 0}, {false, 0, 2}} {
			stats, err := s.ReencryptSecrets(ctx, env, sweep.dryRun)
			must(t, err)
			if got := stats["variables.value"]; got.Rewritten != sweep.rewritten || got.AlreadyNew != sweep.already {
				t.Errorf("dry run %v: %+v", sweep.dryRun, got)
			}
		}
		for ws, secret := range plain {
			var sealed string
			must(t, db.queryRow(`SELECT value FROM variables WHERE workspace_id = ? AND key = 'token'`, ws).Scan(&sealed))
			if got, err := env.Decrypt(sealed); got != secret || err != nil || !crypto.IsEnvelope(sealed) {
				t.Errorf("%s: %q, %v", ws, got, err)
			}
		}
	})
}

// scopedRuns are runs of three pipelines in two workspaces of one
// organization, and of one pipeline of another.
func scopedRuns(t *testing.T, s Store, prefix string) (now time.Time) {
	t.Helper()
	now = time.Date(2026, 3, 1, 22, 30, 0, 0, time.UTC)
	for _, p := range [][3]string{{"p1", "org", "w1"}, {"p2", "org", "w2"}, {"p3", "other", "w1"}} {
		must(t, s.CreatePipeline(&models.Pipeline{ID: prefix + p[0], Name: p[0], OrgID: prefix + p[1], WorkspaceID: prefix + p[2], CreatedAt: now, UpdatedAt: now}))
		t.Cleanup(func() { _ = s.DeletePipeline(prefix + p[0]) })
	}
	for _, r := range []struct {
		id, pipeline, org string
		status            models.RunStatus
		minutes           int
	}{
		{"r1", "p1", "org", models.RunStatusSuccess, 0},
		{"r2", "p1", "org", models.RunStatusSuccess, 100}, // the next day
		{"r3", "p1", "org", models.RunStatusFailed, 0},
		{"r4", "p2", "org", models.RunStatusSuccess, 0},
		{"r5", "p3", "other", models.RunStatusSuccess, 0},
		{"r6", "p1", "org", models.RunStatusSuccess, -1}, // before the window
	} {
		at := now.Add(time.Duration(r.minutes) * time.Minute)
		must(t, s.CreateRun(&models.Run{ID: prefix + r.id, PipelineID: prefix + r.pipeline, OrgID: prefix + r.org, Status: r.status, StartedAt: &at}))
	}
	return now
}

func TestRunAggregatesOfAScope(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		now := scopedRuns(t, s, prefix)
		org, ws := RunScope{OrgID: prefix + "org"}, RunScope{OrgID: prefix + "org", WorkspaceID: prefix + "w1"}
		counts := func(rows []RunAggregate, err error) map[string]int {
			t.Helper()
			must(t, err)
			out := map[string]int{}
			for _, r := range rows {
				out[strings.TrimPrefix(r.PipelineID, prefix)+r.Day+" "+r.Status] = r.Count
			}
			if len(out) != len(rows) {
				t.Errorf("%v has a group twice", rows)
			}
			return out
		}
		for name, test := range map[string]struct{ got, want map[string]int }{
			"pipelines of the organization": {counts(s.AggregateRunsByPipelineStatus(now, org)), map[string]int{"p1 success": 2, "p1 failed": 1, "p2 success": 1}},
			"pipelines of the workspace":    {counts(s.AggregateRunsByPipelineStatus(now, ws)), map[string]int{"p1 success": 2, "p1 failed": 1}},
			"some pipelines of it":          {counts(s.AggregateRunsByPipelineStatus(now, RunScope{OrgID: org.OrgID, PipelineIDs: []string{prefix + "p2", prefix + "p3"}})), map[string]int{"p2 success": 1}},
			"pipelines of any workspace w1": {counts(s.AggregateRunsByPipelineStatus(now, RunScope{WorkspaceID: prefix + "w1"})), map[string]int{"p1 success": 2, "p1 failed": 1, "p3 success": 1}},
			"days in UTC":                   {counts(s.AggregateRunsByDayStatus(now, 0, ws)), map[string]int{"2026-03-01 success": 1, "2026-03-02 success": 1, "2026-03-01 failed": 1}},
			"days of two pipelines":         {counts(s.AggregateRunsByDayStatus(now, 0, org)), map[string]int{"2026-03-01 success": 2, "2026-03-02 success": 1, "2026-03-01 failed": 1}},
			"days two hours east":           {counts(s.AggregateRunsByDayStatus(now, 120, ws)), map[string]int{"2026-03-02 success": 2, "2026-03-02 failed": 1}},
		} {
			if !maps.Equal(test.got, test.want) {
				t.Errorf("%s: %v, want %v", name, test.got, test.want)
			}
		}
		for _, test := range []struct {
			scope RunScope
			limit int
			want  string
		}{{org, 10, "r2 r4 r1 r6"}, {ws, 10, "r2 r1 r6"}, {ws, 2, "r2 r1"}} {
			ids, err := s.ListRunIDsByStatus("success", test.scope, test.limit)
			must(t, err)
			if got := strings.ReplaceAll(strings.Join(ids, " "), prefix, ""); got != test.want {
				t.Errorf("%+v: %s, want %s", test.scope, got, test.want)
			}
		}
		none, err := s.ListRunIDsByStatus("success", RunScope{OrgID: prefix + "none"}, 10)
		if none == nil || len(none) != 0 || err != nil {
			t.Errorf("without a run: %#v, %v", none, err)
		}
	})
}

func TestWhatStartedARun(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		scopedRuns(t, s, prefix)
		ada := prefix + "ada"
		first := models.RunAttribution{Kind: models.RunTriggerKindSchedule}
		byAda := models.RunAttribution{Kind: models.RunTriggerKindUser, UserID: ada, UserName: "Ada", TokenName: "ci", OnBehalfOf: "bob"}
		must(t, s.SetRunAttribution(prefix+"r1", &first))
		for _, id := range []string{"r1", "r2", "r4", "r5"} {
			must(t, s.SetRunAttribution(prefix+id, &byAda))
		}
		must(t, s.SetRunAttribution(prefix+"r3", &first))
		wantError(t, s.SetRunAttribution(prefix+"r3", &models.RunAttribution{Kind: "magic"}), `unknown kind "magic"`)

		got, err := s.GetRunAttribution([]string{prefix + "r1", prefix + "r3", prefix + "r6"})
		must(t, err)
		if want := map[string]models.RunAttribution{prefix + "r1": byAda, prefix + "r3": first}; !reflect.DeepEqual(got, want) {
			t.Errorf("read %+v", got)
		}

		started := func(want string, ids []string, err error) {
			t.Helper()
			must(t, err)
			if got := strings.ReplaceAll(strings.Join(ids, " "), prefix, ""); got != want {
				t.Errorf("started %q, want %q", got, want)
			}
		}
		ids, err := s.ListRunIDsStartedBy(ada, 10)
		started("r5 r4 r2 r1", ids, err)
		ids, err = s.ListRunIDsStartedBy(ada, 2)
		started("r5 r4", ids, err)
		in := s.(interface {
			ListRunIDsStartedByIn(scope tenancy.Scope, userID string, limit int) ([]string, error)
			TenancyOwner(resource, id string) (string, string, error)
		})
		w1 := tenancy.New(prefix+"org", prefix+"w1", []string{prefix + "w1"}, tenancy.ActorPerson)
		ids, err = in.ListRunIDsStartedByIn(w1, ada, 10)
		started("r2 r1", ids, err)
		ids, err = in.ListRunIDsStartedByIn(w1, ada, 1)
		started("r2", ids, err)

		if org, ws, err := in.TenancyOwner("runs", prefix+"r4"); org != prefix+"org" || ws != prefix+"w2" || err != nil {
			t.Errorf("owner: %s, %s, %v", org, ws, err)
		}
		if _, _, err := in.TenancyOwner("runs", prefix+"none"); !errors.Is(err, ErrNotVisible) {
			t.Errorf("owner of no run: %v", err)
		}

		must(t, s.DeleteRunAttribution([]string{prefix + "r5", prefix + "r2"}))
		ids, err = s.ListRunIDsStartedBy(ada, 10)
		started("r4 r1", ids, err)
	})
}

func TestProvenanceOfARun(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		scopedRuns(t, s, prefix)
		a := models.NodeProvenance{RunID: prefix + "r1", NodeID: "a", Output: &models.DatasetFact{Digest: "sha256:1"}, RecordedAt: testTime}
		b := models.NodeProvenance{RunID: prefix + "r1", NodeID: "b", Inputs: []models.DatasetFact{{Node: "a", Digest: "sha256:2"}}, RecordedAt: testTime}
		other := models.NodeProvenance{RunID: prefix + "r2", NodeID: "a", RecordedAt: testTime}
		must(t, s.SaveNodeProvenance(&b))
		must(t, s.SaveNodeProvenance(&other))
		must(t, s.SaveNodeProvenance(&models.NodeProvenance{RunID: a.RunID, NodeID: "a"}))
		must(t, s.SaveNodeProvenance(&a)) // the last attempt counts
		a.RecordedAt, b.RecordedAt, other.RecordedAt = utcTime, utcTime, utcTime

		got, err := s.GetRunProvenance(prefix + "r1")
		must(t, err)
		if want := []models.NodeProvenance{a, b}; !reflect.DeepEqual(got, want) {
			t.Errorf("read %+v\nwant %+v", got, want)
		}
		byRun, err := s.(interface {
			GetNodeProvenanceForRuns([]string) (map[string][]models.NodeProvenance, error)
		}).GetNodeProvenanceForRuns([]string{prefix + "r1", prefix + "r2", prefix + "r3"})
		must(t, err)
		if want := map[string][]models.NodeProvenance{a.RunID: {a, b}, other.RunID: {other}}; !reflect.DeepEqual(byRun, want) {
			t.Errorf("of runs %+v", byRun)
		}

		// Facts of another shape hide their own node and no other.
		_, err = sqlStoreOf(t, s).exec(`UPDATE run_provenance SET facts = '[1]' WHERE run_id = ? AND node_id = 'a'`, a.RunID)
		must(t, err)
		if got, err = s.GetRunProvenance(prefix + "r1"); len(got) != 1 || err != nil {
			t.Errorf("with one that cannot be decoded: %+v, %v", got, err)
		}

		// The last records of some nodes, over the runs of one pipeline.
		recent := func(pipeline string, nodes []string, limit int) (out []string) {
			t.Helper()
			records, err := s.(interface {
				GetRecentNodeProvenance(string, []string, int) ([]models.NodeProvenance, error)
			}).GetRecentNodeProvenance(prefix+pipeline, nodes, limit)
			must(t, err)
			for _, record := range records {
				out = append(out, strings.TrimPrefix(record.RunID, prefix)+"/"+record.NodeID)
				if record.NodeID == "dbt" && (len(record.Relations) != 1 || record.Relations[0].Name != "shop."+record.RunID || record.Relations[0].Model != "model.a") {
					t.Errorf("relations %+v", record.Relations)
				}
			}
			return out
		}
		for i, run := range []string{"r1", "r2", "r3", "r4"} {
			must(t, s.SaveNodeProvenance(&models.NodeProvenance{RunID: prefix + run, NodeID: "dbt", RecordedAt: testTime.Add(time.Duration(i) * time.Minute),
				Relations: []models.BuiltRelation{{Name: "shop." + prefix + run, Model: "model.a"}}}))
		}
		for _, c := range []struct {
			pipeline string
			nodes    []string
			limit    int
			want     string
		}{
			{"p1", []string{"dbt"}, 2, "r3/dbt r2/dbt"},
			{"p1", []string{"dbt"}, 9, "r3/dbt r2/dbt r1/dbt"},
			{"p1", []string{"dbt", "b"}, 1, "r3/dbt r1/b"},
			{"p2", []string{"dbt"}, 9, "r4/dbt"},
			{"p3", []string{"dbt"}, 9, ""},
			{"p1", nil, 9, ""},
		} {
			if got := strings.Join(recent(c.pipeline, c.nodes, c.limit), " "); got != c.want {
				t.Errorf("the last %d of %v in %s: %q, want %q", c.limit, c.nodes, c.pipeline, got, c.want)
			}
		}
	})
}
