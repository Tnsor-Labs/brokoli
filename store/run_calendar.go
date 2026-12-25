package store

import "github.com/Tnsor-Labs/brokoli/pkg/tenancy"

// runCalendar counts the runs of each UTC day of the window that meet
// filter, a condition over runs r written with ? placeholders.
//
// Postgres groups by the date and writes it out once per day: formatting
// the start of every run took longer than counting them. AT TIME ZONE 'UTC'
// because a bare cast converts with the session's time zone (#611).
func (s sqlStore) runCalendar(days int, filter string, args ...any) ([]CalendarDay, error) {
	day, label, start := "substr(r.started_at, 1, 10)", "day", any(CalendarWindowStart(days))
	if s.dialect == "postgres" {
		day, label = "(r.started_at AT TIME ZONE 'UTC')::date", "to_char(day, 'YYYY-MM-DD')"
		start = CalendarWindowStartTime(days)
	}
	return collect(s, func(row scanner) (*CalendarDay, error) {
		var d CalendarDay
		return &d, row.Scan(&d.Date, &d.Total, &d.Success, &d.Failed, &d.Running)
	}, `SELECT `+label+`, total, success, failed, running FROM (
		SELECT `+day+` AS day,
			COUNT(*) AS total,
			COUNT(*) FILTER (WHERE r.status = 'success') AS success,
			COUNT(*) FILTER (WHERE r.status = 'failed') AS failed,
			COUNT(*) FILTER (WHERE r.status = 'running') AS running
		FROM runs r WHERE r.started_at >= ? AND `+filter+` GROUP BY 1) d ORDER BY day`, append([]any{start}, args...)...)
}

// GetRunCalendarIn is the calendar of the runs the scope lists: the current
// workspace's, not the organization's.
func (s sqlStore) GetRunCalendarIn(scope tenancy.Scope, days int) ([]CalendarDay, error) {
	filter, args, err := scope.ListFilter("runs", "r")
	if err != nil {
		return nil, err
	}
	return s.runCalendar(days, filter, args...)
}

// GetRunCalendarByOrg is an organization's calendar, or every run's when
// orgID is empty.
func (s sqlStore) GetRunCalendarByOrg(days int, orgID string) ([]CalendarDay, error) {
	if orgID == "" {
		return s.runCalendar(days, "1 = 1")
	}
	return s.runCalendar(days, "r.org_id = ?", orgID)
}
