package watchdog

import (
	"context"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/config"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/config/endpoint/heartbeat"
	"github.com/TwiN/gatus/v5/config/maintenance"
	"github.com/TwiN/gatus/v5/storage/store"
	"github.com/TwiN/gatus/v5/storage/store/common/paging"
	"golang.org/x/sync/semaphore"
)

func newTestExternalEndpoint(name string, interval time.Duration) *endpoint.ExternalEndpoint {
	return &endpoint.ExternalEndpoint{
		Name:      name,
		Group:     "heartbeat",
		Heartbeat: heartbeat.Config{Interval: interval},
	}
}

func TestInitialHeartbeatDelay(t *testing.T) {
	defer store.Get().Clear()
	now := time.Now()
	scenarios := []struct {
		name string
		// lastResultAge is the age of the most recent stored result; nil means the endpoint has no stored result.
		lastResultAge *time.Duration
		expected      time.Duration
	}{
		{
			name:          "no-stored-result-waits-full-interval",
			lastResultAge: nil,
			expected:      time.Hour,
		},
		{
			name:          "recent-result-waits-remaining-time",
			lastResultAge: durationPtr(20 * time.Minute),
			expected:      40 * time.Minute,
		},
		{
			name:          "overdue-result-checks-immediately",
			lastResultAge: durationPtr(2 * time.Hour),
			expected:      0,
		},
		{
			name:          "result-exactly-one-interval-old-checks-immediately",
			lastResultAge: durationPtr(time.Hour),
			expected:      0,
		},
		{
			name:          "result-from-the-future-waits-at-most-one-interval",
			lastResultAge: durationPtr(-30 * time.Minute),
			expected:      time.Hour,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			ee := newTestExternalEndpoint(scenario.name, time.Hour)
			if scenario.lastResultAge != nil {
				if err := store.Get().InsertEndpointResult(ee.ToEndpoint(), &endpoint.Result{Success: true, Timestamp: now.Add(-*scenario.lastResultAge)}); err != nil {
					t.Fatalf("failed to insert result: %v", err)
				}
			}
			if actual := initialHeartbeatDelay(ee, now); actual != scenario.expected {
				t.Errorf("expected initial delay %s, got %s", scenario.expected, actual)
			}
		})
	}
}

func TestInitialHeartbeatDelay_UsesMostRecentResult(t *testing.T) {
	defer store.Get().Clear()
	now := time.Now()
	ee := newTestExternalEndpoint("most-recent", time.Hour)
	for _, age := range []time.Duration{3 * time.Hour, 2 * time.Hour, 10 * time.Minute} {
		if err := store.Get().InsertEndpointResult(ee.ToEndpoint(), &endpoint.Result{Success: true, Timestamp: now.Add(-age)}); err != nil {
			t.Fatalf("failed to insert result: %v", err)
		}
	}
	if actual, expected := initialHeartbeatDelay(ee, now), 50*time.Minute; actual != expected {
		t.Errorf("expected initial delay %s, got %s", expected, actual)
	}
}

func TestMonitorExternalEndpointHeartbeat_AfterRestart(t *testing.T) {
	defer store.Get().Clear()
	setUpWatchdogGlobals(t)
	disabled := false
	cfg := &config.Config{Maintenance: &maintenance.Config{Enabled: &disabled}}
	scenarios := []struct {
		name            string
		lastResultAge   time.Duration
		expectedFailure bool
	}{
		{
			name:            "overdue-endpoint-is-marked-failed-right-away",
			lastResultAge:   2 * time.Hour,
			expectedFailure: true,
		},
		{
			name:            "endpoint-within-interval-is-left-alone",
			lastResultAge:   10 * time.Minute,
			expectedFailure: false,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			ee := newTestExternalEndpoint(scenario.name, time.Hour)
			pushedAt := time.Now().Add(-scenario.lastResultAge)
			if err := store.Get().InsertEndpointResult(ee.ToEndpoint(), &endpoint.Result{Success: true, Timestamp: pushedAt}); err != nil {
				t.Fatalf("failed to insert result: %v", err)
			}
			monitorCtx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				monitorExternalEndpointHeartbeat(ee, cfg, nil, monitorCtx)
				close(done)
			}()
			// Wait long enough for an immediate check to land; a check that isn't due must not show up.
			wait := 300 * time.Millisecond
			if scenario.expectedFailure {
				wait = 2 * time.Second
			}
			latest := waitForLatestResult(t, ee, pushedAt, wait)
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("monitor did not stop after its context was cancelled")
			}
			if scenario.expectedFailure {
				if latest.Success {
					t.Fatal("expected the overdue heartbeat to be recorded as a failure")
				}
				if latest.Timestamp.Before(pushedAt.Add(ee.Heartbeat.Interval)) {
					t.Errorf("failure recorded at %s, before the heartbeat deadline %s", latest.Timestamp, pushedAt.Add(ee.Heartbeat.Interval))
				}
			} else if !latest.Timestamp.Equal(pushedAt) {
				t.Errorf("expected no new result before the deadline, got one at %s (success=%v)", latest.Timestamp, latest.Success)
			}
		})
	}
}

// waitForLatestResult returns the most recent stored result once it is newer than after, or the most
// recent result when timeout runs out.
func waitForLatestResult(t *testing.T, ee *endpoint.ExternalEndpoint, after time.Time, timeout time.Duration) *endpoint.Result {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		status, err := store.Get().GetEndpointStatusByKey(ee.Key(), paging.NewEndpointStatusParams().WithResults(1, 1))
		if err != nil || len(status.Results) == 0 {
			t.Fatalf("failed to read endpoint status: %v", err)
		}
		latest := status.Results[len(status.Results)-1]
		if latest.Timestamp.After(after) || time.Now().After(deadline) {
			return latest
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// setUpWatchdogGlobals initializes the package-level context and semaphore that Monitor normally sets up.
func setUpWatchdogGlobals(t *testing.T) {
	t.Helper()
	previousCtx, previousCancel, previousSemaphore := ctx, cancelFunc, monitoringSemaphore
	ctx, cancelFunc = context.WithCancel(context.Background())
	monitoringSemaphore = semaphore.NewWeighted(UnlimitedConcurrencyWeight)
	t.Cleanup(func() {
		cancelFunc()
		ctx, cancelFunc, monitoringSemaphore = previousCtx, previousCancel, previousSemaphore
	})
}

func durationPtr(d time.Duration) *time.Duration {
	return &d
}
