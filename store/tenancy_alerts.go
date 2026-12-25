package store

// The alert actions as one request may take them (ADR-049). The store
// methods they wrap check the organization only, so a member of one
// workspace could dismiss, assign or resolve another workspace's alert by
// id. Each action here first asks whether the scope sees the alert, and
// answers ErrAlertNotFound when it does not: the same answer as an alert
// that does not exist.

// alert answers ErrAlertNotFound unless the alert may be acted on: in the
// current workspace, or the organization's own (ActsOn).
func (x ScopedStore) alert(id string) error {
	if !x.ActsOn("alerts", id) {
		return ErrAlertNotFound
	}
	return nil
}

// MarkAlertRead records that userID read the alert. Without a caller
// identity it sets the alert's shared read flag, which a deployment with
// no identity at all has always had.
func (x ScopedStore) MarkAlertRead(alertID, userID string) error {
	if err := x.alert(alertID); err != nil {
		return err
	}
	if userID == "" {
		return x.st.MarkAlertRead(x.scope.OrgID, alertID)
	}
	return x.st.MarkAlertReadBy(x.scope.OrgID, alertID, userID)
}

// MarkAllAlertsRead marks the current workspace's alerts read for userID.
// Without a caller identity, and only where workspaces are not kept apart,
// it sets the organization's shared read flags as before; with workspaces
// kept apart that would reach into the others, so it is refused.
func (x ScopedStore) MarkAllAlertsRead(userID string) error {
	if !x.scope.Valid() {
		return ErrNotVisible
	}
	if userID != "" {
		return x.st.MarkAllAlertsReadIn(x.scope, userID)
	}
	if x.scope.ByWorkspace() {
		return errNoAlertReader
	}
	return x.st.MarkAllAlertsRead(x.scope.OrgID)
}

// CountUnreadAlerts counts what userID has not read, in the current
// workspace. Without a caller identity, and only where workspaces are not
// kept apart, it counts the organization's unread alerts as before.
func (x ScopedStore) CountUnreadAlerts(userID string) (int, error) {
	if userID == "" {
		if !x.scope.Valid() || x.scope.ByWorkspace() {
			return 0, nil
		}
		return x.st.CountUnreadAlerts(x.scope.OrgID)
	}
	return x.st.CountUnreadAlertsIn(x.scope, userID)
}

// DismissAlert dismisses an alert the scope sees.
func (x ScopedStore) DismissAlert(alertID string) error {
	if err := x.alert(alertID); err != nil {
		return err
	}
	return x.st.DismissAlert(x.scope.OrgID, alertID)
}

// SetAlertAssignee sets or clears the owner of an alert the scope sees.
func (x ScopedStore) SetAlertAssignee(alertID, userID string) error {
	if err := x.alert(alertID); err != nil {
		return err
	}
	return x.st.SetAlertAssignee(x.scope.OrgID, alertID, userID)
}

// AcknowledgeAlert records that userID is on an alert the scope sees.
func (x ScopedStore) AcknowledgeAlert(alertID, userID string) error {
	if err := x.alert(alertID); err != nil {
		return err
	}
	return x.st.AcknowledgeAlert(x.scope.OrgID, alertID, userID)
}

// ResolveAlert marks an alert the scope sees dealt with.
func (x ScopedStore) ResolveAlert(alertID, userID string) error {
	if err := x.alert(alertID); err != nil {
		return err
	}
	return x.st.ResolveAlert(x.scope.OrgID, alertID, userID)
}
