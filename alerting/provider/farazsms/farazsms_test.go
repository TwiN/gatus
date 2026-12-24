package farazsms

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/test"
)

func TestAlertProvider_Validate(t *testing.T) {
	scenarios := []struct {
		Name          string
		Provider      AlertProvider
		ExpectedError error
	}{
		{
			Name: "valid",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "test-api-key",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
			},
			ExpectedError: nil,
		},
		{
			Name: "valid-with-persian-number-format",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:       "test-api-key",
					LineNumber:   "+983000505",
					Recipients:   []string{"09121234567", "09351234567"},
					NumberFormat: "persian",
				},
			},
			ExpectedError: nil,
		},
		{
			Name: "invalid-api-key-not-set",
			Provider: AlertProvider{
				DefaultConfig: Config{
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
			},
			ExpectedError: ErrAPIKeyNotSet,
		},
		{
			Name: "invalid-line-number-not-set",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "test-api-key",
					Recipients: []string{"09121234567"},
				},
			},
			ExpectedError: ErrLineNumberNotSet,
		},
		{
			Name: "invalid-recipients-not-set",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "test-api-key",
					LineNumber: "+983000505",
				},
			},
			ExpectedError: ErrRecipientsNotSet,
		},
		{
			Name: "invalid-number-format",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:       "test-api-key",
					LineNumber:   "+983000505",
					Recipients:   []string{"09121234567"},
					NumberFormat: "arabic",
				},
			},
			ExpectedError: ErrInvalidNumberFormat,
		},
		{
			Name: "valid-with-overrides",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "test-api-key",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
				Overrides: []Override{
					{
						Group:  "group1",
						Config: Config{Recipients: []string{"09351234567"}},
					},
					{
						Group:  "group2",
						Config: Config{LineNumber: "+9850001234", NumberFormat: "persian"},
					},
				},
			},
			ExpectedError: nil,
		},
		{
			Name: "invalid-duplicate-group-override",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "test-api-key",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
				Overrides: []Override{
					{
						Group:  "group1",
						Config: Config{Recipients: []string{"09351234567"}},
					},
					{
						Group:  "group1",
						Config: Config{Recipients: []string{"09191234567"}},
					},
				},
			},
			ExpectedError: ErrDuplicateGroupOverride,
		},
		{
			Name: "invalid-empty-group-override",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "test-api-key",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
				Overrides: []Override{
					{
						Group:  "",
						Config: Config{Recipients: []string{"09351234567"}},
					},
				},
			},
			ExpectedError: ErrDuplicateGroupOverride,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			err := scenario.Provider.Validate()
			if scenario.ExpectedError == nil && err != nil {
				t.Errorf("expected no error, got %v", err)
			}
			if scenario.ExpectedError != nil && err == nil {
				t.Errorf("expected error %v, got none", scenario.ExpectedError)
			}
			if scenario.ExpectedError != nil && err != nil && err.Error() != scenario.ExpectedError.Error() {
				t.Errorf("expected error %v, got %v", scenario.ExpectedError, err)
			}
		})
	}
}

func TestAlertProvider_Send(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	firstDescription := "healthcheck failed"
	secondDescription := "service recovered"
	scenarios := []struct {
		Name             string
		Provider         AlertProvider
		Endpoint         endpoint.Endpoint
		Alert            alert.Alert
		Resolved         bool
		MockRoundTripper test.MockRoundTripper
		ExpectedError    bool
	}{
		{
			Name: "triggered-success-verifies-headers-and-payload",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "my-secret-api-key",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567", "09351234567"},
				},
			},
			Endpoint: endpoint.Endpoint{Name: "api-server"},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				if r.Method != http.MethodPost {
					t.Errorf("expected POST method, got %s", r.Method)
				}
				if r.URL.String() != defaultAPIURL {
					t.Errorf("expected URL %s, got %s", defaultAPIURL, r.URL.String())
				}
				if vals, ok := r.Header["Api-Key"]; !ok || len(vals) != 1 || vals[0] != "my-secret-api-key" {
					t.Errorf("expected exact Api-Key header %q, got %v", "my-secret-api-key", r.Header["Api-Key"])
				}
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("expected Content-Type application/json, got %s", got)
				}
				if got := r.Header.Get("Accept"); got != "application/json" {
					t.Errorf("expected Accept application/json, got %s", got)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatalf("failed to read request body: %v", err)
				}
				var req smsRequest
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatalf("failed to unmarshal request body: %v", err)
				}
				expectedText := "TRIGGERED: api-server - healthcheck failed"
				if req.Text != expectedText {
					t.Errorf("expected text %q, got %q", expectedText, req.Text)
				}
				if req.LineNumber != "+983000505" {
					t.Errorf("expected line_number %q, got %q", "+983000505", req.LineNumber)
				}
				if req.NumberFormat != "english" {
					t.Errorf("expected default number_format %q, got %q", "english", req.NumberFormat)
				}
				if len(req.Recipients) != 2 || req.Recipients[0] != "09121234567" || req.Recipients[1] != "09351234567" {
					t.Errorf("unexpected recipients: %v", req.Recipients)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"status":"success","data":12345}`)),
				}
			}),
			ExpectedError: false,
		},
		{
			Name: "resolved-success-with-persian-format",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:       "my-secret-api-key",
					LineNumber:   "+983000505",
					Recipients:   []string{"09121234567"},
					NumberFormat: "persian",
				},
			},
			Endpoint: endpoint.Endpoint{Name: "api-server"},
			Alert:    alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				body, _ := io.ReadAll(r.Body)
				var req smsRequest
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatalf("failed to unmarshal request body: %v", err)
				}
				expectedText := "RESOLVED: api-server - service recovered"
				if req.Text != expectedText {
					t.Errorf("expected text %q, got %q", expectedText, req.Text)
				}
				if req.NumberFormat != "persian" {
					t.Errorf("expected number_format %q, got %q", "persian", req.NumberFormat)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"status":"success","data":67890}`)),
				}
			}),
			ExpectedError: false,
		},
		{
			Name: "http-error-status",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "bad-key",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
			},
			Endpoint: endpoint.Endpoint{Name: "api-server"},
			Alert:    alert.Alert{Description: &firstDescription},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader(`{"status":"error","message":"unauthorized"}`)),
				}
			}),
			ExpectedError: true,
		},
		{
			Name: "api-error-status-in-200-body",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "my-secret-api-key",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
			},
			Endpoint: endpoint.Endpoint{Name: "api-server"},
			Alert:    alert.Alert{Description: &firstDescription},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"status":"error","message":"insufficient balance"}`)),
				}
			}),
			ExpectedError: true,
		},
		{
			Name: "group-and-alert-overrides-applied",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "default-key",
					LineNumber: "+983000505",
					Recipients: []string{"09120000000"},
				},
				Overrides: []Override{
					{
						Group: "ops",
						Config: Config{
							LineNumber: "+9850009999",
							Recipients: []string{"09121111111"},
						},
					},
				},
			},
			Endpoint: endpoint.Endpoint{Name: "db", Group: "ops"},
			Alert: alert.Alert{
				Description: &firstDescription,
				ProviderOverride: map[string]any{
					"api-key":       "override-key",
					"number-format": "persian",
				},
			},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				if got := r.Header.Get("Api-Key"); got != "override-key" {
					t.Errorf("expected overridden Api-Key %q, got %q", "override-key", got)
				}
				body, _ := io.ReadAll(r.Body)
				var req smsRequest
				_ = json.Unmarshal(body, &req)
				if req.LineNumber != "+9850009999" {
					t.Errorf("expected group-overridden line_number %q, got %q", "+9850009999", req.LineNumber)
				}
				if len(req.Recipients) != 1 || req.Recipients[0] != "09121111111" {
					t.Errorf("expected group-overridden recipients, got %v", req.Recipients)
				}
				if req.NumberFormat != "persian" {
					t.Errorf("expected alert-overridden number_format %q, got %q", "persian", req.NumberFormat)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       http.NoBody,
				}
			}),
			ExpectedError: false,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			client.InjectHTTPClient(&http.Client{Transport: scenario.MockRoundTripper})
			err := scenario.Provider.Send(
				&scenario.Endpoint,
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
				t.Errorf("expected no error, got %v", err)
			}
		})
	}
}

func TestAlertProvider_GetDefaultAlert(t *testing.T) {
	if (&AlertProvider{}).GetDefaultAlert() != nil {
		t.Error("expected default alert to be nil")
	}
	if (&AlertProvider{DefaultAlert: &alert.Alert{}}).GetDefaultAlert() == nil {
		t.Error("expected default alert to be non-nil")
	}
}

func TestAlertProvider_GetConfig(t *testing.T) {
	scenarios := []struct {
		Name           string
		Provider       AlertProvider
		InputGroup     string
		InputAlert     alert.Alert
		ExpectedOutput Config
		ExpectedError  error
	}{
		{
			Name: "provider-no-override",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:       "key-1",
					LineNumber:   "+983000505",
					Recipients:   []string{"09121234567"},
					NumberFormat: "english",
				},
			},
			InputGroup: "",
			InputAlert: alert.Alert{},
			ExpectedOutput: Config{
				APIKey:       "key-1",
				LineNumber:   "+983000505",
				Recipients:   []string{"09121234567"},
				NumberFormat: "english",
			},
			ExpectedError: nil,
		},
		{
			Name: "provider-group-override",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "key-1",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
				Overrides: []Override{
					{
						Group: "group-a",
						Config: Config{
							APIKey:       "key-2",
							LineNumber:   "+9850001234",
							Recipients:   []string{"09351234567"},
							NumberFormat: "persian",
						},
					},
				},
			},
			InputGroup: "group-a",
			InputAlert: alert.Alert{},
			ExpectedOutput: Config{
				APIKey:       "key-2",
				LineNumber:   "+9850001234",
				Recipients:   []string{"09351234567"},
				NumberFormat: "persian",
			},
			ExpectedError: nil,
		},
		{
			Name: "provider-alert-override-takes-precedence",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "key-1",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
				Overrides: []Override{
					{
						Group: "group-a",
						Config: Config{
							APIKey:     "key-2",
							Recipients: []string{"09351234567"},
						},
					},
				},
			},
			InputGroup: "group-a",
			InputAlert: alert.Alert{
				ProviderOverride: map[string]any{
					"api-key":       "key-3",
					"line-number":   "+9890001111",
					"recipients":    []string{"09191234567"},
					"number-format": "persian",
				},
			},
			ExpectedOutput: Config{
				APIKey:       "key-3",
				LineNumber:   "+9890001111",
				Recipients:   []string{"09191234567"},
				NumberFormat: "persian",
			},
			ExpectedError: nil,
		},
		{
			Name: "provider-invalid-alert-override",
			Provider: AlertProvider{
				DefaultConfig: Config{
					APIKey:     "key-1",
					LineNumber: "+983000505",
					Recipients: []string{"09121234567"},
				},
			},
			InputGroup: "",
			InputAlert: alert.Alert{
				ProviderOverride: map[string]any{
					"number-format": "invalid",
				},
			},
			ExpectedError: ErrInvalidNumberFormat,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			got, err := scenario.Provider.GetConfig(scenario.InputGroup, &scenario.InputAlert)
			if scenario.ExpectedError != nil {
				if err == nil {
					t.Fatalf("expected error %v, got nil", scenario.ExpectedError)
				}
				if err.Error() != scenario.ExpectedError.Error() {
					t.Fatalf("expected error %v, got %v", scenario.ExpectedError, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got.APIKey != scenario.ExpectedOutput.APIKey {
				t.Errorf("expected APIKey %q, got %q", scenario.ExpectedOutput.APIKey, got.APIKey)
			}
			if got.LineNumber != scenario.ExpectedOutput.LineNumber {
				t.Errorf("expected LineNumber %q, got %q", scenario.ExpectedOutput.LineNumber, got.LineNumber)
			}
			if got.NumberFormat != scenario.ExpectedOutput.NumberFormat {
				t.Errorf("expected NumberFormat %q, got %q", scenario.ExpectedOutput.NumberFormat, got.NumberFormat)
			}
			if len(got.Recipients) != len(scenario.ExpectedOutput.Recipients) {
				t.Fatalf("expected %d recipients, got %d", len(scenario.ExpectedOutput.Recipients), len(got.Recipients))
			}
			for i := range got.Recipients {
				if got.Recipients[i] != scenario.ExpectedOutput.Recipients[i] {
					t.Errorf("recipient[%d]: expected %q, got %q", i, scenario.ExpectedOutput.Recipients[i], got.Recipients[i])
				}
			}
			if err := scenario.Provider.ValidateOverrides(scenario.InputGroup, &scenario.InputAlert); err != nil {
				t.Errorf("expected ValidateOverrides to succeed, got %v", err)
			}
		})
	}
}
