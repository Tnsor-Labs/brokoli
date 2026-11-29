package engine

import "testing"

func TestValidateSchedule(t *testing.T) {
	// A valid cron parses; an empty schedule is valid (no schedule).
	for _, expr := range []string{"", "0 2 * * *", "*/5 * * * *"} {
		if err := ValidateSchedule(expr, ""); err != nil {
			t.Fatalf("ValidateSchedule(%q) = %v, want nil", expr, err)
		}
	}
	// A malformed cron is rejected.
	if err := ValidateSchedule("not a cron", ""); err == nil {
		t.Fatalf("ValidateSchedule of a malformed expression should error")
	}
}
