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
	provider := AlertProvider{DefaultConfig: Config{ID: "123", TopicID: "7"}}
	ep := &endpoint.Endpoint{Name: "api <prod>", Group: "a&b"}
	description := "[runbook](https://example.org/)"
	a := &alert.Alert{Description: &description, SuccessThreshold: 5, FailureThreshold: 3}
	result := &endpoint.Result{
		ConditionResults: []*endpoint.ConditionResult{{Condition: "[RESPONSE_TIME] < 500"}},
		Errors:           []string{"connection refused", "expected `<ok>` & retry"},
	}
	var got Body
	if err := json.Unmarshal(provider.buildRequestBody(&provider.DefaultConfig, ep, a, result, false), &got); err != nil {
		t.Fatal(err)
	}
	want := Body{
		ChatID: "123", TopicID: "7", ParseMode: "HTML",
		Text: "⛑ <b>Gatus</b> \nAn alert for <b>a&amp;b/api &lt;prod&gt;</b> has been triggered:\n" +
			"—\n    <i>healthcheck failed 3 time(s) in a row</i>\n—   \n" +
			"<b>Description</b> \n<a href=\"https://example.org/\">runbook</a>  \n" +
			"\n<b>Condition results</b>\n❌ - <code>[RESPONSE_TIME] &lt; 500</code>\n" +
			"<b>Errors</b>\n<pre>connection refused\nexpected `&lt;ok&gt;` &amp; retry\n</pre>\n",
	}
	if got != want {
		t.Errorf("expected %+v, got %+v", want, got)
	}
}

func TestFormatMessage(t *testing.T) {
	ep := &endpoint.Endpoint{Name: "api"}
	a := &alert.Alert{SuccessThreshold: 5, FailureThreshold: 3}
	const header = "⛑ <b>Gatus</b> \nAn alert for <b>api</b> has been "
	const resolved = header + "resolved:\n—\n    <i>healthcheck passing successfully 5 time(s) in a row</i>\n—  "
	for _, tc := range []struct {
		name     string
		resolved bool
		result   endpoint.Result
		want     string
	}{
		{
			name:   "errors without conditions",
			result: endpoint.Result{Errors: []string{"timeout"}},
			want:   header + "triggered:\n—\n    <i>healthcheck failed 3 time(s) in a row</i>\n—  \n<b>Errors</b>\n<pre>timeout\n</pre>\n",
		},
		{
			name:     "resolved ignores stale errors",
			resolved: true,
			result:   endpoint.Result{Errors: []string{"stale error"}},
			want:     resolved,
		},
		{
			name:     "resolved with conditions",
			resolved: true,
			result:   endpoint.Result{ConditionResults: []*endpoint.ConditionResult{{Condition: "[STATUS] == 200", Success: true}}},
			want:     resolved + "\n<b>Condition results</b>\n✅ - <code>[STATUS] == 200</code>\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatMessage(ep, a, &tc.result, tc.resolved); got != tc.want {
				t.Errorf("expected %q, got %q", tc.want, got)
			}
		})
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
		{Name: "identifier-before-italics", Description: "disk_usage is _high_", Expected: "disk_usage is <i>high</i>"},
		{Name: "identifier-in-italics", Description: "_节点_2_down_", Expected: "<i>节点_2_down</i>"},
		{Name: "code", Description: "run `a_b *c* <d>`", Expected: "run <code>a_b *c* &lt;d&gt;</code>"},
		{Name: "pre", Description: "run\n```\na `b`\nc_d_e\n```", Expected: "run\n<pre>a `b`\nc_d_e\n</pre>"},
		{Name: "link", Description: "see [the_run_book](https://example.org/a_b_c?d=1&e=2)", Expected: `see <a href="https://example.org/a_b_c?d=1&amp;e=2">the_run_book</a>`},
		{Name: "link-with-quote-in-url", Description: `[a](https://example.org/"b)`, Expected: `<a href="https://example.org/&#34;b">a</a>`},
		{Name: "several-entities", Description: "*a* _b_ [c](https://example.org/)", Expected: `<b>a</b> <i>b</i> <a href="https://example.org/">c</a>`},
		{Name: "escaped", Description: "a\\_b\\_c \\*d\\* \\`e\\` \\[f](g)", Expected: "a_b_c *d* `e` [f](g)"},
		{Name: "unclosed-entities", Description: "disk_usage 5 * 3 ` [a](b", Expected: "disk_usage 5 * 3 ` [a](b"},
		{Name: "empty-label", Description: "See [](https://example.org/runbook) now", Expected: "See (https://example.org/runbook) now"},
		{Name: "implicit-url", Description: "[https://example.org/a_b]", Expected: `<a href="https://example.org/a_b">https://example.org/a_b</a>`},
		{Name: "implicit-mention", Description: "[tg://user?id=123456789]", Expected: `<a href="tg://user?id=123456789">tg://user?id=123456789</a>`},
		{Name: "bracketed-labels", Description: "[ALERT_TRIGGERED_OR_RESOLVED]: [ENDPOINT_NAME]", Expected: `<a href="ALERT_TRIGGERED_OR_RESOLVED">ALERT_TRIGGERED_OR_RESOLVED</a>: <a href="ENDPOINT_NAME">ENDPOINT_NAME</a>`},
		{Name: "label-before-link", Description: "[DB_PRIMARY] see [runbook](https://example.org/db_runbook)", Expected: `<a href="DB_PRIMARY">DB_PRIMARY</a> see <a href="https://example.org/db_runbook">runbook</a>`},
		{Name: "pre-language", Description: "```go\r\nif a < b {}\r\n```", Expected: "<pre><code class=\"language-go\">if a &lt; b {}\r\n</code></pre>"},
		{Name: "pre-blank-lines", Description: "```\n\nfirst\n\n```", Expected: "<pre>\nfirst\n\n</pre>"},
		{Name: "pre-lfcr", Description: "```\n\rfirst\n```", Expected: "<pre>first\n</pre>"},
		{Name: "unmatched-underscore", Description: "disk_usage is *high*, see [runbook](https://example.org/)", Expected: `disk_usage is <b>high</b>, see <a href="https://example.org/">runbook</a>`},
		{Name: "underscore-in-url", Description: "disk_usage [runbook](https://example.org/a_b)", Expected: `disk_usage <a href="https://example.org/a_b">runbook</a>`},
		{Name: "asterisk-in-code", Description: "*warn `a*b`", Expected: "*warn <code>a*b</code>"},
		{Name: "bold-condition", Description: "*[STATUS] == 200*", Expected: "<b>[STATUS] == 200</b>"},
		{Name: "unclosed-bracket-before-link", Description: "[broken [guide](https://example.org/)", Expected: `[broken <a href="https://example.org/">guide</a>`},
		{Name: "malformed-after-entity", Description: "<b> *check* unclosed _", Expected: "&lt;b&gt; <b>check</b> unclosed _"},
		{Name: "unclosed-fence", Description: "```go\n*check*", Expected: "```go\n<b>check</b>"},
		{Name: "incomplete-link", Description: "[broken](https://example.org", Expected: "[broken](https://example.org"},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			if actual := formatDescription(scenario.Description); actual != scenario.Expected {
				t.Errorf("expected %q, got %q", scenario.Expected, actual)
			}
		})
	}
}
