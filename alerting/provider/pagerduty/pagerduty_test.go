package pagerduty

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/test"
	"gopkg.in/yaml.v3"
)

func TestAlertProvider_Validate(t *testing.T) {
	invalidProvider := AlertProvider{DefaultConfig: Config{IntegrationKey: ""}}
	if err := invalidProvider.Validate(); err == nil {
		t.Error("provider shouldn't have been valid")
	}
	validProvider := AlertProvider{DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000000"}}
	if err := validProvider.Validate(); err != nil {
		t.Error("provider should've been valid")
	}
}

func TestAlertProvider_ValidateWithOverride(t *testing.T) {
	providerWithInvalidOverrideGroup := AlertProvider{
		DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000001"},
		Overrides: []Override{
			{
				Config: Config{IntegrationKey: "00000000000000000000000000000002"},
				Group:  "",
			},
		},
	}
	if err := providerWithInvalidOverrideGroup.Validate(); err == nil {
		t.Error("provider Group shouldn't have been valid")
	}
	providerWithValidOverride := AlertProvider{
		DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000001"},
		Overrides: []Override{
			{
				Config: Config{IntegrationKey: "00000000000000000000000000000002"},
				Group:  "group",
			},
		},
	}
	if err := providerWithValidOverride.Validate(); err != nil {
		t.Error("provider should've been valid, got error:", err.Error())
	}
}

func TestAlertProvider_Send(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	firstDescription := "description-1"
	secondDescription := "description-2"
	scenarios := []struct {
		Name             string
		Provider         AlertProvider
		Alert            alert.Alert
		Resolved         bool
		MockRoundTripper test.MockRoundTripper
		ExpectedError    bool
	}{
		{
			Name:     "triggered",
			Provider: AlertProvider{DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000000"}},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			}),
			ExpectedError: false,
		},
		{
			Name:     "triggered-error",
			Provider: AlertProvider{DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000000"}},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}
			}),
			ExpectedError: true,
		},
		{
			Name:     "resolved",
			Provider: AlertProvider{DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000000"}},
			Alert:    alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			}),
			ExpectedError: false,
		},
		{
			Name:     "resolved-error",
			Provider: AlertProvider{DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000000"}},
			Alert:    alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}
			}),
			ExpectedError: true,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			client.InjectHTTPClient(&http.Client{Transport: scenario.MockRoundTripper})
			err := scenario.Provider.Send(
				&endpoint.Endpoint{Name: "endpoint-name"},
				&scenario.Alert,
				&endpoint.Result{
					ConditionResults: []*endpoint.ConditionResult{
						{Condition: "[CONNECTED] == true", Success: scenario.Resolved},
						{Condition: "[STATUS] == 200", Success: scenario.Resolved},
					},
				},
				scenario.Resolved,
			)
			if scenario.ExpectedError && err == nil {
				t.Error("expected error, got none")
			}
			if !scenario.ExpectedError && err != nil {
				t.Error("expected no error, got", err.Error())
			}
		})
	}
}

func TestAlertProvider_buildRequestBody(t *testing.T) {
	description := "test"
	scenarios := []struct {
		Name         string
		Provider     AlertProvider
		Alert        alert.Alert
		Resolved     bool
		ExpectedBody string
	}{
		{
			Name:         "triggered",
			Provider:     AlertProvider{DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000000"}},
			Alert:        alert.Alert{Description: &description},
			Resolved:     false,
			ExpectedBody: "{\"routing_key\":\"00000000000000000000000000000000\",\"dedup_key\":\"\",\"event_action\":\"trigger\",\"payload\":{\"summary\":\"TRIGGERED: endpoint-name - test\",\"source\":\"Gatus\",\"severity\":\"critical\"}}",
		},
		{
			Name:         "resolved",
			Provider:     AlertProvider{DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000000"}},
			Alert:        alert.Alert{Description: &description, ResolveKey: "key"},
			Resolved:     true,
			ExpectedBody: "{\"routing_key\":\"00000000000000000000000000000000\",\"dedup_key\":\"key\",\"event_action\":\"resolve\",\"payload\":{\"summary\":\"RESOLVED: endpoint-name - test\",\"source\":\"Gatus\",\"severity\":\"critical\"}}",
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			body := scenario.Provider.buildRequestBody(&scenario.Provider.DefaultConfig, &endpoint.Endpoint{Name: "endpoint-name"}, &scenario.Alert, &endpoint.Result{}, scenario.Resolved)
			if string(body) != scenario.ExpectedBody {
				t.Errorf("expected:\n%s\ngot:\n%s", scenario.ExpectedBody, body)
			}
			out := make(map[string]interface{})
			if err := json.Unmarshal(body, &out); err != nil {
				t.Error("expected body to be valid JSON, got error:", err.Error())
			}
		})
	}
}

func TestAlertProvider_Severity(t *testing.T) {
	t.Parallel()
	var provider AlertProvider
	if err := yaml.Unmarshal([]byte(`
integration-key: "00000000000000000000000000000000"
severity: warning
`), &provider); err != nil {
		t.Fatal(err)
	}
	if err := provider.Validate(); err != nil {
		t.Fatal(err)
	}
	a := &alert.Alert{}
	cfg, err := provider.GetConfig("", a)
	if err != nil {
		t.Fatal(err)
	}
	data := provider.buildRequestBody(cfg, &endpoint.Endpoint{Name: "website"}, a, &endpoint.Result{}, false)
	var body Body
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	if body.Payload.Severity != "warning" {
		t.Errorf("payload.severity: expected warning, got %s", body.Payload.Severity)
	}
}

func TestAlertProvider_SeverityOverrides(t *testing.T) {
	t.Parallel()
	const defaultKey = "00000000000000000000000000000001"
	const otherKey = "00000000000000000000000000000002"
	provider := AlertProvider{
		DefaultConfig: Config{IntegrationKey: defaultKey, Severity: new("error")},
		Overrides: []Override{
			{Group: "core", Config: Config{Severity: new("info")}},
			{Group: "other", Config: Config{IntegrationKey: otherKey}},
		},
	}
	if err := provider.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		group        string
		override     map[string]any
		wantKey      string
		wantSeverity string
	}{
		{"group severity", "core", nil, defaultKey, "info"},
		{"alert overrides group", "core", map[string]any{"severity": "critical"}, defaultKey, "critical"},
		{"alert key inherits group severity", "core", map[string]any{"integration-key": otherKey}, otherKey, "info"},
		{"null inherits group severity", "core", map[string]any{"severity": nil}, defaultKey, "info"},
		{"group key inherits severity", "other", nil, otherKey, "error"},
		{"alert severity inherits group key", "other", map[string]any{"severity": "warning"}, otherKey, "warning"},
		{"unmatched group keeps defaults", "unknown", nil, defaultKey, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &alert.Alert{ProviderOverride: tc.override, ResolveKey: "key"}
			cfg, err := provider.GetConfig(tc.group, a)
			if err != nil {
				t.Fatal(err)
			}
			data := provider.buildRequestBody(cfg, &endpoint.Endpoint{Name: "website"}, a, &endpoint.Result{}, true)
			var body Body
			if err := json.Unmarshal(data, &body); err != nil {
				t.Fatal(err)
			}
			if body.Payload.Severity != tc.wantSeverity || body.RoutingKey != tc.wantKey {
				t.Errorf("expected severity %q and key %q, got %q and %q", tc.wantSeverity, tc.wantKey, body.Payload.Severity, body.RoutingKey)
			}
		})
	}
}

func TestAlertProvider_InvalidSeverity(t *testing.T) {
	t.Parallel()
	const key = "00000000000000000000000000000000"
	for _, severity := range []string{"urgent", "WARNING", "", " warning "} {
		t.Run("severity="+severity, func(t *testing.T) {
			provider := AlertProvider{DefaultConfig: Config{IntegrationKey: key, Severity: &severity}}
			if err := provider.Validate(); err != ErrInvalidSeverity {
				t.Errorf("default: expected invalid severity, got %v", err)
			}
			provider.DefaultConfig.Severity = nil
			provider.Overrides = []Override{{Group: "unused", Config: Config{Severity: &severity}}}
			if err := provider.Validate(); err != ErrInvalidSeverity {
				t.Errorf("group: expected invalid severity, got %v", err)
			}
			a := &alert.Alert{ProviderOverride: map[string]any{"severity": severity}}
			if err := provider.ValidateOverrides("core", a); err != ErrInvalidSeverity {
				t.Errorf("alert: expected invalid severity, got %v", err)
			}
		})
	}
}

func TestAlertProvider_GetDefaultAlert(t *testing.T) {
	if (&AlertProvider{DefaultAlert: &alert.Alert{}}).GetDefaultAlert() == nil {
		t.Error("expected default alert to be not nil")
	}
	if (&AlertProvider{DefaultAlert: nil}).GetDefaultAlert() != nil {
		t.Error("expected default alert to be nil")
	}
}

func TestAlertProvider_GetConfig(t *testing.T) {
	scenarios := []struct {
		Name           string
		Provider       AlertProvider
		InputGroup     string
		InputAlert     alert.Alert
		ExpectedOutput Config
	}{
		{
			Name: "provider-no-override-specify-no-group-should-default",
			Provider: AlertProvider{
				DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000001"},
				Overrides:     nil,
			},
			InputGroup:     "",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{IntegrationKey: "00000000000000000000000000000001"},
		},
		{
			Name: "provider-no-override-specify-group-should-default",
			Provider: AlertProvider{
				DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000001"},
				Overrides:     nil,
			},
			InputGroup:     "group",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{IntegrationKey: "00000000000000000000000000000001"},
		},
		{
			Name: "provider-with-override-specify-no-group-should-default",
			Provider: AlertProvider{
				DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000001"},
				Overrides: []Override{
					{
						Group:  "group",
						Config: Config{IntegrationKey: "00000000000000000000000000000002"},
					},
				},
			},
			InputGroup:     "",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{IntegrationKey: "00000000000000000000000000000001"},
		},
		{
			Name: "provider-with-override-specify-group-should-override",
			Provider: AlertProvider{
				DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000001"},
				Overrides: []Override{
					{
						Group:  "group",
						Config: Config{IntegrationKey: "00000000000000000000000000000002"},
					},
				},
			},
			InputGroup:     "group",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{IntegrationKey: "00000000000000000000000000000002"},
		},
		{
			Name: "provider-with-group-override-and-alert-override--alert-override-should-take-precedence",
			Provider: AlertProvider{
				DefaultConfig: Config{IntegrationKey: "00000000000000000000000000000001"},
				Overrides: []Override{
					{
						Group:  "group",
						Config: Config{IntegrationKey: "00000000000000000000000000000002"},
					},
				},
			},
			InputGroup:     "group",
			InputAlert:     alert.Alert{ProviderOverride: map[string]any{"integration-key": "00000000000000000000000000000003"}},
			ExpectedOutput: Config{IntegrationKey: "00000000000000000000000000000003"},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			got, err := scenario.Provider.GetConfig(scenario.InputGroup, &scenario.InputAlert)
			if err != nil {
				t.Fatalf("unexpected error: %s", err)
			}
			if got.IntegrationKey != scenario.ExpectedOutput.IntegrationKey {
				t.Errorf("expected %s, got %s", scenario.ExpectedOutput.IntegrationKey, got.IntegrationKey)
			}
			// Test ValidateOverrides as well, since it really just calls GetConfig
			if err = scenario.Provider.ValidateOverrides(scenario.InputGroup, &scenario.InputAlert); err != nil {
				t.Errorf("unexpected error: %s", err)
			}
		})
	}
}
