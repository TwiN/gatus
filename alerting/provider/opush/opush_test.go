package opush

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
	testPushURL    = "https://opu.sh/AbCdEfGhIjKlMnOpQrStUv"
	testChannelURL = "https://opu.sh/c/CcCcCcCcCcCcCcCcCcCc42"
)

func TestAlertProvider_Validate(t *testing.T) {
	scenarios := []struct {
		Name          string
		Provider      AlertProvider
		ExpectedError error
	}{
		{
			Name:          "empty",
			Provider:      AlertProvider{},
			ExpectedError: ErrPushURLNotSet,
		},
		{
			Name:     "valid",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL}},
		},
		{
			Name:     "valid-channel-with-options",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testChannelURL, Level: "critical", ResolvedLevel: "passive", NotificationGroup: "gatus", Sound: "alarm", URL: "https://status.example.com"}},
		},
		{
			Name:     "valid-self-hosted",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: "http://opush.internal:8080/api/AbCdEfGhIjKlMnOpQrStUv"}},
		},
		{
			Name:          "invalid-scheme",
			Provider:      AlertProvider{DefaultConfig: Config{PushURL: "ftp://opu.sh/AbCdEfGhIjKlMnOpQrStUv"}},
			ExpectedError: ErrInvalidPushURL,
		},
		{
			Name:          "invalid-query",
			Provider:      AlertProvider{DefaultConfig: Config{PushURL: testPushURL + "?level=critical"}},
			ExpectedError: ErrInvalidPushURL,
		},
		{
			Name:          "invalid-without-host",
			Provider:      AlertProvider{DefaultConfig: Config{PushURL: "https:///AbCdEfGhIjKlMnOpQrStUv"}},
			ExpectedError: ErrInvalidPushURL,
		},
		{
			Name:          "invalid-level",
			Provider:      AlertProvider{DefaultConfig: Config{PushURL: testPushURL, Level: "loud"}},
			ExpectedError: ErrInvalidLevel,
		},
		{
			Name:          "invalid-resolved-level",
			Provider:      AlertProvider{DefaultConfig: Config{PushURL: testPushURL, ResolvedLevel: "Critical"}},
			ExpectedError: ErrInvalidLevel,
		},
		{
			Name: "valid-override",
			Provider: AlertProvider{
				DefaultConfig: Config{PushURL: testPushURL},
				Overrides:     []Override{{Group: "production", Config: Config{PushURL: testChannelURL}}},
			},
		},
		{
			Name: "invalid-override-without-group",
			Provider: AlertProvider{
				DefaultConfig: Config{PushURL: testPushURL},
				Overrides:     []Override{{Config: Config{PushURL: testChannelURL}}},
			},
			ExpectedError: ErrDuplicateGroupOverride,
		},
		{
			Name: "invalid-duplicate-override",
			Provider: AlertProvider{
				DefaultConfig: Config{PushURL: testPushURL},
				Overrides: []Override{
					{Group: "production", Config: Config{PushURL: testChannelURL}},
					{Group: "production", Config: Config{PushURL: testChannelURL}},
				},
			},
			ExpectedError: ErrDuplicateGroupOverride,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			err := scenario.Provider.Validate()
			if !errors.Is(err, scenario.ExpectedError) {
				t.Errorf("expected error %v, got %v", scenario.ExpectedError, err)
			}
		})
	}
}

func TestAlertProvider_Send(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	description := "description-1"
	scenarios := []struct {
		Name             string
		Provider         AlertProvider
		Resolved         bool
		MockRoundTripper test.MockRoundTripper
		ExpectedError    string
	}{
		{
			Name:     "triggered",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL}},
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				if r.Method != http.MethodPost || r.URL.String() != testPushURL || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"code":200,"message":"success"}`))}
			}),
		},
		{
			Name:     "resolved-to-channel",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testChannelURL}},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				if r.URL.String() != testChannelURL {
					t.Errorf("unexpected URL: %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"code":200,"message":"success","data":[]}`))}
			}),
		},
		{
			Name:     "empty-response-body",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL}},
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			}),
		},
		{
			Name:     "http-error",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL}},
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"code":400,"message":"failed to get device token: device key not found"}`))}
			}),
			ExpectedError: "returned status code 400",
		},
		{
			Name:     "error-in-response-body",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL}},
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"code":429,"message":"too many pushes"}`))}
			}),
			ExpectedError: "returned code 429: too many pushes",
		},
		{
			Name:          "invalid-config",
			Provider:      AlertProvider{DefaultConfig: Config{PushURL: testPushURL, Level: "loud"}},
			ExpectedError: ErrInvalidLevel.Error(),
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			client.InjectHTTPClient(&http.Client{Transport: scenario.MockRoundTripper})
			err := scenario.Provider.Send(
				&endpoint.Endpoint{Name: "endpoint-name"},
				&alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3},
				&endpoint.Result{
					ConditionResults: []*endpoint.ConditionResult{
						{Condition: "[CONNECTED] == true", Success: scenario.Resolved},
						{Condition: "[STATUS] == 200", Success: scenario.Resolved},
					},
				},
				scenario.Resolved,
			)
			if scenario.ExpectedError == "" && err != nil {
				t.Error("expected no error, got", err.Error())
			}
			if scenario.ExpectedError != "" && (err == nil || !strings.Contains(err.Error(), scenario.ExpectedError)) {
				t.Errorf("expected error containing %q, got %v", scenario.ExpectedError, err)
			}
		})
	}
}

func TestAlertProvider_SendDoesNotLeakPushURL(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	client.InjectHTTPClient(&http.Client{Transport: test.MockRoundTripper(func(r *http.Request) *http.Response {
		return nil
	})})
	provider := AlertProvider{DefaultConfig: Config{PushURL: testPushURL}}
	err := provider.Send(&endpoint.Endpoint{Name: "endpoint-name"}, &alert.Alert{}, &endpoint.Result{}, false)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "AbCdEfGhIjKlMnOpQrStUv") {
		t.Errorf("expected push key to be left out of the error, got %q", err.Error())
	}
}

func TestAlertProvider_buildRequestBody(t *testing.T) {
	firstDescription := "description-1"
	secondDescription := "description-2"
	scenarios := []struct {
		Name         string
		Provider     AlertProvider
		Alert        alert.Alert
		Resolved     bool
		ExpectedBody Body
	}{
		{
			Name:     "triggered",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL}},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			ExpectedBody: Body{
				Title: "Gatus: endpoint-name",
				Body:  "An alert for endpoint-name has been triggered due to having failed 3 time(s) in a row with the following description: description-1\n❌ - [CONNECTED] == true\n❌ - [STATUS] == 200",
				Level: "timeSensitive",
			},
		},
		{
			Name:     "resolved",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL}},
			Alert:    alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			ExpectedBody: Body{
				Title: "Gatus: endpoint-name",
				Body:  "An alert for endpoint-name has been resolved after passing successfully 5 time(s) in a row with the following description: description-2\n✅ - [CONNECTED] == true\n✅ - [STATUS] == 200",
				Level: "active",
			},
		},
		{
			Name:     "triggered-with-options",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL, Title: "Production", Level: "critical", ResolvedLevel: "passive", NotificationGroup: "gatus", Sound: "alarm", URL: "https://status.example.com"}},
			Alert:    alert.Alert{SuccessThreshold: 5, FailureThreshold: 3},
			ExpectedBody: Body{
				Title: "Production",
				Body:  "An alert for endpoint-name has been triggered due to having failed 3 time(s) in a row\n❌ - [CONNECTED] == true\n❌ - [STATUS] == 200",
				Level: "critical",
				Group: "gatus",
				Sound: "alarm",
				URL:   "https://status.example.com",
			},
		},
		{
			Name:     "resolved-with-options",
			Provider: AlertProvider{DefaultConfig: Config{PushURL: testPushURL, Level: "critical", ResolvedLevel: "passive"}},
			Alert:    alert.Alert{SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			ExpectedBody: Body{
				Title: "Gatus: endpoint-name",
				Body:  "An alert for endpoint-name has been resolved after passing successfully 5 time(s) in a row\n✅ - [CONNECTED] == true\n✅ - [STATUS] == 200",
				Level: "passive",
			},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			cfg, err := scenario.Provider.GetConfig("", &scenario.Alert)
			if err != nil {
				t.Fatal("expected no error, got", err.Error())
			}
			body := scenario.Provider.buildRequestBody(
				cfg,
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
			var actual Body
			if err := json.Unmarshal(body, &actual); err != nil {
				t.Fatal("expected body to be valid JSON, got", err.Error())
			}
			if actual != scenario.ExpectedBody {
				t.Errorf("expected:\n%#v\ngot:\n%#v", scenario.ExpectedBody, actual)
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
			Name:           "provider-no-override",
			Provider:       AlertProvider{DefaultConfig: Config{PushURL: testPushURL}},
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{PushURL: testPushURL, Level: DefaultLevel, ResolvedLevel: DefaultResolvedLevel},
		},
		{
			Name: "provider-with-group-override",
			Provider: AlertProvider{
				DefaultConfig: Config{PushURL: testPushURL, NotificationGroup: "gatus"},
				Overrides:     []Override{{Group: "production", Config: Config{PushURL: testChannelURL, Level: "critical"}}},
			},
			InputGroup:     "production",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{PushURL: testChannelURL, Level: "critical", ResolvedLevel: DefaultResolvedLevel, NotificationGroup: "gatus"},
		},
		{
			Name: "provider-with-group-and-alert-override",
			Provider: AlertProvider{
				DefaultConfig: Config{PushURL: testPushURL},
				Overrides:     []Override{{Group: "production", Config: Config{PushURL: testChannelURL, Level: "critical"}}},
			},
			InputGroup:     "production",
			InputAlert:     alert.Alert{ProviderOverride: map[string]any{"level": "passive", "sound": "alarm", "title": "Production"}},
			ExpectedOutput: Config{PushURL: testChannelURL, Title: "Production", Level: "passive", ResolvedLevel: DefaultResolvedLevel, Sound: "alarm"},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			got, err := scenario.Provider.GetConfig(scenario.InputGroup, &scenario.InputAlert)
			if err != nil {
				t.Fatal("unexpected error:", err)
			}
			if *got != scenario.ExpectedOutput {
				t.Errorf("expected:\n%#v\ngot:\n%#v", scenario.ExpectedOutput, *got)
			}
			if err := scenario.Provider.ValidateOverrides(scenario.InputGroup, &scenario.InputAlert); err != nil {
				t.Errorf("unexpected error: %s", err)
			}
		})
	}
}
