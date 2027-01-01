package maintenance

import (
	"testing"
	"testing/synctest"
	"time"
)

// Issue #2045: a window that started on the previous day can still be open
// after the configured start time today when a DST change shortened the day.
func TestConfig_IsUnderMaintenancePreviousDaySpilloverAcrossDST(t *testing.T) {
	scenarios := []struct {
		name     string
		now      string
		start    string
		duration time.Duration
		every    []string
		timezone string
		expected bool
	}{
		{name: "spring-forward-carryover", now: "2027-03-14 18:30", start: "18:00", duration: 24 * time.Hour, every: []string{"Saturday"}, timezone: "America/New_York", expected: true},
		{name: "spring-forward-carryover-end", now: "2027-03-14 19:00", start: "18:00", duration: 24 * time.Hour, every: []string{"Saturday"}, timezone: "America/New_York", expected: false},
		{name: "ordinary-day-after-end", now: "2027-03-07 18:30", start: "18:00", duration: 24 * time.Hour, every: []string{"Saturday"}, timezone: "America/New_York", expected: false},
		{name: "late-start-spills-two-days", now: "2027-03-15 00:30", start: "23:45", duration: 24 * time.Hour, every: []string{"Saturday"}, timezone: "America/New_York", expected: true},
		{name: "late-start-ends", now: "2027-03-15 00:45", start: "23:45", duration: 24 * time.Hour, every: []string{"Saturday"}, timezone: "America/New_York", expected: false},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				location, err := time.LoadLocation(scenario.timezone)
				if err != nil {
					t.Fatal(err)
				}
				at, err := time.ParseInLocation("2006-01-02 15:04", scenario.now, location)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Until(at))
				cfg := Config{Start: scenario.start, Duration: scenario.duration, Every: scenario.every, Timezone: scenario.timezone}
				if err := cfg.ValidateAndSetDefaults(); err != nil {
					t.Fatal(err)
				}
				if got := cfg.IsUnderMaintenance(); got != scenario.expected {
					t.Errorf("expected IsUnderMaintenance()=%v at %s %s, got %v", scenario.expected, scenario.now, scenario.timezone, got)
				}
			})
		})
	}
}
