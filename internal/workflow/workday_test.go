package workflow

import (
	"testing"
	"time"
)

// "workday N HH:MM" fires on the Nth working day (Monday to Friday) of each
// month, in the schedule's time zone (D21: the 5th working day, monthly).
// Requirements: AUT-01, TRG-01
func TestWorkdaySchedule(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		// January 2027 begins on a Friday: 1 (Fri), 4, 5, 6, 7 → the 5th is Thursday 7th.
		{time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC), "2027-01-07 08:00 CET"},
		// On that day before 08:00: the same day; after: February's 5th working day (Fri 5th).
		{time.Date(2027, 1, 7, 6, 0, 0, 0, time.UTC), "2027-01-07 08:00 CET"},
		{time.Date(2027, 1, 7, 9, 0, 0, 0, time.UTC), "2027-02-05 08:00 CET"},
	} {
		got, err := nextFireTime("workday 5 08:00", "Europe/Berlin", c.now)
		if err != nil {
			t.Fatal(err)
		}
		if s := got.In(berlin).Format("2006-01-02 15:04 MST"); s != c.want {
			t.Errorf("after %s: %s, want %s", c.now, s, c.want)
		}
	}
	for _, bad := range []string{"workday 0 08:00", "workday 21 08:00", "workday 5", "workday 5 25:00"} {
		if _, err := nextFireTime(bad, "UTC", time.Now()); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	// A standard cron expression is unchanged.
	if got, err := nextFireTime("0 8 * * 1", "UTC", time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)); err != nil || got.Format("2006-01-02 15:04") != "2027-01-04 08:00" {
		t.Errorf("cron: %v %v", got, err)
	}
}
