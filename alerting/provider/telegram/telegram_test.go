package telegram

import (
	"encoding/json"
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
	t.Run("invalid-provider", func(t *testing.T) {
		invalidProvider := AlertProvider{DefaultConfig: Config{Token: "", ID: ""}}
		if err := invalidProvider.Validate(); err == nil {
			t.Error("provider shouldn't have been valid")
		}
	})
	t.Run("valid-provider", func(t *testing.T) {
		validProvider := AlertProvider{DefaultConfig: Config{Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", ID: "12345678"}}
		if err := validProvider.Validate(); err != nil {
			t.Error("provider should've been valid")
		}
	})
	t.Run("invalid-provider-override-nonexist-group", func(t *testing.T) {
		invalidProvider := AlertProvider{DefaultConfig: Config{Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", ID: "12345678"}, Overrides: []*Override{{Config: Config{Token: "token", ID: "id"}}}}
		if err := invalidProvider.Validate(); err == nil {
			t.Error("provider shouldn't have been valid")
		}
	})
	t.Run("invalid-provider-override-duplicate-group", func(t *testing.T) {
		invalidProvider := AlertProvider{DefaultConfig: Config{Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", ID: "12345678"}, Overrides: []*Override{{Group: "group1", Config: Config{Token: "token", ID: "id"}}, {Group: "group1", Config: Config{ID: "id2"}}}}
		if err := invalidProvider.Validate(); err == nil {
			t.Error("provider shouldn't have been valid")
		}
	})
	t.Run("valid-provider-with-overrides", func(t *testing.T) {
		validProvider := AlertProvider{DefaultConfig: Config{Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", ID: "12345678"}, Overrides: []*Override{{Group: "group", Config: Config{Token: "token", ID: "id"}}}}
		if err := validProvider.Validate(); err != nil {
			t.Error("provider should've been valid")
		}
	})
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
			Provider: AlertProvider{DefaultConfig: Config{ID: "123", Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11"}},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			}),
			ExpectedError: false,
		},
		{
			Name:     "triggered-error",
			Provider: AlertProvider{DefaultConfig: Config{ID: "123", Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11"}},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}
			}),
			ExpectedError: true,
		},
		{
			Name:     "resolved",
			Provider: AlertProvider{DefaultConfig: Config{ID: "123", Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11"}},
			Alert:    alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			MockRoundTripper: test.MockRoundTripper(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}
			}),
			ExpectedError: false,
		},
		{
			Name:     "resolved-error",
			Provider: AlertProvider{DefaultConfig: Config{ID: "123", Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11"}},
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
	firstDescription := "description-1"
	secondDescription := "description-2"
	descriptionWithLink := "[link](https://example.org/)"
	scenarios := []struct {
		Name         string
		Provider     AlertProvider
		Alert        alert.Alert
		NoConditions bool
		Errors       []string
		Resolved     bool
		ExpectedBody string
	}{
		{
			Name:         "triggered-with-errors",
			Errors:       []string{"connection refused", "certificate has expired"},
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been triggered:\\n—\\n    \\u003ci\\u003ehealthcheck failed 3 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\ndescription-1  \\n\\n\\u003cb\\u003eCondition results\\u003c/b\\u003e\\n❌ - \\u003ccode\\u003e[CONNECTED] == true\\u003c/code\\u003e\\n❌ - \\u003ccode\\u003e[STATUS] == 200\\u003c/code\\u003e\\n\\u003cb\\u003eErrors\\u003c/b\\u003e\\n\\u003cpre\\u003econnection refused\\ncertificate has expired\\u003c/pre\\u003e\\n\",\"parse_mode\":\"HTML\"}",
		},
		{
			Name:         "triggered-with-special-characters-in-errors-and-no-conditions",
			NoConditions: true,
			Errors:       []string{"disk_usage [root] above 90% for `/` & <b>"},
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been triggered:\\n—\\n    \\u003ci\\u003ehealthcheck failed 3 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\ndescription-1  \\n\\n\\u003cb\\u003eErrors\\u003c/b\\u003e\\n\\u003cpre\\u003edisk_usage [root] above 90% for `/` \\u0026amp; \\u0026lt;b\\u0026gt;\\u003c/pre\\u003e\\n\",\"parse_mode\":\"HTML\"}",
		},
		{
			Name:         "triggered-with-long-errors-truncated-inside-multibyte-character",
			NoConditions: true,
			Errors:       []string{strings.Repeat("a", 1499) + "ü is cut"},
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been triggered:\\n—\\n    \\u003ci\\u003ehealthcheck failed 3 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\ndescription-1  \\n\\n\\u003cb\\u003eErrors\\u003c/b\\u003e\\n\\u003cpre\\u003e" + strings.Repeat("a", 1499) + "…\\u003c/pre\\u003e\\n\",\"parse_mode\":\"HTML\"}",
		},
		{
			Name:         "triggered-with-errors-and-no-conditions-and-no-description",
			NoConditions: true,
			Errors:       []string{"connection refused"},
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been triggered:\\n—\\n    \\u003ci\\u003ehealthcheck failed 3 time(s) in a row\\u003c/i\\u003e\\n—  \\n\\u003cb\\u003eErrors\\u003c/b\\u003e\\n\\u003cpre\\u003econnection refused\\u003c/pre\\u003e\\n\",\"parse_mode\":\"HTML\"}",
		},
		{
			Name:         "resolved-without-errors",
			NoConditions: true,
			Errors:       []string{"stale error"},
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     true,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been resolved:\\n—\\n    \\u003ci\\u003ehealthcheck passing successfully 5 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\ndescription-2  \\n\",\"parse_mode\":\"HTML\"}",
		},
		{
			Name:         "triggered",
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been triggered:\\n—\\n    \\u003ci\\u003ehealthcheck failed 3 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\ndescription-1  \\n\\n\\u003cb\\u003eCondition results\\u003c/b\\u003e\\n❌ - \\u003ccode\\u003e[CONNECTED] == true\\u003c/code\\u003e\\n❌ - \\u003ccode\\u003e[STATUS] == 200\\u003c/code\\u003e\\n\",\"parse_mode\":\"HTML\"}",
		},
		{
			Name:         "resolved",
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     true,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been resolved:\\n—\\n    \\u003ci\\u003ehealthcheck passing successfully 5 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\ndescription-2  \\n\\n\\u003cb\\u003eCondition results\\u003c/b\\u003e\\n✅ - \\u003ccode\\u003e[CONNECTED] == true\\u003c/code\\u003e\\n✅ - \\u003ccode\\u003e[STATUS] == 200\\u003c/code\\u003e\\n\",\"parse_mode\":\"HTML\"}",
		},
		{
			Name:         "resolved-with-no-conditions",
			NoConditions: true,
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     true,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been resolved:\\n—\\n    \\u003ci\\u003ehealthcheck passing successfully 5 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\ndescription-2  \\n\",\"parse_mode\":\"HTML\"}",
		},
		{
			Name:         "send to topic",
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123", TopicID: "7"}},
			Alert:        alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been triggered:\\n—\\n    \\u003ci\\u003ehealthcheck failed 3 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\ndescription-1  \\n\\n\\u003cb\\u003eCondition results\\u003c/b\\u003e\\n❌ - \\u003ccode\\u003e[CONNECTED] == true\\u003c/code\\u003e\\n❌ - \\u003ccode\\u003e[STATUS] == 200\\u003c/code\\u003e\\n\",\"parse_mode\":\"HTML\",\"message_thread_id\":\"7\"}",
		},
		{
			Name:         "triggered with link in description",
			Provider:     AlertProvider{DefaultConfig: Config{ID: "123"}},
			Alert:        alert.Alert{Description: &descriptionWithLink, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved:     false,
			ExpectedBody: "{\"chat_id\":\"123\",\"text\":\"⛑ \\u003cb\\u003eGatus\\u003c/b\\u003e \\nAn alert for \\u003cb\\u003eendpoint-name\\u003c/b\\u003e has been triggered:\\n—\\n    \\u003ci\\u003ehealthcheck failed 3 time(s) in a row\\u003c/i\\u003e\\n—   \\n\\u003cb\\u003eDescription\\u003c/b\\u003e \\n\\u003ca href=\\\"https://example.org/\\\"\\u003elink\\u003c/a\\u003e  \\n\\n\\u003cb\\u003eCondition results\\u003c/b\\u003e\\n❌ - \\u003ccode\\u003e[CONNECTED] == true\\u003c/code\\u003e\\n❌ - \\u003ccode\\u003e[STATUS] == 200\\u003c/code\\u003e\\n\",\"parse_mode\":\"HTML\"}",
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
			body := scenario.Provider.buildRequestBody(
				&scenario.Provider.DefaultConfig,
				&endpoint.Endpoint{Name: "endpoint-name"},
				&scenario.Alert,
				&endpoint.Result{ConditionResults: conditionResults, Errors: scenario.Errors},
				scenario.Resolved,
			)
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

func TestAlertProvider_buildRequestBody_EscapesHTML(t *testing.T) {
	provider := AlertProvider{DefaultConfig: Config{ID: "123"}}
	for _, resolved := range []bool{false, true} {
		var body Body
		if err := json.Unmarshal(provider.buildRequestBody(
			&provider.DefaultConfig,
			&endpoint.Endpoint{Name: "a<b", Group: "c&d"},
			&alert.Alert{SuccessThreshold: 5, FailureThreshold: 3},
			&endpoint.Result{ConditionResults: []*endpoint.ConditionResult{{Condition: "[RESPONSE_TIME] < 500", Success: resolved}}},
			resolved,
		), &body); err != nil {
			t.Fatal("expected body to be valid JSON, got error:", err.Error())
		}
		for _, expected := range []string{"<b>c&amp;d/a&lt;b</b>", "<code>[RESPONSE_TIME] &lt; 500</code>"} {
			if !strings.Contains(body.Text, expected) {
				t.Errorf("expected text to contain %q, got %q", expected, body.Text)
			}
		}
	}
}

func TestAlertProvider_Send_TokenNotLeakedOnConnectionFailure(t *testing.T) {
	t.Parallel()
	const secretToken = "999999:SECRET-TOKEN-MUST-NOT-LEAK"
	// Use a server that immediately closes the connection so client.Do returns a *url.Error.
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

	provider := AlertProvider{DefaultConfig: Config{
		Token:  secretToken,
		ID:     "12345678",
		ApiUrl: ts.URL,
	}}
	description := "test"
	err := provider.Send(
		&endpoint.Endpoint{Name: "endpoint-name"},
		&alert.Alert{Description: &description, SuccessThreshold: 1, FailureThreshold: 1},
		&endpoint.Result{ConditionResults: []*endpoint.ConditionResult{}},
		false,
	)
	if err == nil {
		t.Fatal("expected an error due to connection failure, got none")
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Errorf("error message must not contain the bot token, got: %s", err.Error())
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
	t.Run("get-token-with-override", func(t *testing.T) {
		provider := AlertProvider{DefaultConfig: Config{Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", ID: "12345678"}, Overrides: []*Override{{Group: "group", Config: Config{Token: "groupToken", ID: "overrideID"}}}}
		cfg, err := provider.GetConfig("group", &alert.Alert{})
		if err != nil {
			t.Error("expected no error, got", err)
		}
		if cfg.Token != "groupToken" {
			t.Error("token should have been 'groupToken'")
		}
		if cfg.ID != "overrideID" {
			t.Error("id should have been 'overrideID'")
		}
	})
	t.Run("get-default-token-with-overridden-id", func(t *testing.T) {
		provider := AlertProvider{DefaultConfig: Config{Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", ID: "12345678"}, Overrides: []*Override{{Group: "group", Config: Config{ID: "overrideID"}}}}
		cfg, err := provider.GetConfig("group", &alert.Alert{})
		if err != nil {
			t.Error("expected no error, got", err)
		}
		if cfg.Token != provider.DefaultConfig.Token {
			t.Error("token should have been the default token")
		}
		if cfg.ID != "overrideID" {
			t.Error("id should have been 'overrideID'")
		}
	})
	t.Run("get-default-token-with-overridden-token", func(t *testing.T) {
		provider := AlertProvider{DefaultConfig: Config{Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", ID: "12345678"}, Overrides: []*Override{{Group: "group", Config: Config{Token: "groupToken"}}}}
		cfg, err := provider.GetConfig("group", &alert.Alert{})
		if err != nil {
			t.Error("expected no error, got", err)
		}
		if cfg.Token != "groupToken" {
			t.Error("token should have been 'groupToken'")
		}
		if cfg.ID != provider.DefaultConfig.ID {
			t.Error("id should have been the default id")
		}
	})
	t.Run("get-default-token-with-overridden-token-and-alert-token-override", func(t *testing.T) {
		provider := AlertProvider{DefaultConfig: Config{Token: "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11", ID: "12345678"}, Overrides: []*Override{{Group: "group", Config: Config{Token: "groupToken"}}}}
		alert := &alert.Alert{ProviderOverride: map[string]any{"token": "alertToken"}}
		cfg, err := provider.GetConfig("group", alert)
		if err != nil {
			t.Error("expected no error, got", err)
		}
		if cfg.Token != "alertToken" {
			t.Error("token should have been 'alertToken'")
		}
		if cfg.ID != provider.DefaultConfig.ID {
			t.Error("id should have been the default id")
		}
		// Test ValidateOverrides as well, since it really just calls GetConfig
		if err = provider.ValidateOverrides("group", alert); err != nil {
			t.Errorf("unexpected error: %s", err)
		}
	})
}

func TestFormatErrors(t *testing.T) {
	scenarios := []struct {
		Name     string
		Errors   []string
		Expected string
	}{
		{Name: "multiple", Errors: []string{"first", "second"}, Expected: "first\nsecond"},
		{Name: "backticks", Errors: []string{"`a`", "```b\n```", "c`"}, Expected: "`a`\n```b\n```\nc`"},
		{Name: "at-limit", Errors: []string{strings.Repeat("a", 1498) + "ü"}, Expected: strings.Repeat("a", 1498) + "ü"},
		{Name: "cut-inside-2-byte-character", Errors: []string{strings.Repeat("a", 1499) + "ü"}, Expected: strings.Repeat("a", 1499) + "…"},
		{Name: "cut-inside-4-byte-character", Errors: []string{strings.Repeat("a", 1497) + "🔥"}, Expected: strings.Repeat("a", 1497) + "…"},
		{Name: "html", Errors: []string{`expected <b> & "c"`}, Expected: "expected &lt;b&gt; &amp; &#34;c&#34;"},
		{Name: "cut-with-html", Errors: []string{strings.Repeat("<", 2000)}, Expected: strings.Repeat("&lt;", 1500) + "…"},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			actual := formatErrors(scenario.Errors)
			if actual != scenario.Expected {
				t.Errorf("expected %q, got %q", scenario.Expected, actual)
			}
			if !utf8.ValidString(actual) {
				t.Errorf("expected valid UTF-8, got %q", actual)
			}
		})
	}
}

func TestFormatDescription(t *testing.T) {
	scenarios := []struct {
		Name        string
		Description string
		Expected    string
	}{
		{Name: "plain", Description: "description-1", Expected: "description-1"},
		{Name: "html", Description: `<b>a</b> & "c"`, Expected: "&lt;b&gt;a&lt;/b&gt; &amp; &#34;c&#34;"},
		{Name: "bold", Description: "is *down* now", Expected: "is <b>down</b> now"},
		{Name: "italic", Description: "is _down_ now", Expected: "is <i>down</i> now"},
		{Name: "code", Description: "run `a_b *c* <d>`", Expected: "run <code>a_b *c* &lt;d&gt;</code>"},
		{Name: "pre", Description: "run\n```\na `b`\nc_d_e\n```", Expected: "run\n<pre>a `b`\nc_d_e</pre>"},
		{Name: "link", Description: "see [the_run_book](https://example.org/a_b_c?d=1&e=2)", Expected: `see <a href="https://example.org/a_b_c?d=1&amp;e=2">the_run_book</a>`},
		{Name: "link-with-quote-in-url", Description: `[a](https://example.org/"b)`, Expected: `<a href="https://example.org/&#34;b">a</a>`},
		{Name: "several-entities", Description: "*a* _b_ [c](https://example.org/)", Expected: `<b>a</b> <i>b</i> <a href="https://example.org/">c</a>`},
		{Name: "escaped", Description: "a\\_b\\_c \\*d\\* \\`e\\` \\[f](g)", Expected: "a_b_c *d* `e` [f](g)"},
		{Name: "unclosed-entities", Description: "disk_usage 5 * 3 ` [a](b", Expected: "disk_usage 5 * 3 ` [a](b"},
		{Name: "brackets-without-link", Description: "[STATUS]: [NAME]", Expected: "[STATUS]: [NAME]"},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			if actual := formatDescription(scenario.Description); actual != scenario.Expected {
				t.Errorf("expected %q, got %q", scenario.Expected, actual)
			}
		})
	}
}
