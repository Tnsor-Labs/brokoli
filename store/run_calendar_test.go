package store

import (
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A run counts on its UTC day whatever time zone the database session is
// in, under its own status, and for its own organization.
func TestRunCalendarCountsByUTCDay(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { testRunCalendar(t, aggregateTestStore(t)) })
	t.Run("postgres", func(t *testing.T) {
		address, err := url.Parse(os.Getenv("BROKOLI_TEST_POSTGRES_URL"))
		if err != nil || address.Host == "" {
			t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
		}
		q := address.Query()
		q.Set("timezone", "Pacific/Auckland")
		address.RawQuery = q.Encode()
		s, err := NewPostgresStore(address.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		var zone string
		if err := s.db.QueryRow("SHOW timezone").Scan(&zone); err != nil || zone != "Pacific/Auckland" {
			t.Fatalf("the session is in %q (%v), so this would prove nothing", zone, err)
		}
		testRunCalendar(t, s)
	})
}

func testRunCalendar(t *testing.T, s Store) {
	org := "org-" + common.NewID()
	pipe := &models.Pipeline{ID: common.NewID(), Name: "calendar", OrgID: org, Nodes: []models.Node{}, Edges: []models.Edge{}}
	if err := s.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.DeletePipeline(pipe.ID) })
	midnight := CalendarWindowStartTime(1).AddDate(0, 0, -1)
	for _, r := range []struct {
		at     time.Time
		org    string
		status models.RunStatus
	}{
		{midnight.Add(-time.Second), org, models.RunStatusSuccess},
		{midnight, org, models.RunStatusSuccess},
		{midnight.Add(12 * time.Hour), org, models.RunStatusFailed},
		{midnight.Add(13 * time.Hour), org, models.RunStatusFailed},
		{midnight.Add(24*time.Hour - time.Second), org, models.RunStatusRunning},
		{midnight.Add(time.Hour), org, models.RunStatusCancelled},
		{midnight.Add(time.Hour), org + "-other", models.RunStatusSuccess},
		{midnight.AddDate(0, 0, -30), org, models.RunStatusSuccess}, // before the window
	} {
		at := r.at
		if err := s.CreateRun(&models.Run{ID: common.NewID(), PipelineID: pipe.ID, OrgID: r.org, Status: r.status, StartedAt: &at}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.GetRunCalendarByOrg(7, org)
	if err != nil {
		t.Fatal(err)
	}
	want := []CalendarDay{
		{Date: midnight.AddDate(0, 0, -1).Format("2006-01-02"), Total: 1, Success: 1},
		{Date: midnight.Format("2006-01-02"), Total: 5, Success: 1, Failed: 2, Running: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("calendar = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("day %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	all, err := s.GetRunCalendarByOrg(7, "")
	if err != nil {
		t.Fatal(err)
	}
	var onTheDay int
	for _, d := range all {
		if d.Date == want[1].Date {
			onTheDay = d.Total
		}
	}
	if onTheDay < 6 {
		t.Errorf("without an organization the day counts %d runs, want every organization's", onTheDay)
	}
}
