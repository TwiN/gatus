package mezon

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/test"
)

func TestAlertProvider_Validate(t *testing.T) {
	invalidProvider := AlertProvider{DefaultConfig: Config{WebhookURL: ""}}
	if err := invalidProvider.Validate(); err == nil {
		t.Error("provider shouldn't have been valid")
	}
	validProvider := AlertProvider{DefaultConfig: Config{WebhookURL: "https://example.com/webhooks/1/tok"}}
	if err := validProvider.Validate(); err != nil {
		t.Error("provider should've been valid")
	}
}

func TestAlertProvider_ValidateWithOverride(t *testing.T) {
	providerWithEmptyGroup := AlertProvider{
		DefaultConfig: Config{WebhookURL: "https://example.com/webhooks/1/tok"},
		Overrides:     []Override{{Group: "", Config: Config{WebhookURL: "https://example.com/webhooks/2/tok"}}},
	}
	if err := providerWithEmptyGroup.Validate(); err == nil {
		t.Error("provider with empty override group shouldn't have been valid")
	}
	providerWithDuplicateGroup := AlertProvider{
		DefaultConfig: Config{WebhookURL: "https://example.com/webhooks/1/tok"},
		Overrides: []Override{
			{Group: "group", Config: Config{WebhookURL: "https://example.com/webhooks/2/tok"}},
			{Group: "group", Config: Config{WebhookURL: "https://example.com/webhooks/3/tok"}},
		},
	}
	if err := providerWithDuplicateGroup.Validate(); err == nil {
		t.Error("provider with duplicate override group shouldn't have been valid")
	}
	providerWithoutDefaultURL := AlertProvider{
		Overrides: []Override{{Group: "group", Config: Config{WebhookURL: "https://example.com/webhooks/2/tok"}}},
	}
	if err := providerWithoutDefaultURL.Validate(); err == nil {
		t.Error("provider without default webhook-url shouldn't have been valid")
	}
	providerWithValidOverride := AlertProvider{
		DefaultConfig: Config{WebhookURL: "https://example.com/webhooks/1/tok"},
		Overrides:     []Override{{Group: "group", Config: Config{WebhookURL: "https://example.com/webhooks/2/tok"}}},
	}
	if err := providerWithValidOverride.Validate(); err != nil {
		t.Error("provider should've been valid, got:", err)
	}
}

func TestAlertProvider_Send(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	desc := "description-1"
	const webhookURL = "https://example.com/webhooks/123456/secret-token-value"
	scenarios := []struct {
		Name             string
		Provider         AlertProvider
		Resolved         bool
		MockRoundTripper test.MockRoundTripper
		ExpectedError    bool
		ExpectedContains string
	}{
		{
			Name:     "triggered",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: webhookURL}},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				if r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("expected Content-Type application/json, got %s", r.Header.Get("Content-Type"))
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			}),
			ExpectedError: false,
		},
		{
			Name:     "triggered-400-invalid-token",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: webhookURL}},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader("Invalid token"))}
			}),
			ExpectedError:    true,
			ExpectedContains: "Invalid token",
		},
		{
			Name:     "triggered-500",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: webhookURL}},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}
			}),
			ExpectedError:    true,
			ExpectedContains: "500",
		},
		{
			Name:     "resolved",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: webhookURL}},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			}),
			ExpectedError: false,
		},
		{
			Name:     "resolved-500",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: webhookURL}},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}
			}),
			ExpectedError:    true,
			ExpectedContains: "500",
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			client.InjectHTTPClient(&http.Client{Transport: scenario.MockRoundTripper})
			err := scenario.Provider.Send(
				&endpoint.Endpoint{Name: "endpoint-name"},
				&alert.Alert{Description: &desc, SuccessThreshold: 5, FailureThreshold: 3},
				&endpoint.Result{
					ConditionResults: []*endpoint.ConditionResult{
						{Condition: "[CONNECTED] == true", Success: scenario.Resolved},
						{Condition: "[STATUS] == 200", Success: scenario.Resolved},
					},
				},
				scenario.Resolved,
			)
			if scenario.ExpectedError && err == nil {
				t.Fatal("expected error, got none")
			}
			if !scenario.ExpectedError && err != nil {
				t.Fatalf("expected no error, got %s", err.Error())
			}
			if scenario.ExpectedError && strings.Contains(err.Error(), webhookURL) {
				t.Fatalf("error leaked webhook URL: %s", err.Error())
			}
			if scenario.ExpectedContains != "" && !strings.Contains(err.Error(), scenario.ExpectedContains) {
				t.Fatalf("expected error to contain %q, got %q", scenario.ExpectedContains, err.Error())
			}
		})
	}
}

func TestAlertProvider_Send_URLNotLeakedOnConnectionFailure(t *testing.T) {
	const secretToken = "999999.SECRET-TOKEN-MUST-NOT-LEAK"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack not supported", http.StatusInternalServerError)
			return
		}
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	defer ts.Close()
	secretURL := ts.URL + "/webhooks/12345/" + secretToken
	provider := AlertProvider{DefaultConfig: Config{WebhookURL: secretURL}}
	err := provider.Send(&endpoint.Endpoint{Name: "endpoint-name"}, &alert.Alert{FailureThreshold: 1}, &endpoint.Result{}, false)
	if err == nil {
		t.Fatal("expected connection error, got nil")
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), secretURL) {
		t.Fatalf("webhook URL/token leaked in error: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("expected redacted marker in error, got: %s", err.Error())
	}
}

func TestAlertProvider_Send_URLNotLeakedOnInvalidURL(t *testing.T) {
	badURL := "https://example.com/webhooks/12345/secret-token\nnewline"
	provider := AlertProvider{DefaultConfig: Config{WebhookURL: badURL}}
	err := provider.Send(&endpoint.Endpoint{Name: "endpoint-name"}, &alert.Alert{FailureThreshold: 1}, &endpoint.Result{}, false)
	if err == nil {
		t.Fatal("expected error for malformed URL, got nil")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("malformed webhook URL leaked in error: %s", err.Error())
	}
}

func decodeBody(t *testing.T, raw []byte) Body {
	t.Helper()
	var body Body
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("invalid JSON body: %v\n%s", err, string(raw))
	}
	if body.Type != "hook" {
		t.Fatalf("expected type hook, got %q", body.Type)
	}
	if !utf8.ValidString(body.Message.Text) {
		t.Fatalf("message text contains invalid UTF-8")
	}
	return body
}

func TestAlertProvider_buildRequestBody(t *testing.T) {
	desc := "description-1"
	specialDesc := "Quote \"d\" \\ slash\nLine2\tTab <b>bold</b> & `code`"
	scenarios := []struct {
		Name     string
		Provider AlertProvider
		Endpoint endpoint.Endpoint
		Alert    alert.Alert
		Result   *endpoint.Result
		Resolved bool
		Check    func(t *testing.T, b Body, raw []byte)
	}{
		{
			Name:     "triggered",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: "https://example.com"}},
			Endpoint: endpoint.Endpoint{Name: "api"},
			Alert:    alert.Alert{Description: &desc, FailureThreshold: 3, SuccessThreshold: 2},
			Result: &endpoint.Result{
				ConditionResults: []*endpoint.ConditionResult{
					{Condition: "[CONNECTED] == true", Success: false},
					{Condition: "[STATUS] == 200", Success: false},
				},
				Errors: []string{"connection refused"},
			},
			Resolved: false,
			Check: func(t *testing.T, b Body, _ []byte) {
				expected := "🔴 Gatus\nAn alert for api has been triggered due to having failed 3 time(s) in a row\ndescription-1\nCondition results:\n❌ [CONNECTED] == true\n❌ [STATUS] == 200\nErrors:\n- connection refused"
				if b.Message.Text != expected {
					t.Errorf("expected:\n%q\ngot:\n%q", expected, b.Message.Text)
				}
				if len(b.Message.Marks) != 1 || b.Message.Marks[0] != (Mark{Type: "b", Start: 0, End: 8}) {
					t.Errorf("unexpected marks: %+v", b.Message.Marks)
				}
			},
		},
		{
			Name:     "triggered-with-group-and-special-chars",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: "https://example.com"}},
			Endpoint: endpoint.Endpoint{Name: "api", Group: "core"},
			Alert:    alert.Alert{Description: &specialDesc, FailureThreshold: 2},
			Result:   &endpoint.Result{},
			Resolved: false,
			Check: func(t *testing.T, b Body, _ []byte) {
				if !strings.Contains(b.Message.Text, "core/api") || !strings.Contains(b.Message.Text, specialDesc) {
					t.Errorf("expected group and exact special description, got:\n%q", b.Message.Text)
				}
			},
		},
		{
			Name:     "resolved-omits-errors-custom-emoji-title",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: "https://example.com", Title: "Ops 🚀"}},
			Endpoint: endpoint.Endpoint{Name: "api"},
			Alert:    alert.Alert{Description: &desc, SuccessThreshold: 5},
			Result: &endpoint.Result{
				ConditionResults: []*endpoint.ConditionResult{{Condition: "[STATUS] == 200", Success: true}},
				Errors:           []string{"stale error"},
			},
			Resolved: true,
			Check: func(t *testing.T, b Body, _ []byte) {
				first := "🟢 Ops 🚀"
				if !strings.HasPrefix(b.Message.Text, first+"\n") {
					t.Errorf("expected prefix %q, got %q", first, b.Message.Text)
				}
				if len(b.Message.Marks) != 1 || b.Message.Marks[0].End != 9 {
					t.Errorf("expected UTF-16 bold end=9 for %q, got %+v", first, b.Message.Marks)
				}
				if strings.Contains(b.Message.Text, "stale error") || strings.Contains(b.Message.Text, "Errors:") {
					t.Errorf("resolved message should omit errors, got %q", b.Message.Text)
				}
				if !strings.Contains(b.Message.Text, "✅ [STATUS] == 200") {
					t.Errorf("expected passing condition, got %q", b.Message.Text)
				}
			},
		},
		{
			Name:     "nil-result-safe",
			Provider: AlertProvider{DefaultConfig: Config{WebhookURL: "https://example.com"}},
			Endpoint: endpoint.Endpoint{Name: "api"},
			Alert:    alert.Alert{FailureThreshold: 1},
			Result:   nil,
			Resolved: false,
			Check: func(t *testing.T, b Body, _ []byte) {
				if !strings.Contains(b.Message.Text, "An alert for api has been triggered") {
					t.Errorf("unexpected text: %q", b.Message.Text)
				}
			},
		},
	}
	for _, s := range scenarios {
		t.Run(s.Name, func(t *testing.T) {
			cfg, err := s.Provider.GetConfig(s.Endpoint.Group, &s.Alert)
			if err != nil {
				t.Fatal(err)
			}
			raw := s.Provider.buildRequestBody(cfg, &s.Endpoint, &s.Alert, s.Result, s.Resolved)
			s.Check(t, decodeBody(t, raw), raw)
		})
	}
}

func TestAlertProvider_buildRequestBody_TruncationAndByteBudget(t *testing.T) {
	t.Run("multibyte-description-and-error-truncated-by-rune", func(t *testing.T) {
		longDesc := strings.Repeat("ệ", 400)
		longErr := strings.Repeat("🔥", 400)
		provider := AlertProvider{DefaultConfig: Config{WebhookURL: "https://example.com"}}
		raw := provider.buildRequestBody(
			&provider.DefaultConfig,
			&endpoint.Endpoint{Name: "api"},
			&alert.Alert{Description: &longDesc, FailureThreshold: 1},
			&endpoint.Result{Errors: []string{longErr}},
			false,
		)
		body := decodeBody(t, raw)
		wantDesc := strings.Repeat("ệ", maxFieldRunes) + "…"
		wantErr := "- " + strings.Repeat("🔥", maxFieldRunes) + "…"
		if !strings.Contains(body.Message.Text, wantDesc) {
			t.Errorf("expected rune-truncated Vietnamese description")
		}
		if !strings.Contains(body.Message.Text, wantErr) {
			t.Errorf("expected rune-truncated emoji error")
		}
	})

	t.Run("byte-budget-stops-cleanly-with-and-N-more-and-no-orphan-header", func(t *testing.T) {
		conds := make([]*endpoint.ConditionResult, 0, 20)
		for i := 0; i < 20; i++ {
			conds = append(conds, &endpoint.ConditionResult{
				Condition: fmt.Sprintf("[BODY].field_%d == %s", i, strings.Repeat("<", 100)),
				Success:   false,
			})
		}
		errs := make([]string, 0, 15)
		for i := 0; i < 15; i++ {
			errs = append(errs, fmt.Sprintf("error-%d: %s", i, strings.Repeat("ệ", 200)))
		}
		provider := AlertProvider{DefaultConfig: Config{WebhookURL: "https://example.com"}}
		raw := provider.buildRequestBody(
			&provider.DefaultConfig,
			&endpoint.Endpoint{Name: "api"},
			&alert.Alert{FailureThreshold: 3},
			&endpoint.Result{ConditionResults: conds, Errors: errs},
			false,
		)
		body := decodeBody(t, raw)
		if len(raw) >= 4000 {
			t.Fatalf("expected raw JSON under 4000 bytes, got %d", len(raw))
		}
		if !strings.Contains(body.Message.Text, "... and ") || !strings.HasSuffix(body.Message.Text, " more") {
			t.Fatalf("expected '... and N more' suffix, got:\n%s", body.Message.Text)
		}
		if strings.Contains(body.Message.Text, "Errors:\n...") {
			t.Fatalf("orphan Errors header found:\n%s", body.Message.Text)
		}
		shownConds := strings.Count(body.Message.Text, "❌ ")
		var omitted int
		idx := strings.LastIndex(body.Message.Text, "... and ")
		if _, err := fmt.Sscanf(body.Message.Text[idx:], "... and %d more", &omitted); err != nil {
			t.Fatalf("failed to parse omitted count: %v", err)
		}
		if shownConds+omitted != len(conds)+len(errs) {
			t.Fatalf("expected shown(%d) + omitted(%d) == total(%d)", shownConds, omitted, len(conds)+len(errs))
		}
	})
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
		DefaultConfig: Config{WebhookURL: "https://default.example.com", Title: "Default"},
		Overrides: []Override{
			{Group: "ops", Config: Config{WebhookURL: "https://group.example.com", Title: "Ops"}},
		},
	}
	got, err := provider.GetConfig("", &alert.Alert{})
	if err != nil || got.WebhookURL != "https://default.example.com" || got.Title != "Default" {
		t.Fatalf("unexpected default config: %+v err=%v", got, err)
	}
	got, err = provider.GetConfig("ops", &alert.Alert{})
	if err != nil || got.WebhookURL != "https://group.example.com" || got.Title != "Ops" {
		t.Fatalf("unexpected group override config: %+v err=%v", got, err)
	}
	got, err = provider.GetConfig("ops", &alert.Alert{ProviderOverride: map[string]any{"webhook-url": "https://alert.example.com"}})
	if err != nil || got.WebhookURL != "https://alert.example.com" || got.Title != "Ops" {
		t.Fatalf("unexpected alert override config: %+v err=%v", got, err)
	}
	if err := provider.ValidateOverrides("ops", &alert.Alert{ProviderOverride: map[string]any{"webhook-url": []string{"bad"}}}); err == nil {
		t.Fatal("expected error for invalid override YAML")
	}
}
