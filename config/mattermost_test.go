package config

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/TwiN/gatus/v5/config/endpoint"
)

func TestMattermostChannelOnlyGroupOverride(t *testing.T) {
	type notification struct {
		path string
		body map[string]any
	}
	const endpointCount = 4
	notifications := make(chan notification, 2*endpointCount)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected Mattermost request method or content type: %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("could not decode Mattermost request: %s", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		notifications <- notification{path: r.URL.Path, body: body}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg, err := parseAndValidateConfigBytes([]byte(fmt.Sprintf(`
alerting:
  mattermost:
    webhook-url: %s/default
    overrides:
      - group: operations
        channel: ops
      - group: development
        webhook-url: %s/development
        channel: dev
endpoints:
  - name: default
    url: https://example.com
    conditions: ["[STATUS] == 200"]
    alerts:
      - type: mattermost
  - name: operations
    group: operations
    url: https://example.com
    conditions: ["[STATUS] == 200"]
    alerts:
      - type: mattermost
  - name: development
    group: development
    url: https://example.com
    conditions: ["[STATUS] == 200"]
    alerts:
      - type: mattermost
  - name: urgent
    group: operations
    url: https://example.com
    conditions: ["[STATUS] == 200"]
    alerts:
      - type: mattermost
        provider-override:
          channel: urgent
`, server.URL, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Alerting == nil || cfg.Alerting.Mattermost == nil {
		t.Fatal("Mattermost provider was disabled despite a default webhook URL and valid channel-only group override")
	}

	expected := []struct {
		path, channel string
	}{
		{path: "/default"},
		{path: "/default", channel: "ops"},
		{path: "/development", channel: "dev"},
		{path: "/default", channel: "urgent"},
	}
	for i, ep := range cfg.Endpoints {
		t.Run(ep.Name, func(t *testing.T) {
			for _, resolved := range []bool{false, true} {
				if err := cfg.Alerting.Mattermost.Send(ep, ep.Alerts[0], &endpoint.Result{Success: resolved}, resolved); err != nil {
					t.Fatal(err)
				}
				select {
				case got := <-notifications:
					if got.path != expected[i].path {
						t.Errorf("expected webhook path %s, got %s", expected[i].path, got.path)
					}
					channel, hasChannel := got.body["channel"]
					if expected[i].channel == "" {
						if hasChannel {
							t.Errorf("expected channel to be omitted, got %v", channel)
						}
					} else if channel != expected[i].channel {
						t.Errorf("expected channel %q, got %v", expected[i].channel, channel)
					}
				default:
					t.Fatal("expected Mattermost webhook request")
				}
			}
		})
	}
}
