package store

import (
	"database/sql"

	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// runCalendar counts the runs of each UTC day of the window that meet
// filter, a condition over runs r written with ? placeholders.
//
// Postgres groups by the date and writes it out once per day: formatting
// the start of every run took longer than counting them. AT TIME ZONE 'UTC'
// because a bare cast converts with the session's time zone (#611).
func runCalendar(db *sql.DB, dialect string, days int, filter string, args []any) ([]CalendarDay, error) {
	day, label, start := "substr(r.started_at, 1, 10)", "day", any(CalendarWindowStart(days))
	if dialect == "postgres" {
		day, label = "(r.started_at AT TIME ZONE 'UTC')::date", "to_char(day, 'YYYY-MM-DD')"
		start = CalendarWindowStartTime(days)
	}
	rows, err := db.Query(rewritePlaceholders(dialect, `SELECT `+label+`, total, success, failed, running FROM (
		SELECT `+day+` AS day,
			COUNT(*) AS total,
			COUNT(*) FILTER (WHERE r.status = 'success') AS success,
			COUNT(*) FILTER (WHERE r.status = 'failed') AS failed,
			COUNT(*) FILTER (WHERE r.status = 'running') AS running
		FROM runs r WHERE r.started_at >= ? AND `+filter+` GROUP BY 1) d ORDER BY day`),
		append([]any{start}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []CalendarDay
	for rows.Next() {
		var d CalendarDay
		if err := rows.Scan(&d.Date, &d.Total, &d.Success, &d.Failed, &d.Running); err != nil {
			return nil, err
		}
		result = append(result, d)
	}
	return result, rows.Err()
}

// runCalendarIn is the calendar of the runs the scope lists: the current
// workspace's, not the organization's.
func runCalendarIn(db *sql.DB, dialect string, scope tenancy.Scope, days int) ([]CalendarDay, error) {
	filter, args, err := scope.ListFilter("runs", "r")
	if err != nil {
		return nil, err
	}
	return runCalendar(db, dialect, days, filter, args)
}

// runCalendarByOrg is an organization's calendar, or every run's when orgID
// is empty.
func runCalendarByOrg(db *sql.DB, dialect string, days int, orgID string) ([]CalendarDay, error) {
	if orgID == "" {
		return runCalendar(db, dialect, days, "1 = 1", nil)
	}
	return runCalendar(db, dialect, days, "r.org_id = ?", []any{orgID})
}

func (s *SQLiteStore) GetRunCalendarIn(scope tenancy.Scope, days int) ([]CalendarDay, error) {
	return runCalendarIn(s.db, "sqlite", scope, days)
}

func (s *PostgresStore) GetRunCalendarIn(scope tenancy.Scope, days int) ([]CalendarDay, error) {
	return runCalendarIn(s.db, "postgres", scope, days)
}

func (s *SQLiteStore) GetRunCalendarByOrg(days int, orgID string) ([]CalendarDay, error) {
	return runCalendarByOrg(s.db, "sqlite", days, orgID)
}

func (s *PostgresStore) GetRunCalendarByOrg(days int, orgID string) ([]CalendarDay, error) {
	return runCalendarByOrg(s.db, "postgres", days, orgID)
}
