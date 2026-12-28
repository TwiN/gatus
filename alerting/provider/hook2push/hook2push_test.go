package hook2push

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/test"
)

const (
	defaultURL = "https://hook2push.com/h/default-token"
	groupURL   = "https://hook2push.com/h/group-token"
	alertURL   = "https://hook2push.com/h/alert-token"
)

func TestAlertProvider_Validate(t *testing.T) {
	scenarios := []struct {
		name     string
		provider AlertProvider
		expected error
	}{
		{name: "valid", provider: AlertProvider{DefaultConfig: Config{URL: defaultURL}}},
		{name: "valid-with-override", provider: AlertProvider{DefaultConfig: Config{URL: defaultURL}, Overrides: []Override{{Group: "core", Config: Config{URL: groupURL}}}}},
		{name: "no-url", provider: AlertProvider{}, expected: ErrInvalidURL},
		{name: "no-token", provider: AlertProvider{DefaultConfig: Config{URL: urlPrefix}}, expected: ErrInvalidURL},
		{name: "other-host", provider: AlertProvider{DefaultConfig: Config{URL: "https://example.org/h/token"}}, expected: ErrInvalidURL},
		{name: "plain-http", provider: AlertProvider{DefaultConfig: Config{URL: "http://hook2push.com/h/token"}}, expected: ErrInvalidURL},
		{name: "override-without-group", provider: AlertProvider{DefaultConfig: Config{URL: defaultURL}, Overrides: []Override{{Config: Config{URL: groupURL}}}}, expected: ErrDuplicateGroupOverride},
		{name: "duplicate-group", provider: AlertProvider{DefaultConfig: Config{URL: defaultURL}, Overrides: []Override{{Group: "core"}, {Group: "core"}}}, expected: ErrDuplicateGroupOverride},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			if err := scenario.provider.Validate(); !errors.Is(err, scenario.expected) {
				t.Errorf("expected %v, got %v", scenario.expected, err)
			}
		})
	}
}

func TestAlertProvider_Send(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	description := "description-1"
	scenarios := []struct {
		name          string
		config        Config
		resolved      bool
		roundTripper  test.MockRoundTripper
		expectedError string
	}{
		{
			name:   "triggered-with-secret",
			config: Config{URL: defaultURL, Secret: "whsec_test"},
			roundTripper: func(r *http.Request) *http.Response {
				if r.URL.String() != defaultURL || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer whsec_test" || r.Header.Get("Content-Type") != "application/json" {
					return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			},
		},
		{
			name:     "resolved-without-secret",
			config:   Config{URL: defaultURL},
			resolved: true,
			roundTripper: func(r *http.Request) *http.Response {
				if _, exists := r.Header["Authorization"]; exists {
					return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			},
		},
		{
			name:   "unauthorized",
			config: Config{URL: defaultURL},
			roundTripper: func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"error":"unauthorized"}`))}
			},
			expectedError: `call to provider alert returned status code 401: {"error":"unauthorized"}`,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			client.InjectHTTPClient(&http.Client{Transport: scenario.roundTripper})
			provider := AlertProvider{DefaultConfig: scenario.config}
			err := provider.Send(
				&endpoint.Endpoint{Name: "endpoint-name"},
				&alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3},
				&endpoint.Result{ConditionResults: []*endpoint.ConditionResult{{Condition: "[CONNECTED] == true", Success: scenario.resolved}}},
				scenario.resolved,
			)
			if len(scenario.expectedError) == 0 && err != nil {
				t.Error("expected no error, got", err.Error())
			}
			if len(scenario.expectedError) > 0 && (err == nil || err.Error() != scenario.expectedError) {
				t.Errorf("expected error %q, got %v", scenario.expectedError, err)
			}
		})
	}
}

type failingRoundTripper struct{}

func (failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}

func TestAlertProvider_Send_doesNotLeakTokenOnConnectionError(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	client.InjectHTTPClient(&http.Client{Transport: failingRoundTripper{}})
	provider := AlertProvider{DefaultConfig: Config{URL: defaultURL}}
	err := provider.Send(&endpoint.Endpoint{Name: "endpoint-name"}, &alert.Alert{}, &endpoint.Result{}, false)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "default-token") {
		t.Error("expected the error not to contain the token, got", err.Error())
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Error("expected the error to contain the cause, got", err.Error())
	}
}

func TestAlertProvider_buildRequestBody(t *testing.T) {
	description := "description-1"
	scenarios := []struct {
		name         string
		config       Config
		resolved     bool
		expectedBody string
	}{
		{
			name:         "triggered",
			config:       Config{URL: defaultURL},
			expectedBody: `{"title":"Gatus: endpoint-name","body":"An alert for endpoint-name has been triggered due to having failed 3 time(s) in a row with the following description: description-1\n✕ - [CONNECTED] == true\n✕ - [STATUS] == 200"}`,
		},
		{
			name:         "resolved",
			config:       Config{URL: defaultURL},
			resolved:     true,
			expectedBody: `{"title":"Gatus: endpoint-name","body":"An alert for endpoint-name has been resolved after passing successfully 5 time(s) in a row with the following description: description-1\n✓ - [CONNECTED] == true\n✓ - [STATUS] == 200"}`,
		},
		{
			name:         "triggered-with-options",
			config:       Config{URL: defaultURL, Title: "custom-title", Tag: "outages", TimeSensitive: true},
			expectedBody: `{"title":"custom-title","body":"An alert for endpoint-name has been triggered due to having failed 3 time(s) in a row with the following description: description-1\n✕ - [CONNECTED] == true\n✕ - [STATUS] == 200","tag":"outages","time_sensitive":true}`,
		},
		{
			name:         "resolved-is-never-time-sensitive",
			config:       Config{URL: defaultURL, TimeSensitive: true},
			resolved:     true,
			expectedBody: `{"title":"Gatus: endpoint-name","body":"An alert for endpoint-name has been resolved after passing successfully 5 time(s) in a row with the following description: description-1\n✓ - [CONNECTED] == true\n✓ - [STATUS] == 200"}`,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			provider := AlertProvider{DefaultConfig: scenario.config}
			body := provider.buildRequestBody(
				&provider.DefaultConfig,
				&endpoint.Endpoint{Name: "endpoint-name"},
				&alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3},
				&endpoint.Result{
					ConditionResults: []*endpoint.ConditionResult{
						{Condition: "[CONNECTED] == true", Success: scenario.resolved},
						{Condition: "[STATUS] == 200", Success: scenario.resolved},
					},
				},
				scenario.resolved,
			)
			if string(body) != scenario.expectedBody {
				t.Errorf("expected:\n%s\ngot:\n%s", scenario.expectedBody, body)
			}
			if !json.Valid(body) {
				t.Error("expected body to be valid JSON")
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
	provider := AlertProvider{
		DefaultConfig: Config{URL: defaultURL, Secret: "default-secret", Tag: "default-tag"},
		Overrides: []Override{
			{Group: "other-endpoint", Config: Config{URL: groupURL}},
			{Group: "same-endpoint", Config: Config{Title: "group-title", TimeSensitive: true}},
		},
	}
	scenarios := []struct {
		name     string
		group    string
		override map[string]any
		expected Config
	}{
		{name: "default", expected: Config{URL: defaultURL, Secret: "default-secret", Tag: "default-tag"}},
		{name: "group-with-other-url-drops-default-secret", group: "other-endpoint", expected: Config{URL: groupURL, Tag: "default-tag"}},
		{name: "group-with-same-url-keeps-secret", group: "same-endpoint", expected: Config{URL: defaultURL, Secret: "default-secret", Title: "group-title", Tag: "default-tag", TimeSensitive: true}},
		{name: "alert-override-beats-group", group: "other-endpoint", override: map[string]any{"url": alertURL, "secret": "alert-secret", "tag": "alert-tag"}, expected: Config{URL: alertURL, Secret: "alert-secret", Tag: "alert-tag"}},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			inputAlert := alert.Alert{ProviderOverride: scenario.override}
			got, err := provider.GetConfig(scenario.group, &inputAlert)
			if err != nil {
				t.Fatal("expected no error, got", err.Error())
			}
			if *got != scenario.expected {
				t.Errorf("expected %+v, got %+v", scenario.expected, *got)
			}
			// Test ValidateOverrides as well, since it really just calls GetConfig
			if err = provider.ValidateOverrides(scenario.group, &inputAlert); err != nil {
				t.Errorf("unexpected error: %s", err)
			}
		})
	}
}
