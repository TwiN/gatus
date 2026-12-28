package watchdog

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/alerting"
	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/alerting/provider/custom"
	"github.com/TwiN/gatus/v5/config/endpoint"
)

func TestHandleAlerting_whenAlertsHaveDifferentMinimumReminderIntervals(t *testing.T) {
	sent := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent[string(body)]++
	}))
	defer server.Close()
	alertingConfig := &alerting.Config{
		Custom: &custom.AlertProvider{
			DefaultConfig: custom.Config{URL: server.URL, Method: "POST", Body: "[ALERT_DESCRIPTION]"},
		},
	}
	frequent, rare, never := "frequent", "rare", "never"
	ep := &endpoint.Endpoint{
		Name: "name",
		URL:  "https://example.com",
		Alerts: []*alert.Alert{
			{Type: alert.TypeCustom, FailureThreshold: 1, Description: &frequent, MinimumReminderInterval: 100 * time.Millisecond},
			{Type: alert.TypeCustom, FailureThreshold: 1, Description: &rare, MinimumReminderInterval: 400 * time.Millisecond},
			{Type: alert.TypeCustom, FailureThreshold: 1, Description: &never},
		},
	}
	for start := time.Now(); time.Since(start) < time.Second; time.Sleep(20 * time.Millisecond) {
		HandleAlerting(ep, &endpoint.Result{Success: false}, alertingConfig)
	}
	if sent[frequent] < 3 {
		t.Errorf("expected the alert with the short interval to send several reminders, got %d messages", sent[frequent])
	}
	if sent[rare] < 2 {
		t.Errorf("expected the alert with the long interval to send a reminder after the initial alert, got %d message(s)", sent[rare])
	}
	if sent[rare] >= sent[frequent] {
		t.Errorf("expected fewer reminders with the long interval, got %d and %d", sent[rare], sent[frequent])
	}
	if sent[never] != 1 {
		t.Errorf("expected only the initial alert without an interval, got %d messages", sent[never])
	}
}
