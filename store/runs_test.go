package store

import (
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// utcTime is testTime as the store returns it.
var utcTime = testTime.UTC()

// fullRun has a value in every field that is stored.
func fullRun(prefix string) *models.Run {
	started, finished := utcTime, utcTime.Add(time.Minute)
	from, to := utcTime.Add(-time.Hour), utcTime.Add(-time.Second)
	return &models.Run{
		ID: common.NewID(), PipelineID: prefix + "p", Status: models.RunStatusFailed, StartedAt: &started, FinishedAt: &finished,
		TraceID: "trace", Error: "no", Params: map[string]string{"day": "1"}, PipelineVersion: 3, ResumedFromRunID: "earlier",
		OrgID: "org", CancelRequested: true, Trigger: "scheduled", DataIntervalStart: &from, DataIntervalEnd: &to,
	}
}

func TestARunReadsBackAsItWasStored(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		seedRecentRuns(t, s, prefix, utcTime, []seededRun{{"p", "0", 1}})
		full := fullRun(prefix)
		must(t, s.CreateRun(full))
		node := models.NodeRun{ID: common.NewID(), RunID: full.ID, NodeID: "n", Status: models.RunStatusSuccess}
		must(t, s.CreateNodeRun(&node))

		got, err := s.GetRun(full.ID)
		must(t, err)
		if len(got.NodeRuns) != 1 || got.NodeRuns[0].ID != node.ID {
			t.Errorf("node runs %+v", got.NodeRuns)
		}
		got.NodeRuns = nil
		if !reflect.DeepEqual(got, full) {
			t.Errorf("read back %+v, want %+v", got, full)
		}
		// The lists read it the same way.
		page, _, err := s.ListRunsByPipelineCursor(prefix+"p", "", 1)
		must(t, err)
		if len(page) != 1 || !reflect.DeepEqual(&page[0], full) {
			t.Errorf("listed %+v, want %+v", page, full)
		}

		// A second run of the same scheduled interval is refused as such.
		again := fullRun(prefix)
		if err := s.CreateRun(again); !errors.Is(err, ErrDuplicateScheduledRun) {
			t.Errorf("the same interval again: %v", err)
		}

		full.Status, full.Error, full.FinishedAt, full.Params = models.RunStatusRunning, "", nil, nil
		must(t, s.UpdateRun(full))
		got, err = s.GetRun(full.ID)
		must(t, err)
		if got.NodeRuns = nil; !reflect.DeepEqual(got, full) {
			t.Errorf("updated %+v, want %+v", got, full)
		}
		wantError(t, s.UpdateRun(&models.Run{ID: prefix + "none"}), "run not found")
		if _, err := s.GetRun(prefix + "none"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a run that is not there: %v", err)
		}
	})
}

func TestARunsParametersAreReadByGetRunOnly(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		seedRecentRuns(t, s, prefix, utcTime, []seededRun{{"p", "0", 1}})
		run := &models.Run{ID: common.NewID(), PipelineID: prefix + "p", Status: models.RunStatusPending,
			Parameters: map[string]any{"region": "emea", "days": []any{"1"}}}
		undone := errors.New("undone")
		if err := sqlStoreOf(t, s).WithTx(func(tx *sql.Tx) error { return errors.Join(s.CreateRunTx(tx, run), undone) }); !errors.Is(err, undone) {
			t.Fatal(err)
		}
		if _, err := s.GetRun(run.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a run whose transaction was rolled back: %v", err)
		}
		must(t, sqlStoreOf(t, s).WithTx(func(tx *sql.Tx) error { return s.CreateRunTx(tx, run) }))
		if got, err := s.GetRun(run.ID); err != nil || got.StartedAt != nil || !reflect.DeepEqual(got.Parameters, run.Parameters) {
			t.Errorf("read back %+v, %v", got, err)
		}
		if page, _, err := s.ListRunsByPipelineCursor(prefix+"p", "", 1); err != nil || len(page) != 1 || page[0].ID != run.ID || page[0].Parameters != nil {
			t.Errorf("listed %+v, %v", page, err)
		}
	})
}

func TestRunsAreListedNewestFirst(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		seedRecentRuns(t, s, prefix, utcTime, []seededRun{{"p", "r1", 3}, {"p", "r2", 1}, {"p", "r3", 2}, {"q", "r4", 0}})
		must(t, s.CreateRun(&models.Run{ID: prefix + "r0", PipelineID: prefix + "p", Status: models.RunStatusPending}))
		check := func(what string, runs []models.Run, want string) {
			t.Helper()
			var got []string
			for _, r := range runs {
				got = append(got, strings.TrimPrefix(r.ID, prefix))
			}
			if strings.Join(got, " ") != want {
				t.Errorf("%s: %v, want %s", what, got, want)
			}
		}
		runs, err := s.ListRunsByPipeline(prefix+"p", 3)
		must(t, err)
		check("by start, waiting ones first", runs, "r0 r2 r3")

		first, more, err := s.ListRunsByPipelineCursor(prefix+"p", "", 2)
		must(t, err)
		check("the first page", first, "r3 r2")
		second, last, err := s.ListRunsByPipelineCursor(prefix+"p", first[1].ID, 2)
		must(t, err)
		check("the second page", second, "r1 r0")
		if !more || last {
			t.Errorf("another page after the first: %v, after the second: %v", more, last)
		}

		page, total, err := s.ListRunsByPipelinePaged(prefix+"p", 2, 1)
		must(t, err)
		check("from the second run", page, "r2 r1")
		if total != 4 {
			t.Errorf("%d runs in total", total)
		}
	})
}

// Every change of a run's status that several callers can ask for at once has
// one winner, and only from the status it is for.
func TestAStatusIsTakenOnce(t *testing.T) {
	type transitions interface {
		Store
		PendingRunClaimer
		PendingRunCanceller
		WaitingRunCanceller
		RunCancelRequester
		RunCancelRequestReader
	}
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		seedRecentRuns(t, st, prefix, utcTime, []seededRun{{"p", "r1", 1}})
		s := st.(transitions)
		at := utcTime.Add(time.Hour)
		for name, c := range map[string]struct {
			from, to models.RunStatus
			errMsg   string
			take     func(id string) (bool, error)
		}{
			"claim pending":  {models.RunStatusPending, models.RunStatusRunning, "", func(id string) (bool, error) { return s.ClaimPendingRun(id, prefix+"p", at, "trace") }},
			"cancel pending": {models.RunStatusPending, models.RunStatusCancelled, "cancelled by user", func(id string) (bool, error) { return s.CancelPendingRun(id, at) }},
			"claim waiting":  {models.RunStatusWaiting, models.RunStatusRunning, "", s.ClaimWaitingRun},
			"cancel waiting": {models.RunStatusWaiting, models.RunStatusCancelled, "cancelled by user", func(id string) (bool, error) { return s.CancelWaitingRun(id, at) }},
			"fail waiting":   {models.RunStatusWaiting, models.RunStatusFailed, "late", func(id string) (bool, error) { return s.FailWaitingRun(id, at, "late") }},
		} {
			create := func(status models.RunStatus) string {
				id := common.NewID()
				must(t, s.CreateRun(&models.Run{ID: id, PipelineID: prefix + "p", Status: status}))
				return id
			}
			for _, status := range []models.RunStatus{models.RunStatusPending, models.RunStatusWaiting, models.RunStatusRunning, models.RunStatusSuccess} {
				id := create(status)
				first, err := c.take(id)
				must(t, err)
				second, err := c.take(id)
				must(t, err)
				if first != (status == c.from) || second {
					t.Errorf("%s of a run that is %s: %v, then %v", name, status, first, second)
				}
				run, err := s.GetRun(id)
				must(t, err)
				if !first {
					if run.Status != status {
						t.Errorf("%s changed a run that is %s to %s", name, status, run.Status)
					}
					continue
				}
				if run.Status != c.to || run.Error != c.errMsg {
					t.Errorf("%s: %s %q", name, run.Status, run.Error)
				}
				if ended := run.FinishedAt != nil && run.FinishedAt.Equal(at); ended != (c.to != models.RunStatusRunning) {
					t.Errorf("%s: finished at %v", name, run.FinishedAt)
				}
				if started := run.StartedAt != nil && run.StartedAt.Equal(at) && run.TraceID == "trace"; started != (name == "claim pending") {
					t.Errorf("%s: started at %v, trace %q", name, run.StartedAt, run.TraceID)
				}
			}
		}

		id := common.NewID()
		must(t, s.CreateRun(&models.Run{ID: id, PipelineID: prefix + "p", Status: models.RunStatusPending}))
		if taken, err := s.ClaimPendingRun(id, prefix+"q", at, ""); taken || err != nil {
			t.Errorf("claimed for another pipeline: %v, %v", taken, err)
		}
		for _, status := range []models.RunStatus{models.RunStatusPending, models.RunStatusRunning, models.RunStatusWaiting, models.RunStatusSuccess, models.RunStatusCancelled} {
			run := &models.Run{ID: common.NewID(), PipelineID: prefix + "p", Status: status}
			must(t, s.CreateRun(run))
			asked, err := s.RequestRunCancel(run.ID)
			must(t, err)
			seen, err := s.RunCancelRequested(run.ID)
			must(t, err)
			if want := status != models.RunStatusSuccess && status != models.RunStatusCancelled; asked != want || seen != want {
				t.Errorf("asked to cancel a run that is %s: %v, seen: %v", status, asked, seen)
			}
		}
	})
}

func TestTheChildrenOfARun(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		seedRecentRuns(t, st, prefix, utcTime, []seededRun{{"p", "r1", 1}})
		s, finished := st.(ChildRunStore), utcTime
		parent := prefix + "r1"
		if child, err := s.ChildRun(parent, "call"); child != nil || err != nil {
			t.Errorf("before the call: %v, %v", child, err)
		}
		var ids []string
		for _, node := range []string{"call", "call", "other"} {
			child := &models.Run{ID: common.NewID(), PipelineID: prefix + "p", Status: models.RunStatusSuccess, FinishedAt: &finished, ParentRunID: parent, ParentNodeID: node}
			must(t, st.CreateRun(child))
			ids = append(ids, child.ID)
		}
		child, err := s.ChildRun(parent, "call")
		must(t, err)
		if want := (&models.Run{ID: ids[1], Status: models.RunStatusSuccess, FinishedAt: &finished, ParentRunID: parent, ParentNodeID: "call"}); !reflect.DeepEqual(child, want) {
			t.Errorf("child %+v, want the latest, %+v", child, want)
		}
		if got, err := s.ChildRunIDs(parent); err != nil || !slices.Equal(slices.Sorted(slices.Values(got)), ids) {
			t.Errorf("children %v, %v, want %v", got, err, ids)
		}
	})
}

func TestParkedWaitsOnBothDatabases(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		before, err := s.CountParkedWaits()
		must(t, err)
		wait := func(id string, poll, expires time.Duration) models.ParkedWait {
			w := models.ParkedWait{RunID: prefix + id, PipelineID: "p", NodeID: "n", Condition: "{}", PollInterval: 50,
				NextPollAt: utcTime.Add(poll), ExpiresAt: utcTime.Add(expires), CreatedAt: utcTime}
			must(t, s.CreateParkedWait(&w))
			return w
		}
		due := func() []models.ParkedWait {
			t.Helper()
			var mine []models.ParkedWait
			all, err := s.ListDueParkedWaits(utcTime, 1000)
			must(t, err)
			for _, w := range all {
				if strings.HasPrefix(w.RunID, prefix) {
					mine = append(mine, w)
				}
			}
			return mine
		}
		expired := wait("expired", time.Minute, 0)
		polled := wait("polled", -time.Minute, time.Hour)
		later := wait("later", time.Minute, time.Hour)
		if got := due(); !reflect.DeepEqual(got, []models.ParkedWait{polled, expired}) {
			t.Errorf("due %+v, want %+v first", got, polled)
		}
		if got, err := s.ListDueParkedWaits(utcTime, 1); len(got) != 1 || err != nil {
			t.Errorf("one of them: %+v, %v", got, err)
		}
		must(t, s.BumpParkedWait(polled.RunID, utcTime.Add(time.Minute)))
		if got := due(); len(got) != 1 || got[0].RunID != expired.RunID {
			t.Errorf("after the bump %+v are due", got)
		}
		if n, err := s.CountParkedWaits(); n != before+3 || err != nil {
			t.Errorf("%d waits, %v, want %d", n, err, before+3)
		}
		for _, w := range []models.ParkedWait{expired, polled, later} {
			first, err := s.DeleteParkedWait(w.RunID)
			must(t, err)
			second, err := s.DeleteParkedWait(w.RunID)
			must(t, err)
			if !first || second {
				t.Errorf("deleted %s: %v, then %v", w.RunID, first, second)
			}
		}
	})
}
