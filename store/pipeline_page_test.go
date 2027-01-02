package store

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// A page is the part of the whole list that sorting and filtering it in Go
// gives, for any query.
func TestAPageOfPipelinesIsAPartOfTheList(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		rng := rand.New(rand.NewPCG(14, 34))
		org, workspace := prefix+"org", prefix+"ws"
		words := []string{"Orders", "orders", "100%", "a_b", `back\slash`, "\u00c9t\u00e9", "\u00e9t\u00e9", "daily", "Z", "x<y"}
		statuses := []models.RunStatus{models.RunStatusSuccess, models.RunStatusFailed, models.RunStatusRunning, models.RunStatusWaiting,
			models.RunStatusPending, models.RunStatusCancelled, models.RunStatusBlocked}
		pick := func(from []string) string { return from[rng.IntN(len(from))] }
		base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

		type entry struct {
			p       models.Pipeline
			group   string
			started time.Time
		}
		var all []entry
		for i := range 60 {
			p := models.Pipeline{ID: fmt.Sprintf("%sp%02d", prefix, i), OrgID: org, WorkspaceID: workspace, Enabled: rng.IntN(4) > 0, Draft: rng.IntN(5) == 0,
				Name: pick(words) + " " + pick(words), Description: pick(words), CreatedAt: base, UpdatedAt: base.Add(time.Duration(rng.IntN(20)) * time.Hour)}
			for range rng.IntN(3) {
				p.Tags = append(p.Tags, pick(words))
			}
			for n := range rng.IntN(4) {
				p.Nodes = append(p.Nodes, models.Node{ID: fmt.Sprint("n", n), Type: "code", Name: "N"})
			}
			if i >= 50 { // others, which no page has
				p.Tags = []string{"theirs"}
				if p.OrgID = prefix + "other"; i >= 55 {
					p.OrgID, p.WorkspaceID = org, prefix+"elsewhere"
				}
			}
			if err := s.CreatePipeline(&p); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.DeletePipeline(p.ID) })
			e := entry{p: p, group: PipelineNeverRun}
			for n := range rng.IntN(4) {
				r := models.Run{ID: fmt.Sprintf("%sr%02d-%d", prefix, i, n), PipelineID: p.ID, OrgID: p.OrgID, Status: statuses[rng.IntN(len(statuses))]}
				if r.Status != models.RunStatusPending {
					at := base.Add(time.Duration(n*100+rng.IntN(100)) * time.Hour)
					r.StartedAt = &at
				}
				if err := s.CreateRun(&r); err != nil {
					t.Fatal(err)
				}
			}
			recent, err := s.ListRecentRunsByPipelineIDs([]string{p.ID}, 1)
			if err != nil {
				t.Fatal(err)
			}
			if runs := recent[p.ID]; len(runs) > 0 {
				if runs[0].StartedAt != nil {
					e.started = *runs[0].StartedAt
				}
				switch runs[0].Status {
				case models.RunStatusSuccess:
					e.group = PipelineHealthy
				case models.RunStatusFailed:
					e.group = PipelineFailing
				case models.RunStatusRunning, models.RunStatusWaiting, models.RunStatusPending:
					e.group = PipelineActive
				default:
					e.group = ""
				}
			}
			if i < 50 {
				all = append(all, e)
			}
		}
		health := func(e entry) string {
			if e.p.Draft {
				return PipelineDraft
			}
			if !e.p.Enabled {
				return PipelinePaused
			}
			return e.group
		}
		attention := func(e entry) int64 {
			switch {
			case e.group == PipelineFailing:
				return 0
			case e.group == PipelineActive:
				return 1
			case e.p.Enabled && !e.p.Draft:
				return 2
			}
			return 3
		}
		wantHealth, wantTags, wantNames := map[string]int{}, map[string]bool{}, map[string]string{}
		enabled, drafts := 0, 0
		for _, e := range all {
			wantNames[e.p.ID] = e.p.Name
			if e.p.Draft {
				drafts++
			} else if e.p.Enabled {
				enabled++
			}
			wantHealth[health(e)]++
			for _, tag := range e.p.Tags {
				wantTags[tag] = true
			}
		}

		names, err := Scoped(s, tenancy.OrgOnly(org, workspace, "")).PipelineNames()
		if err != nil || !maps.Equal(names, wantNames) {
			t.Errorf("the names are %v (%v), want %v", names, err, wantNames)
		}
		// Without organizations the workspace alone decides.
		if names, err := s.PipelineNames("", prefix+"elsewhere"); err != nil || len(names) != 5 {
			t.Errorf("the other workspace has %d names (%v), want 5", len(names), err)
		}

		nonEmpty := 0
		for range 400 {
			q := PipelineQuery{PageParams: NewPageParams(1+rng.IntN(3), 1+rng.IntN(20)),
				Sort: pick([]string{"", PipelinesByName, PipelinesByLastRun, PipelinesByUpdate, PipelinesByNodes, PipelinesByAttention})}
			if rng.IntN(2) == 0 {
				q.Search = pick([]string{"ORDERS", "0%", "a_b", "_", "%", `\`, " \u00c9T\u00c9 ", "s 1", "<", "nothing"})
			}
			if rng.IntN(3) == 0 {
				q.Tag = pick(words)
			}
			if rng.IntN(4) == 0 {
				for range 1 + rng.IntN(30) { // also one of another workspace
					q.IDs = append(q.IDs, fmt.Sprintf("%sp%02d", prefix, rng.IntN(60)))
				}
			}
			if rng.IntN(3) == 0 {
				q.Health = pick([]string{PipelineHealthy, PipelineFailing, PipelineActive, PipelineNeverRun, PipelinePaused, PipelineDraft})
			}
			if rng.IntN(4) == 0 {
				q.LastRun = pick([]string{PipelineHealthy, PipelineFailing, PipelineActive, PipelineNeverRun})
			}
			want := slices.Clone(all)
			search := strings.ToLower(strings.TrimSpace(q.Search))
			has := func(text string) bool { return strings.Contains(strings.ToLower(text), search) }
			want = slices.DeleteFunc(want, func(e entry) bool {
				return !(has(e.p.Name) || has(e.p.Description) || slices.ContainsFunc(e.p.Tags, has)) ||
					q.IDs != nil && !slices.Contains(q.IDs, e.p.ID) ||
					q.Tag != "" && !slices.Contains(e.p.Tags, q.Tag) ||
					q.Health != "" && health(e) != q.Health || q.LastRun != "" && e.group != q.LastRun
			})
			page, err := Scoped(s, tenancy.OrgOnly(org, workspace, "")).PipelinePage(q)
			if err != nil {
				t.Fatalf("%+v: %v", q, err)
			}
			if page.Enabled != enabled || page.Drafts != drafts {
				t.Fatalf("%d enabled and %d drafts, want %d and %d", page.Enabled, page.Drafts, enabled, drafts)
			}
			if page.Total != len(want) || !maps.Equal(page.Health, wantHealth) || !slices.Equal(slices.Sorted(slices.Values(page.Tags)), slices.Sorted(maps.Keys(wantTags))) {
				t.Fatalf("%+v: %d in total, health %v, tags %q; want %d, %v, %v", q, page.Total, page.Health, page.Tags, len(want), wantHealth, wantTags)
			}

			// The databases order names each in their own way, so the names are
			// compared only with those of the page before and after them.
			keyOf := func(e entry) int64 {
				switch q.Sort {
				case PipelinesByLastRun:
					return -e.started.Unix()
				case PipelinesByUpdate:
					return -e.p.UpdatedAt.Unix()
				case PipelinesByNodes:
					return -int64(len(e.p.Nodes))
				case PipelinesByAttention:
					return attention(e)
				}
				return 0
			}
			slices.SortStableFunc(want, func(a, b entry) int { return cmp.Compare(keyOf(a), keyOf(b)) })
			from := min(q.Offset(), len(want))
			part := want[from:min(from+q.Limit(), len(want))]
			if len(page.Items) != len(part) {
				t.Fatalf("%+v: %d pipelines, want %d", q, len(page.Items), len(part))
			}
			for i, item := range page.Items {
				nonEmpty++
				at := slices.IndexFunc(want, func(e entry) bool { return e.p.ID == item.ID })
				if at < 0 || keyOf(want[at]) != keyOf(part[i]) || item.NodeCount != len(want[at].p.Nodes) {
					t.Fatalf("%+v: %q (%q) is in place %d", q, item.ID, item.Name, i)
				}
			}
		}
		if nonEmpty < 500 {
			t.Errorf("the queries found %d pipelines, which tests little", nonEmpty)
		}

		// All pages together have each pipeline once, in the order of their names.
		var sorted, ids []string
		for n := 1; n <= 8; n++ {
			page, err := s.PipelinePage(org, workspace, PipelineQuery{PageParams: NewPageParams(n, 7)})
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range page.Items {
				sorted, ids = append(sorted, strings.ToLower(p.Name)), append(ids, p.ID)
			}
		}
		if slices.Sort(ids); len(slices.Compact(ids)) != len(all) {
			t.Errorf("the pages have %d pipelines, want %d", len(ids), len(all))
		}
		// Every database puts these in the same order, whatever its language.
		var firsts []string
		for _, name := range sorted {
			if first, _, _ := strings.Cut(name, " "); first == "daily" || first == "orders" || first == "z" {
				firsts = append(firsts, first)
			}
		}
		if !slices.IsSorted(firsts) || len(slices.Compact(firsts)) != 3 {
			t.Errorf("the names begin with %q", firsts)
		}
		for _, q := range []PipelineQuery{{Health: "well"}, {IDs: make([]string, 101)}, {LastRun: PipelinePaused}, {Sort: "id"}} {
			q.PageParams = NewPageParams(1, 5)
			if _, err := s.PipelinePage(org, workspace, q); err == nil {
				t.Errorf("%+v is accepted", q)
			}
		}
	})
}
