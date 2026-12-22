package watchdog

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"gopkg.in/yaml.v3"
)

type wxPusherTransport func(*http.Request) (*http.Response, error)

func (f wxPusherTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHandleAlertingWxPusher(t *testing.T) {
	// Keep this test serial: the injected HTTP client is shared by the package.
	t.Setenv("MOCK_ALERT_PROVIDER", "false")
	var messages []string
	client.InjectHTTPClient(&http.Client{Transport: wxPusherTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var body struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		messages = append(messages, body.Content)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"code":1000,"data":[{"code":1000}]}`)),
		}, nil
	})})
	t.Cleanup(func() { client.InjectHTTPClient(nil) })

	// Exercise the README thresholds with synthetic results and no endpoint checks.
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(`
alerting:
  wxpusher:
    spt: SPT_demo
    default-alert:
      failure-threshold: 3
      success-threshold: 2
      send-on-resolved: true
endpoints:
  - name: website
    url: "https://example.com"
    conditions:
      - "[STATUS] == 200"
    alerts:
      - type: wxpusher
        provider-override:
          label: site-01
`), &cfg); err != nil {
		t.Fatal(err)
	}
	config.ValidateAlertingConfig(cfg.Alerting, cfg.Endpoints, nil, nil)
	if err := config.ValidateEndpointsConfig(&cfg); err != nil {
		t.Fatal(err)
	}
	ep := cfg.Endpoints[0]
	for i, step := range []struct {
		success, triggered bool
		want               []string
	}{
		{false, false, nil},
		{false, false, nil},
		{false, true, []string{"Gatus alert triggered [site-01]"}},
		{false, true, nil},
		{true, true, nil},
		{true, false, []string{"Gatus alert resolved [site-01]"}},
		{true, false, nil},
	} {
		messages = nil
		HandleAlerting(ep, &endpoint.Result{Success: step.success}, cfg.Alerting)
		if ep.Alerts[0].Triggered != step.triggered {
			t.Fatalf("check %d: expected triggered=%t", i+1, step.triggered)
		}
		if !slices.Equal(messages, step.want) {
			t.Fatalf("check %d: expected notifications %q, got %q", i+1, step.want, messages)
		}
	}
}
