package maintenance

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Required for IANA timezone support
)

var (
	errInvalidMaintenanceStartFormat = errors.New("invalid maintenance start format: must be hh:mm, between 00:00 and 23:59 inclusively (e.g. 23:00)")
	errInvalidMaintenanceDuration    = errors.New("invalid maintenance duration: must be bigger than 0 (e.g. 30m)")
	errInvalidDayName                = fmt.Errorf("invalid value specified for 'on'. supported values are %s", longDayNames)
	errInvalidTimezone               = errors.New("invalid timezone specified or format not supported. Use IANA timezone format (e.g. America/Sao_Paulo)")

	longDayNames = []string{
		"Sunday",
		"Monday",
		"Tuesday",
		"Wednesday",
		"Thursday",
		"Friday",
		"Saturday",
	}
)

// Config allows for the configuration of a maintenance period.
// During this maintenance period, no alerts will be sent.
//
// Uses UTC by default.
type Config struct {
	Enabled  *bool         `yaml:"enabled"`            // Whether the maintenance period is enabled. Enabled by default if nil.
	Start    string        `yaml:"start,omitempty"`    // Time at which the maintenance period starts (e.g. 23:00)
	Duration time.Duration `yaml:"duration,omitempty"` // Duration of the maintenance period (e.g. 4h)
	Timezone string        `yaml:"timezone,omitempty"` // Timezone in string format which the maintenance period is configured (e.g. America/Sao_Paulo)

	// Every is a list of days of the week during which maintenance period applies.
	// See longDayNames for list of valid values.
	// Every day if empty.
	Every []string `yaml:"every,omitempty"`

	timezoneLocation            *time.Location
	durationToStartFromMidnight time.Duration
}

func GetDefaultConfig() *Config {
	defaultValue := false
	return &Config{
		Enabled: &defaultValue,
	}
}

// IsEnabled returns whether maintenance is enabled or not
func (c *Config) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// ValidateAndSetDefaults validates the maintenance configuration and sets the default values if necessary.
//
// Must be called once in the application's lifecycle before IsUnderMaintenance is called, since it
// also sets durationToStartFromMidnight.
func (c *Config) ValidateAndSetDefaults() error {
	if c == nil || !c.IsEnabled() {
		// Don't waste time validating if maintenance is not enabled.
		return nil
	}
	for _, day := range c.Every {
		isDayValid := slices.Contains(longDayNames, day)
		if !isDayValid {
			return errInvalidDayName
		}
	}
	var err error
	c.durationToStartFromMidnight, err = hhmmToDuration(c.Start)
	if err != nil {
		return err
	}
	if c.Duration <= 0 || c.Duration > 24*time.Hour {
		return errInvalidMaintenanceDuration
	}
	if c.Timezone != "" {
		c.timezoneLocation, err = time.LoadLocation(c.Timezone)
		if err != nil {
			return fmt.Errorf("%w: %w", errInvalidTimezone, err)
		}
	} else {
		c.Timezone = "UTC"
		c.timezoneLocation = time.UTC
	}
	return nil
}

// IsUnderMaintenance checks whether the endpoints that Gatus monitors are within the configured maintenance window
func (c *Config) IsUnderMaintenance() bool {
	if !c.IsEnabled() {
		return false
	}
	now := time.Now()
	if c.timezoneLocation != nil {
		now = now.In(c.timezoneLocation)
	}
	adjustedDate := now.Day()
	timeSinceMidnight := time.Duration(now.Hour())*time.Hour + time.Duration(now.Minute())*time.Minute
	if timeSinceMidnight < c.durationToStartFromMidnight {
		// if time in maintenance window is later than now, treat it as yesterday
		adjustedDate--
	}
	// Set to midnight prior to adding duration
	dayWhereMaintenancePeriodWouldStart := time.Date(now.Year(), now.Month(), adjustedDate, 0, 0, 0, 0, now.Location())
	hasMaintenanceEveryDay := len(c.Every) == 0
	hasMaintenancePeriodScheduledToStartOnThatWeekday := slices.Contains(c.Every, dayWhereMaintenancePeriodWouldStart.Weekday().String())
	if !hasMaintenanceEveryDay && !hasMaintenancePeriodScheduledToStartOnThatWeekday {
		// The day when the maintenance period would start is not scheduled
		// to have any maintenance. A window from an earlier day can still be
		// open, though, so check those before giving up (issue #2045).
		return c.earlierWindowStillOpen(now, dayWhereMaintenancePeriodWouldStart, hasMaintenanceEveryDay)
	}
	// Build the start from wall-clock fields rather than adding elapsed time to
	// midnight, so the window opens at the configured local time even on days
	// where clocks spring forward or fall back.
	startOfMaintenancePeriod := time.Date(
		dayWhereMaintenancePeriodWouldStart.Year(),
		dayWhereMaintenancePeriodWouldStart.Month(),
		dayWhereMaintenancePeriodWouldStart.Day(),
		int(c.durationToStartFromMidnight.Hours()),
		int(c.durationToStartFromMidnight.Minutes())%60,
		0, 0, now.Location(),
	)
	endOfMaintenancePeriod := startOfMaintenancePeriod.Add(c.Duration)
	if now.After(startOfMaintenancePeriod) && now.Before(endOfMaintenancePeriod) {
		return true
	}
	// A window that started on an earlier day can still be open when a DST
	// change made a day shorter than 24 hours: the elapsed duration then ends
	// later by the wall clock than it would on an ordinary day, and the check
	// above only looks at the most recent scheduled start (issue #2045).
	// Look back over every earlier day a window of this duration could reach.
	return c.earlierWindowStillOpen(now, dayWhereMaintenancePeriodWouldStart, hasMaintenanceEveryDay)
}

// earlierWindowStillOpen reports whether a maintenance window that started on a
// day before candidateDay still covers now. See issue #2045.
func (c *Config) earlierWindowStillOpen(now, candidateDay time.Time, everyDay bool) bool {
	for daysBack := 1; daysBack <= int(c.Duration/(24*time.Hour))+2; daysBack++ {
		day := time.Date(candidateDay.Year(), candidateDay.Month(), candidateDay.Day()-daysBack, 0, 0, 0, 0, now.Location())
		if !everyDay && !slices.Contains(c.Every, day.Weekday().String()) {
			continue
		}
		start := time.Date(
			day.Year(),
			day.Month(),
			day.Day(),
			int(c.durationToStartFromMidnight.Hours()),
			int(c.durationToStartFromMidnight.Minutes())%60,
			0, 0, now.Location(),
		)
		if now.After(start) && now.Before(start.Add(c.Duration)) {
			return true
		}
	}
	return false
}

func hhmmToDuration(s string) (time.Duration, error) {
	if len(s) != 5 {
		return 0, errInvalidMaintenanceStartFormat
	}
	var hours, minutes int
	var err error
	if hours, err = extractNumericalValueFromPotentiallyZeroPaddedString(s[:2]); err != nil {
		return 0, err
	}
	if minutes, err = extractNumericalValueFromPotentiallyZeroPaddedString(s[3:5]); err != nil {
		return 0, err
	}
	duration := (time.Duration(hours) * time.Hour) + (time.Duration(minutes) * time.Minute)
	if hours < 0 || hours > 23 || minutes < 0 || minutes > 59 || duration < 0 || duration >= 24*time.Hour {
		return 0, errInvalidMaintenanceStartFormat
	}
	return duration, nil
}

func extractNumericalValueFromPotentiallyZeroPaddedString(s string) (int, error) {
	return strconv.Atoi(strings.TrimPrefix(s, "0"))
}
