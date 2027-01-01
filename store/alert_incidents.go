package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// Incident ownership on alerts (brokoli-ee#242).
//
// The alert inbox had read and dismissed, both stored on the alert row
// and therefore shared by the whole organization: one person marking an
// alert read marked it read for everyone, and nobody could say "I am on
// this".
//
// Two changes, and they are deliberately different shapes.
//
// Assignment, acknowledgement and resolution are properties of the
// INCIDENT: exactly one person owns a failure at a time, and the whole
// organization should see the same answer. Those are columns on the
// alert.
//
// Read state is a property of the PERSON. It goes in its own table, so
// two people reading the same alert do not overwrite each other.

// migrateAlertIncidents is called from both dialects. Written once so a
// column cannot reach one path and not the other, which is how the
// enterprise invite feature shipped broken on Postgres.
func migrateAlertIncidents(db *sql.DB, dialect string) {
	ifNotExists := ""
	timestamp := "TEXT"
	if dialect == "postgres" {
		// SQLite has no ADD COLUMN IF NOT EXISTS and errors on a
		// duplicate, which is fine to ignore; Postgres has it and errors
		// on other things, which is not.
		ifNotExists = "IF NOT EXISTS "
		timestamp = "TIMESTAMPTZ"
	}
	for _, col := range []struct{ name, typ string }{
		{"assignee_user_id", "TEXT NOT NULL DEFAULT ''"},
		{"acknowledged_at", timestamp},
		{"acknowledged_by", "TEXT NOT NULL DEFAULT ''"},
		{"resolved_at", timestamp},
		{"resolved_by", "TEXT NOT NULL DEFAULT ''"},
	} {
		_, _ = db.Exec(fmt.Sprintf(`ALTER TABLE alerts ADD COLUMN %s%s %s`, ifNotExists, col.name, col.typ))
	}
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_alerts_assignee ON alerts(assignee_user_id)`)

	// Read state, per person. The alert's own read_at column stays: it is
	// what every alert written before this has, and dropping it would
	// mark the entire backlog unread for everyone at once.
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS alert_reads (
		alert_id TEXT NOT NULL,
		user_id TEXT NOT NULL,
		read_at ` + timestamp + ` NOT NULL,
		PRIMARY KEY (alert_id, user_id)
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_alert_reads_user ON alert_reads(user_id)`)
}

// ErrAlertNotFound is returned when an alert does not exist in the
// caller's organization. It does not distinguish "no such alert" from
// "belongs to another tenant": telling them apart would confirm the
// existence of another organization's alert.
var ErrAlertNotFound = errors.New("alert not found")

// AlertState is the incident lifecycle a caller can filter on.
type AlertState string

const (
	AlertStateOpen         AlertState = "open"
	AlertStateAcknowledged AlertState = "acknowledged"
	AlertStateResolved     AlertState = "resolved"
)

// ValidAlertState reports whether a filter value is one this build
// understands. An unrecognised value is refused rather than ignored: a
// filter that silently does nothing returns every alert, and the caller
// reads that as "these are the open ones".
func ValidAlertState(s AlertState) bool {
	switch s {
	case AlertStateOpen, AlertStateAcknowledged, AlertStateResolved:
		return true
	}
	return false
}

// AlertQuery is how a caller narrows the inbox.
type AlertQuery struct {
	OrgID string
	// UserID is who is asking. It decides read state, and it is what
	// AssigneeIsCaller resolves to.
	UserID string
	// State filters by incident lifecycle; empty means every state.
	State AlertState
	// AssigneeIsCaller restricts to alerts assigned to UserID. There is
	// deliberately no "assignee is this other person" option: that is a
	// different question with a different access rule.
	AssigneeIsCaller bool
	// AssigneeUserIDs restricts to a set of people, used by enterprise to
	// answer "this team's incidents" after resolving the team's members.
	// Empty means no restriction.
	AssigneeUserIDs []string
	UnreadOnly      bool
	Limit           int
	// Scope, when set, keeps the list to what the request's scope lists
	// (ADR-049). The scoped store sets it; handlers do not.
	Scope *tenancy.Scope
}

// stateClause is the filter on alerts a for a lifecycle state.
//
// Open means neither acknowledged nor resolved. Acknowledged means
// acknowledged and not yet resolved -- an incident somebody is on, which
// is what the word is for; leaving resolved ones in it would make the
// "who is working on what" list grow for ever.
func stateClause(s AlertState) string {
	switch s {
	case AlertStateOpen:
		return " AND a.acknowledged_at IS NULL AND a.resolved_at IS NULL"
	case AlertStateAcknowledged:
		return " AND a.acknowledged_at IS NOT NULL AND a.resolved_at IS NULL"
	case AlertStateResolved:
		return " AND a.resolved_at IS NOT NULL"
	}
	return ""
}

// QueryAlerts lists the alerts q asks for, newest first. A dismissed alert
// is never listed; its row stays, so that a dismissal can be looked up.
//
// Read state is the person's own mark if there is one, and otherwise the
// alert's shared one. The shared one is what alerts marked before read state
// was per person have: they stay read for everyone.
func (s sqlStore) QueryAlerts(q AlertQuery) ([]models.Alert, error) {
	where := "a.org_id = ? AND a.dismissed_at IS NULL" + stateClause(q.State)
	args := []any{q.UserID, q.OrgID}
	if q.AssigneeIsCaller {
		where += " AND a.assignee_user_id = ?"
		args = append(args, q.UserID)
	}
	if q.Scope != nil {
		filter, fargs, err := q.Scope.ListFilter("alerts", "a")
		if err != nil {
			return nil, err
		}
		where += " AND " + filter
		args = append(args, fargs...)
	}
	if len(q.AssigneeUserIDs) > 0 {
		marks, ids := inList(q.AssigneeUserIDs)
		where += " AND a.assignee_user_id IN " + marks
		args = append(args, ids...)
	}
	if q.UnreadOnly {
		where += " AND a.read_at IS NULL AND r.read_at IS NULL"
	}
	where += " ORDER BY a.created_at DESC"
	if q.Limit > 0 {
		where += " LIMIT ?"
		args = append(args, q.Limit)
	}
	alerts, err := collect(s, scanAlert, `SELECT a.id, a.org_id, a.kind, a.severity, a.title, a.body,
		a.pipeline_id, a.pipeline_name, a.run_id, a.created_at, COALESCE(r.read_at, a.read_at), a.dismissed_at,
		a.assignee_user_id, a.assignee_reason, a.acknowledged_at, a.acknowledged_by, a.resolved_at, a.resolved_by
		FROM alerts a LEFT JOIN alert_reads r ON r.alert_id = a.id AND r.user_id = ?
		WHERE `+where, args...)
	return alerts, wrapStoreErr("QueryAlerts", q.OrgID, err)
}

func scanAlert(row scanner) (*models.Alert, error) {
	var a models.Alert
	err := row.Scan(&a.ID, &a.OrgID, &a.Kind, &a.Severity, &a.Title, &a.Body,
		&a.PipelineID, &a.PipelineName, &a.RunID,
		dbTime{&a.CreatedAt}, dbTimePtr{&a.ReadAt}, dbTimePtr{&a.DismissedAt},
		&a.AssigneeUserID, &a.AssigneeReason, dbTimePtr{&a.AcknowledgedAt}, &a.AcknowledgedBy, dbTimePtr{&a.ResolvedAt}, &a.ResolvedBy)
	return &a, err
}

// AlertAssigner says who a new alert is for and why, as in "on call for
// Warehouse", or nobody. It runs before the alert is stored, so it answers
// fast, and answers nobody when it cannot tell.
type AlertAssigner func(a *models.Alert) (userID, reason string)

// SetAlertAssigner has every alert that is created without an assignee go to
// the person that assign names. Call it before the store is used.
func (s *sqlStore) SetAlertAssigner(assign AlertAssigner) { s.assign = assign }

func (s sqlStore) CreateAlert(a *models.Alert) error {
	if a.AssigneeUserID == "" && s.assign != nil {
		a.AssigneeUserID, a.AssigneeReason = s.assign(a)
	}
	_, err := s.exec(`INSERT INTO alerts (id, org_id, kind, severity, title, body, pipeline_id, pipeline_name, run_id, created_at, read_at, dismissed_at,
			assignee_user_id, assignee_reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.OrgID, a.Kind, a.Severity, a.Title, a.Body, a.PipelineID, a.PipelineName, a.RunID,
		s.at(a.CreatedAt), s.atOrNull(a.ReadAt), s.atOrNull(a.DismissedAt), a.AssigneeUserID, a.AssigneeReason)
	return wrapStoreErr("CreateAlert", a.ID, err)
}

// changeAlert runs a write to one alert of an organization. An alert that
// is not there, or is another organization's, is ErrAlertNotFound and not a
// silent success.
func (s sqlStore) changeAlert(op, alertID, statement string, args ...any) error {
	result, err := s.exec(statement, args...)
	if err != nil {
		return wrapStoreErr(op, alertID, err)
	}
	if n, err := result.RowsAffected(); err == nil && n == 0 {
		return ErrAlertNotFound
	}
	return nil
}

// DismissAlert fails for an alert that was already dismissed.
func (s sqlStore) DismissAlert(orgID, id string) error {
	return s.changeAlert("DismissAlert", id, `UPDATE alerts SET dismissed_at = ? WHERE id = ? AND org_id = ? AND dismissed_at IS NULL`,
		s.at(time.Now()), id, orgID)
}

// SetAlertAssignee assigns an alert, or unassigns it when userID is empty.
func (s sqlStore) SetAlertAssignee(orgID, alertID, userID string) error {
	return s.changeAlert("SetAlertAssignee", alertID, `UPDATE alerts SET assignee_user_id = ?, assignee_reason = '' WHERE id = ? AND org_id = ?`,
		userID, alertID, orgID)
}

// AcknowledgeAlert records that userID is on it, and assigns it to them when
// it is nobody's: an incident is never acknowledged and unowned. An existing
// assignment is left alone.
func (s sqlStore) AcknowledgeAlert(orgID, alertID, userID string) error {
	return s.changeAlert("AcknowledgeAlert", alertID, `UPDATE alerts SET acknowledged_at = ?, acknowledged_by = ?,
		assignee_user_id = CASE WHEN assignee_user_id = '' THEN ? ELSE assignee_user_id END
		WHERE id = ? AND org_id = ?`,
		s.at(time.Now()), userID, userID, alertID, orgID)
}

// ResolveAlert marks an incident dealt with.
func (s sqlStore) ResolveAlert(orgID, alertID, userID string) error {
	return s.changeAlert("ResolveAlert", alertID, `UPDATE alerts SET resolved_at = ?, resolved_by = ? WHERE id = ? AND org_id = ?`,
		s.at(time.Now()), userID, alertID, orgID)
}

// The shared read state, for a deployment where callers have no identity.

func (s sqlStore) CountUnreadAlerts(orgID string) (int, error) {
	n, err := s.count(`SELECT COUNT(*) FROM alerts WHERE org_id = ? AND read_at IS NULL AND dismissed_at IS NULL`, orgID)
	return n, wrapStoreErr("CountUnreadAlerts", orgID, err)
}

// MarkAlertRead keeps the first time for an alert that was already read.
func (s sqlStore) MarkAlertRead(orgID, id string) error {
	return s.changeAlert("MarkAlertRead", id, `UPDATE alerts SET read_at = COALESCE(read_at, ?) WHERE id = ? AND org_id = ?`,
		s.at(time.Now()), id, orgID)
}

func (s sqlStore) MarkAllAlertsRead(orgID string) error {
	_, err := s.exec(`UPDATE alerts SET read_at = ? WHERE org_id = ? AND read_at IS NULL`, s.at(time.Now()), orgID)
	return wrapStoreErr("MarkAllAlertsRead", orgID, err)
}

// Read state per person.

var errNoAlertReader = errors.New("mark alerts read: no caller identity")

// MarkAlertReadBy records that one person read one alert. It selects the
// alert it marks, so another organization's cannot be marked.
func (s sqlStore) MarkAlertReadBy(orgID, alertID, userID string) error {
	if userID == "" {
		return errNoAlertReader
	}
	return s.changeAlert("MarkAlertReadBy", alertID, markAlertsRead("a.id = ? AND a.org_id = ?"),
		userID, s.at(time.Now()), alertID, orgID)
}

// MarkAllAlertsReadIn marks every undismissed alert the scope lists read
// for one person: the current workspace's, not the organization's.
func (s sqlStore) MarkAllAlertsReadIn(scope tenancy.Scope, userID string) error {
	if userID == "" {
		return errNoAlertReader
	}
	filter, args, err := scope.ListFilter("alerts", "a")
	if err != nil {
		return err
	}
	_, err = s.exec(markAlertsRead("a.org_id = ? AND a.dismissed_at IS NULL AND "+filter),
		append([]any{userID, s.at(time.Now()), scope.OrgID}, args...)...)
	return wrapStoreErr("MarkAllAlertsReadIn", scope.OrgID, err)
}

// markAlertsRead is the statement that marks the alerts a which meet where.
// Its first two arguments are the person and the time.
func markAlertsRead(where string) string {
	return `INSERT INTO alert_reads (alert_id, user_id, read_at)
		SELECT a.id, ?, ? FROM alerts a WHERE ` + where + `
		ON CONFLICT (alert_id, user_id) DO UPDATE SET read_at = excluded.read_at`
}

// CountUnreadAlertsIn counts what one person has not read of the alerts the
// scope lists.
func (s sqlStore) CountUnreadAlertsIn(scope tenancy.Scope, userID string) (int, error) {
	filter, args, err := scope.ListFilter("alerts", "a")
	if err != nil {
		return 0, err
	}
	n, err := s.count(`SELECT COUNT(*) FROM alerts a
		WHERE a.org_id = ? AND a.dismissed_at IS NULL AND a.read_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM alert_reads r WHERE r.alert_id = a.id AND r.user_id = ?)
		AND `+filter, append([]any{scope.OrgID, userID}, args...)...)
	return n, wrapStoreErr("CountUnreadAlertsIn", scope.OrgID, err)
}
