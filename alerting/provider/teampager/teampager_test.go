package teampager

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/test"
)

const (
	testWebhookURL = "https://hooks.teampager.io/webhooks/org-id"
	testWebhookKey = "tpwh_secret"
)

func TestConfig_Validate(t *testing.T) {
	scenarios := []struct {
		Name          string
		Config        Config
		ExpectedError error
	}{
		{Name: "valid", Config: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey}, ExpectedError: nil},
		{Name: "valid-with-schedule-id", Config: Config{WebhookURL: testWebhookURL + "?scheduleId=board-id", WebhookKey: testWebhookKey}, ExpectedError: nil},
		{Name: "missing-url", Config: Config{WebhookKey: testWebhookKey}, ExpectedError: ErrWebhookURLNotSet},
		{Name: "relative-url", Config: Config{WebhookURL: "webhooks/org-id", WebhookKey: testWebhookKey}, ExpectedError: ErrInvalidWebhookURL},
		{Name: "plain-http", Config: Config{WebhookURL: "http://hooks.teampager.io/webhooks/org-id", WebhookKey: testWebhookKey}, ExpectedError: ErrInvalidWebhookURL},
		{Name: "unsupported-scheme", Config: Config{WebhookURL: "ftp://hooks.teampager.io/webhooks/org-id", WebhookKey: testWebhookKey}, ExpectedError: ErrInvalidWebhookURL},
		{Name: "unparseable-url", Config: Config{WebhookURL: "https://hooks.teampager.io/%zz", WebhookKey: testWebhookKey}, ExpectedError: ErrInvalidWebhookURL},
		{Name: "missing-key", Config: Config{WebhookURL: testWebhookURL}, ExpectedError: ErrWebhookKeyNotSet},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			if err := scenario.Config.Validate(); err != scenario.ExpectedError {
				t.Errorf("expected error %v, got %v", scenario.ExpectedError, err)
			}
		})
	}
}

func TestAlertProvider_Validate(t *testing.T) {
	invalidProvider := AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL}}
	if err := invalidProvider.Validate(); err == nil {
		t.Error("provider shouldn't have been valid")
	}
	validProvider := AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey}}
	if err := validProvider.Validate(); err != nil {
		t.Error("provider should've been valid")
	}
}

func TestAlertProvider_ValidateWithOverride(t *testing.T) {
	providerWithInvalidOverrideGroup := AlertProvider{
		Overrides: []Override{
			{
				Config: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
				Group:  "",
			},
		},
	}
	if err := providerWithInvalidOverrideGroup.Validate(); err == nil {
		t.Error("provider Group shouldn't have been valid")
	}
	providerWithValidOverride := AlertProvider{
		DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
		Overrides: []Override{
			{
				Config: Config{WebhookURL: testWebhookURL + "?scheduleId=board-id"},
				Group:  "group",
			},
		},
	}
	if err := providerWithValidOverride.Validate(); err != nil {
		t.Error("provider should've been valid")
	}
	providerWithInvalidOverrideURL := AlertProvider{
		DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
		Overrides: []Override{
			{
				Config: Config{WebhookURL: "http://hooks.teampager.io/webhooks/org-id"},
				Group:  "group",
			},
		},
	}
	if err := providerWithInvalidOverrideURL.Validate(); err != ErrInvalidWebhookURL {
		t.Errorf("expected ErrInvalidWebhookURL, got %v", err)
	}
}

func TestAlertProvider_ValidateWithDuplicateGroupOverride(t *testing.T) {
	providerWithDuplicateOverride := AlertProvider{
		DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
		Overrides: []Override{
			{Group: "group1", Config: Config{WebhookKey: "tpwh_override_1"}},
			{Group: "group1", Config: Config{WebhookKey: "tpwh_override_2"}},
		},
	}
	if err := providerWithDuplicateOverride.Validate(); err != ErrDuplicateGroupOverride {
		t.Errorf("expected ErrDuplicateGroupOverride, got %v", err)
	}
}

func TestAlertProvider_Send(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	description := "description"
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
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey}},
			Alert:    alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}
			}),
			ExpectedError: false,
		},
		{
			Name:     "triggered-error",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey}},
			Alert:    alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}
			}),
			ExpectedError: true,
		},
		{
			Name:     "resolved",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey}},
			Alert:    alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}
			}),
			ExpectedError: false,
		},
		{
			Name:     "resolved-error",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey}},
			Alert:    alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}
			}),
			ExpectedError: true,
		},
		{
			Name:     "invalid-config",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL}},
			Alert:    alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				t.Error("no request should have been sent")
				return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}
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

func TestAlertProvider_SendRequest(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	var captured *http.Request
	var capturedBody []byte
	client.InjectHTTPClient(&http.Client{Transport: test.MockRoundTripper(func(r *http.Request) *http.Response {
		captured = r
		capturedBody, _ = io.ReadAll(r.Body)
		return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}
	})})
	provider := AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL + "?scheduleId=board-id", WebhookKey: testWebhookKey}}
	err := provider.Send(&endpoint.Endpoint{Name: "name", Group: "group"}, &alert.Alert{FailureThreshold: 3}, &endpoint.Result{}, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if captured.Method != http.MethodPost {
		t.Errorf("expected method %s, got %s", http.MethodPost, captured.Method)
	}
	if captured.URL.String() != testWebhookURL+"?scheduleId=board-id" {
		t.Errorf("expected the configured webhook URL to be used as is, got %s", captured.URL.String())
	}
	if captured.Header.Get("X-Webhook-Key") != testWebhookKey {
		t.Errorf("expected X-Webhook-Key header to be %s, got %s", testWebhookKey, captured.Header.Get("X-Webhook-Key"))
	}
	if captured.Header.Get("Content-Type") != "application/json" {
		t.Errorf("expected Content-Type header to be application/json, got %s", captured.Header.Get("Content-Type"))
	}
	var body Body
	if err := json.Unmarshal(capturedBody, &body); err != nil {
		t.Fatalf("expected body to be valid JSON, got error: %v", err)
	}
	if body.Status != "firing" || body.DedupKey != "gatus-group_name" || body.Summary != "TRIGGERED: group/name" {
		t.Errorf("unexpected body: %s", capturedBody)
	}
}

func TestAlertProvider_SendWithGroupOverride(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	var captured *http.Request
	client.InjectHTTPClient(&http.Client{Transport: test.MockRoundTripper(func(r *http.Request) *http.Response {
		captured = r
		return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}
	})})
	overrideURL := testWebhookURL + "?scheduleId=board-id"
	provider := AlertProvider{
		DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
		Overrides:     []Override{{Group: "group", Config: Config{WebhookURL: overrideURL, WebhookKey: "tpwh_override"}}},
	}
	if err := provider.Send(&endpoint.Endpoint{Name: "name", Group: "group"}, &alert.Alert{FailureThreshold: 3}, &endpoint.Result{}, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if captured.URL.String() != overrideURL {
		t.Errorf("expected the group override URL %s to be used, got %s", overrideURL, captured.URL.String())
	}
	if captured.Header.Get("X-Webhook-Key") != "tpwh_override" {
		t.Errorf("expected the group override key to be used, got %s", captured.Header.Get("X-Webhook-Key"))
	}
	if err := provider.Send(&endpoint.Endpoint{Name: "name", Group: "other-group"}, &alert.Alert{FailureThreshold: 3}, &endpoint.Result{}, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if captured.URL.String() != testWebhookURL || captured.Header.Get("X-Webhook-Key") != testWebhookKey {
		t.Errorf("expected the default config to be used for another group, got %s", captured.URL.String())
	}
}

func TestTruncateMessage(t *testing.T) {
	if got := truncateMessage("short"); got != "short" {
		t.Errorf("expected a short message to be unchanged, got %q", got)
	}
	exact := strings.Repeat("a", maxMessageBytes)
	if got := truncateMessage(exact); got != exact {
		t.Error("expected a message of exactly maxMessageBytes to be unchanged")
	}
	// A multi-byte character straddles the limit, and must not be split
	long := strings.Repeat("a", maxMessageBytes-5) + strings.Repeat("✗", 10)
	got := truncateMessage(long)
	if len(got) > maxMessageBytes {
		t.Errorf("expected at most %d bytes, got %d", maxMessageBytes, len(got))
	}
	if !utf8.ValidString(got) {
		t.Error("expected the truncated message to be valid UTF-8")
	}
	if !strings.HasSuffix(got, "\n…") {
		t.Error("expected the truncated message to end with the truncation marker")
	}
}

func TestAlertProvider_buildRequestBody(t *testing.T) {
	firstDescription := "description-1"
	secondDescription := "description-2"
	scenarios := []struct {
		Name         string
		Provider     AlertProvider
		Endpoint     endpoint.Endpoint
		Alert        alert.Alert
		NoConditions bool
		Resolved     bool
		ExpectedBody string
	}{
		{
			Name:         "triggered",
			Provider:     AlertProvider{},
			Endpoint:     endpoint.Endpoint{Name: "name"},
			Alert:        alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"summary\":\"TRIGGERED: name\",\"message\":\"An alert for name has been triggered due to having failed 3 time(s) in a row\\n\\nDescription: description-1\\n\\nCondition results:\\n✗ [CONNECTED] == true\\n✗ [STATUS] == 200\\n\",\"dedupKey\":\"gatus-_name\",\"status\":\"firing\"}",
		},
		{
			Name:         "triggered-with-group",
			Provider:     AlertProvider{},
			Endpoint:     endpoint.Endpoint{Name: "name", Group: "group"},
			Alert:        alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"summary\":\"TRIGGERED: group/name\",\"message\":\"An alert for group/name has been triggered due to having failed 3 time(s) in a row\\n\\nDescription: description-1\\n\\nCondition results:\\n✗ [CONNECTED] == true\\n✗ [STATUS] == 200\\n\",\"dedupKey\":\"gatus-group_name\",\"status\":\"firing\"}",
		},
		{
			Name:         "triggered-with-no-conditions",
			NoConditions: true,
			Provider:     AlertProvider{},
			Endpoint:     endpoint.Endpoint{Name: "name"},
			Alert:        alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"summary\":\"TRIGGERED: name\",\"message\":\"An alert for name has been triggered due to having failed 3 time(s) in a row\\n\\nDescription: description-1\",\"dedupKey\":\"gatus-_name\",\"status\":\"firing\"}",
		},
		{
			Name:         "resolved",
			Provider:     AlertProvider{},
			Endpoint:     endpoint.Endpoint{Name: "name"},
			Alert:        alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     true,
			ExpectedBody: "{\"summary\":\"RESOLVED: name\",\"message\":\"An alert for name has been resolved after passing successfully 5 time(s) in a row\\n\\nDescription: description-2\\n\\nCondition results:\\n✓ [CONNECTED] == true\\n✓ [STATUS] == 200\\n\",\"dedupKey\":\"gatus-_name\",\"status\":\"resolved\"}",
		},
		{
			Name:         "resolved-with-group",
			Provider:     AlertProvider{},
			Endpoint:     endpoint.Endpoint{Name: "name", Group: "group"},
			Alert:        alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     true,
			ExpectedBody: "{\"summary\":\"RESOLVED: group/name\",\"message\":\"An alert for group/name has been resolved after passing successfully 5 time(s) in a row\\n\\nDescription: description-2\\n\\nCondition results:\\n✓ [CONNECTED] == true\\n✓ [STATUS] == 200\\n\",\"dedupKey\":\"gatus-group_name\",\"status\":\"resolved\"}",
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			var conditionResults []*endpoint.ConditionResult
			if !scenario.NoConditions {
				conditionResults = []*endpoint.ConditionResult{
					{Condition: "[CONNECTED] == true", Success: scenario.Resolved},
					{Condition: "[STATUS] == 200", Success: scenario.Resolved},
				}
			}
			body, err := scenario.Provider.buildRequestBody(
				&scenario.Endpoint,
				&scenario.Alert,
				&endpoint.Result{
					ConditionResults: conditionResults,
				},
				scenario.Resolved,
			)
			if err != nil {
				t.Fatalf("buildRequestBody returned an error: %v", err)
			}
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

func TestAlertProvider_GetDefaultAlert(t *testing.T) {
	if (&AlertProvider{DefaultAlert: &alert.Alert{}}).GetDefaultAlert() == nil {
		t.Error("expected default alert to be not nil")
	}
	if (&AlertProvider{DefaultAlert: nil}).GetDefaultAlert() != nil {
		t.Error("expected default alert to be nil")
	}
}

func TestAlertProvider_GetConfig(t *testing.T) {
	overrideURL := testWebhookURL + "?scheduleId=board-id"
	scenarios := []struct {
		Name           string
		Provider       AlertProvider
		InputGroup     string
		InputAlert     alert.Alert
		ExpectedOutput Config
	}{
		{
			Name:           "provider-no-override-specify-no-group-should-default",
			Provider:       AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey}},
			InputGroup:     "",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
		},
		{
			Name:           "provider-no-override-specify-group-should-default",
			Provider:       AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey}},
			InputGroup:     "group",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
		},
		{
			Name: "provider-with-override-specify-no-group-should-default",
			Provider: AlertProvider{
				DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
				Overrides:     []Override{{Group: "group", Config: Config{WebhookURL: overrideURL}}},
			},
			InputGroup:     "",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
		},
		{
			Name: "provider-with-override-specify-group-should-override",
			Provider: AlertProvider{
				DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
				Overrides:     []Override{{Group: "group", Config: Config{WebhookURL: overrideURL}}},
			},
			InputGroup:     "group",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{WebhookURL: overrideURL, WebhookKey: testWebhookKey},
		},
		{
			Name: "provider-with-group-override-and-alert-override--alert-override-should-take-precedence",
			Provider: AlertProvider{
				DefaultConfig: Config{WebhookURL: testWebhookURL, WebhookKey: testWebhookKey},
				Overrides:     []Override{{Group: "group", Config: Config{WebhookURL: overrideURL}}},
			},
			InputGroup:     "group",
			InputAlert:     alert.Alert{ProviderOverride: map[string]any{"webhook-key": "tpwh_alert"}},
			ExpectedOutput: Config{WebhookURL: overrideURL, WebhookKey: "tpwh_alert"},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			got, err := scenario.Provider.GetConfig(scenario.InputGroup, &scenario.InputAlert)
			if err != nil {
				t.Fatalf("unexpected error: %s", err)
			}
			if *got != scenario.ExpectedOutput {
				t.Errorf("expected config to be %+v, got %+v", scenario.ExpectedOutput, *got)
			}
			// Test ValidateOverrides as well, since it really just calls GetConfig
			if err = scenario.Provider.ValidateOverrides(scenario.InputGroup, &scenario.InputAlert); err != nil {
				t.Errorf("unexpected error: %s", err)
			}
		})
	}
}

func TestAlertProvider_ValidateOverridesWithInvalidAlert(t *testing.T) {
	provider := AlertProvider{DefaultConfig: Config{WebhookURL: testWebhookURL}}
	err := provider.ValidateOverrides("", &alert.Alert{ProviderOverride: map[string]any{"webhook-key": ""}})
	if err != ErrWebhookKeyNotSet {
		t.Errorf("expected ErrWebhookKeyNotSet, got %v", err)
	}
}
