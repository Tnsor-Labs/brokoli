package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// alertInbox makes alerts in organizations of its own, and reads them back.
type alertInbox struct {
	t      *testing.T
	s      Store
	prefix string
}

func onEachAlertStore(t *testing.T, test func(alertInbox)) {
	recentRunsStores(t, func(t *testing.T, s Store, prefix string) {
		t.Cleanup(func() { _, _ = sqlStoreOf(t, s).exec(`DELETE FROM alerts WHERE org_id LIKE ?`, prefix+"org-%") })
		test(alertInbox{t, s, prefix})
	})
}

func (b alertInbox) org(name string) string { return b.prefix + "org-" + name }

// create adds one alert for each id, each a minute newer than the last.
func (b alertInbox) create(org string, ids ...string) {
	b.t.Helper()
	for i, id := range ids {
		must(b.t, b.s.CreateAlert(&models.Alert{
			ID: b.prefix + id, OrgID: b.org(org), Kind: models.AlertKindRunFailure, Severity: models.AlertSeverityCritical,
			Title: id, Body: "something broke", PipelineName: "Pipe", RunID: "r",
			CreatedAt: testTime.Add(time.Duration(i) * time.Minute),
		}))
	}
}

// want fails unless q lists exactly these ids, in this order.
func (b alertInbox) want(q AlertQuery, ids string) []models.Alert {
	b.t.Helper()
	q.OrgID = b.org(q.OrgID)
	alerts, err := b.s.QueryAlerts(q)
	must(b.t, err)
	var got []string
	for _, a := range alerts {
		got = append(got, strings.TrimPrefix(a.ID, b.prefix))
	}
	if strings.Join(got, " ") != ids {
		b.t.Errorf("%+v lists %q, want %q", q, got, ids)
	}
	return alerts
}

func (b alertInbox) wantUnread(org string, want int) {
	b.t.Helper()
	if n, err := b.s.CountUnreadAlerts(b.org(org)); n != want || err != nil {
		b.t.Errorf("%d unread (%v), want %d", n, err, want)
	}
}

func (b alertInbox) wantNotFound(what string, err error) {
	b.t.Helper()
	if !errors.Is(err, ErrAlertNotFound) {
		b.t.Errorf("%s: %v, want ErrAlertNotFound", what, err)
	}
}

func TestAlertsAreListedNewestFirst(t *testing.T) {
	onEachAlertStore(t, func(b alertInbox) {
		b.create("a", "old", "mid", "new")
		all := b.want(AlertQuery{OrgID: "a"}, "new mid old")
		b.want(AlertQuery{OrgID: "a", Limit: 2}, "new mid")
		if a := all[2]; !a.CreatedAt.Equal(testTime) || a.Title != "old" || a.Body != "something broke" || a.PipelineName != "Pipe" ||
			a.IsRead() || a.IsDismissed() || a.AcknowledgedAt != nil || a.ResolvedAt != nil {
			t.Errorf("read back %+v", a)
		}
	})
}

// An organization must never see, read or change another's alerts.
func TestAlertsAreKeptToTheirOrganization(t *testing.T) {
	onEachAlertStore(t, func(b alertInbox) {
		b.create("a", "a1")
		b.create("b", "b1")
		org, id := b.org("a"), b.prefix+"b1"
		b.wantNotFound("mark read", b.s.MarkAlertRead(org, id))
		b.wantNotFound("mark read by", b.s.MarkAlertReadBy(org, id, "ana"))
		b.wantNotFound("dismiss", b.s.DismissAlert(org, id))
		b.wantNotFound("assign", b.s.SetAlertAssignee(org, id, "ana"))
		b.wantNotFound("acknowledge", b.s.AcknowledgeAlert(org, id, "ana"))
		b.wantNotFound("resolve", b.s.ResolveAlert(org, id, "ana"))
		must(t, b.s.MarkAllAlertsRead(org))

		b.want(AlertQuery{OrgID: "a"}, "a1")
		if a := b.want(AlertQuery{OrgID: "b", UserID: "ana"}, "b1")[0]; a.IsRead() || a.AssigneeUserID != "" || a.ResolvedAt != nil {
			t.Errorf("the other organization's alert was changed: %+v", a)
		}
	})
}

func TestAlertsReadByNobodyInParticular(t *testing.T) {
	onEachAlertStore(t, func(b alertInbox) {
		b.create("a", "a1", "a2", "a3")
		b.wantUnread("a", 3)
		must(t, b.s.MarkAlertRead(b.org("a"), b.prefix+"a1"))
		b.wantUnread("a", 2)
		b.want(AlertQuery{OrgID: "a", UnreadOnly: true}, "a3 a2")

		first := b.want(AlertQuery{OrgID: "a"}, "a3 a2 a1")[2].ReadAt
		must(t, b.s.MarkAlertRead(b.org("a"), b.prefix+"a1"))
		if again := b.want(AlertQuery{OrgID: "a"}, "a3 a2 a1")[2].ReadAt; first == nil || again == nil || !again.Equal(*first) {
			t.Errorf("read at %v, then %v", first, again)
		}
		must(t, b.s.MarkAllAlertsRead(b.org("a")))
		b.wantUnread("a", 0)
		b.wantNotFound("an alert that does not exist", b.s.MarkAlertRead(b.org("a"), "nope"))
	})
}

func TestADismissedAlertIsHiddenAndKept(t *testing.T) {
	onEachAlertStore(t, func(b alertInbox) {
		b.create("a", "a1")
		must(t, b.s.DismissAlert(b.org("a"), b.prefix+"a1"))
		b.want(AlertQuery{OrgID: "a"}, "")
		b.wantUnread("a", 0)
		if n, err := sqlStoreOf(t, b.s).count(`SELECT COUNT(*) FROM alerts WHERE id = ?`, b.prefix+"a1"); n != 1 || err != nil {
			t.Errorf("%d rows (%v), want the alert to be kept", n, err)
		}
		b.wantNotFound("dismissed twice", b.s.DismissAlert(b.org("a"), b.prefix+"a1"))
	})
}

// Read state belongs to a person, and the limit counts what is listed: the
// unread alerts were looked for among the newest ones only, so with those
// read the list was empty while older ones were not.
func TestAlertsReadByAPerson(t *testing.T) {
	onEachAlertStore(t, func(b alertInbox) {
		org := b.org("a")
		b.create("a", "a1", "a2", "a3", "a4")
		must(t, b.s.MarkAlertRead(org, b.prefix+"a1"))
		must(t, b.s.MarkAlertReadBy(org, b.prefix+"a4", "ana"))
		must(t, b.s.MarkAlertReadBy(org, b.prefix+"a4", "ana"))
		b.want(AlertQuery{OrgID: "a", UserID: "ana", UnreadOnly: true}, "a3 a2")
		b.want(AlertQuery{OrgID: "a", UserID: "ana", UnreadOnly: true, Limit: 1}, "a3")
		b.want(AlertQuery{OrgID: "a", UserID: "abe", UnreadOnly: true, Limit: 1}, "a4")
		if a := b.want(AlertQuery{OrgID: "a", UserID: "ana"}, "a4 a3 a2 a1"); !a[0].IsRead() || a[1].IsRead() || !a[3].IsRead() {
			t.Errorf("ana sees %+v, want the first and the last read", a)
		}
		if a := b.want(AlertQuery{OrgID: "a", UserID: "abe"}, "a4 a3 a2 a1"); a[0].IsRead() || !a[3].IsRead() {
			t.Errorf("abe sees %+v, want only the last read", a)
		}
		wantError(t, b.s.MarkAlertReadBy(org, b.prefix+"a3", ""), "no caller identity")

		scope := tenancy.OrgOnly(org, "", tenancy.ActorPerson)
		unread := func(person string, want int) {
			t.Helper()
			if n, err := b.s.CountUnreadAlertsIn(scope, person); n != want || err != nil {
				t.Errorf("%s has %d unread (%v), want %d", person, n, err, want)
			}
		}
		unread("ana", 2)
		unread("abe", 3)
		must(t, b.s.MarkAllAlertsReadIn(scope, "ana"))
		unread("ana", 0)
		unread("abe", 3)
		wantError(t, b.s.MarkAllAlertsReadIn(scope, ""), "no caller identity")
	})
}

func TestAnIncidentHasOneOwner(t *testing.T) {
	onEachAlertStore(t, func(b alertInbox) {
		org := b.org("a")
		b.create("a", "a1", "a2", "a3")
		must(t, b.s.SetAlertAssignee(org, b.prefix+"a1", "ana"))
		must(t, b.s.AcknowledgeAlert(org, b.prefix+"a1", "ben"))
		must(t, b.s.AcknowledgeAlert(org, b.prefix+"a2", "ben"))
		must(t, b.s.ResolveAlert(org, b.prefix+"a2", "eva"))

		b.want(AlertQuery{OrgID: "a", State: AlertStateOpen}, "a3")
		if a := b.want(AlertQuery{OrgID: "a", State: AlertStateAcknowledged}, "a1")[0]; a.AssigneeUserID != "ana" || a.AcknowledgedBy != "ben" || a.AcknowledgedAt == nil {
			t.Errorf("acknowledged %+v, want it still ana's", a)
		}
		if a := b.want(AlertQuery{OrgID: "a", State: AlertStateResolved}, "a2")[0]; a.AssigneeUserID != "ben" || a.ResolvedBy != "eva" || a.ResolvedAt == nil {
			t.Errorf("resolved %+v, want it ben's", a)
		}
		b.want(AlertQuery{OrgID: "a", UserID: "ana", AssigneeIsCaller: true}, "a1")
		b.want(AlertQuery{OrgID: "a", AssigneeUserIDs: []string{"ana", "ben"}}, "a2 a1")
		must(t, b.s.SetAlertAssignee(org, b.prefix+"a1", ""))
		b.want(AlertQuery{OrgID: "a", UserID: "ana", AssigneeIsCaller: true}, "")
	})
}

// A host says who is on call. The alert is theirs from the moment it exists,
// until somebody gives it to another person.
func TestANewAlertGoesToWhoeverTheAssignerNames(t *testing.T) {
	onEachAlertStore(t, func(b alertInbox) {
		org := b.org("a")
		assigner, ok := b.s.(interface{ SetAlertAssigner(AlertAssigner) })
		if !ok {
			t.Fatalf("%T takes no assigner", b.s)
		}
		assigner.SetAlertAssigner(func(a *models.Alert) (string, string) {
			if a.OrgID == org && a.Title == "a1" {
				return "ana", "on call for Warehouse"
			}
			return "", ""
		})
		b.create("a", "a1", "a2")
		must(t, b.s.CreateAlert(&models.Alert{ID: b.prefix + "a3", OrgID: org, Title: "a1", AssigneeUserID: "ben", CreatedAt: testTime.Add(time.Hour)}))

		all := b.want(AlertQuery{OrgID: "a"}, "a3 a2 a1")
		for i, want := range []string{"ben/", "/", "ana/on call for Warehouse"} {
			if got := all[i].AssigneeUserID + "/" + all[i].AssigneeReason; got != want {
				t.Errorf("%s is assigned %q, want %q", all[i].ID, got, want)
			}
		}
		must(t, b.s.AcknowledgeAlert(org, b.prefix+"a1", "ana"))
		if a := b.want(AlertQuery{OrgID: "a", UserID: "ana", AssigneeIsCaller: true}, "a1")[0]; a.AssigneeReason != "on call for Warehouse" {
			t.Errorf("acknowledged, the reason is %q", a.AssigneeReason)
		}
		must(t, b.s.SetAlertAssignee(org, b.prefix+"a1", "ben"))
		if a := b.want(AlertQuery{OrgID: "a", UserID: "ben", AssigneeIsCaller: true}, "a3 a1")[1]; a.AssigneeReason != "" {
			t.Errorf("given to somebody else, the reason is still %q", a.AssigneeReason)
		}
	})
}
