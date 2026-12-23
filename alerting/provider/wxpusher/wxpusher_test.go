package wxpusher

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
)

func TestValidate(t *testing.T) {
	t.Parallel()
	valid := Config{SPT: "SPT_demo", Label: "网站-01"}
	group := Override{Group: "lab", Config: valid}
	for _, tc := range []struct {
		name   string
		cfg    Config
		groups []Override
	}{
		{"missing token", Config{}, nil},
		{"wrong credential", Config{SPT: "other"}, nil},
		{"empty suffix", Config{SPT: "SPT_"}, nil},
		{"trailing newline", Config{SPT: "SPT_demo\n"}, nil},
		{"long label", Config{SPT: valid.SPT, Label: strings.Repeat("a", 49)}, nil},
		{"token as label", Config{SPT: valid.SPT, Label: valid.SPT}, nil},
		{"missing group", valid, []Override{{Config: valid}}},
		{"duplicate group", valid, []Override{group, group}},
		{"missing group token", valid, []Override{{Group: "lab"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := AlertProvider{DefaultConfig: tc.cfg, Overrides: tc.groups}
			if err := provider.Validate(); err == nil || strings.Contains(err.Error(), "SPT_demo") {
				t.Fatal("expected a validation error without credentials")
			}
		})
	}
}

func TestOverrides(t *testing.T) {
	t.Parallel()
	defaults := Config{SPT: "SPT_default", Label: "网站-01"}
	a := &alert.Alert{FailureThreshold: 4}
	provider := AlertProvider{DefaultConfig: defaults, DefaultAlert: a, Overrides: []Override{
		{Group: "lab", Config: Config{SPT: "SPT_lab"}},
	}}
	if provider.Validate() != nil || provider.GetDefaultAlert() != a {
		t.Fatal("expected a valid configuration with default alert")
	}
	cfg, err := provider.GetConfig("lab", nil)
	if err != nil || cfg.SPT != "SPT_lab" || cfg.Label != defaults.Label {
		t.Fatal("expected group recipient and inherited label")
	}
	cfg, err = provider.GetConfig("other", a)
	if err != nil || *cfg != defaults {
		t.Fatal("unexpected mutation of defaults")
	}
	for _, override := range []map[string]any{
		{"label": ""}, {"label": 3}, {"label": "a\nb"}, {"spt": "SPT_lab"}, {"label": "ok", "url": "https://example.com"},
	} {
		if provider.ValidateOverrides("lab", &alert.Alert{ProviderOverride: override}) == nil {
			t.Fatal("invalid endpoint override accepted")
		}
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSend(t *testing.T) {
	// Client injection is process-wide. Never send test data to the service.
	defer client.InjectHTTPClient(nil)
	provider := AlertProvider{DefaultConfig: Config{SPT: "SPT_default"}, Overrides: []Override{
		{Group: "lab", Config: Config{SPT: "SPT_lab", Label: "demo"}},
	}}
	desc := "private description"
	ep := &endpoint.Endpoint{Name: "private name", Group: "lab", URL: "https://private.example"}
	result := &endpoint.Result{Body: []byte("private response"), Errors: []string{"private failure"}}
	const ok = `{"code":1000,"success":true,"data":[{"code":1000}]}`
	for _, tc := range []struct {
		name     string
		code     int
		body     string
		resolved bool
		wantOK   bool
	}{
		{"triggered", 200, ok, false, true},
		{"resolved", 200, ok, true, true},
		{"transport failure", 0, "", false, false},
		{"redirect", 307, ok, false, false},
		{"http failure", 500, "SPT_lab", false, false},
		{"malformed", 200, "SPT_lab", false, false},
		{"exactly at limit", 200, ok + strings.Repeat(" ", maxResponseSize-len(ok)), false, true},
		{"oversized", 200, ok + strings.Repeat(" ", maxResponseSize+1-len(ok)), false, false},
		{"top level failure", 200, `{"code":1001,"data":[{"code":1000}]}`, false, false},
		{"explicit failure", 200, `{"code":1000,"success":false,"data":[{"code":1000}]}`, false, false},
		{"missing recipient", 200, `{"code":1000}`, false, false},
		{"extra recipient", 200, `{"code":1000,"data":[{"code":1000},{"code":1000}]}`, false, false},
		{"recipient rejected", 200, `{"code":1000,"data":[{"code":1001,"status":"SPT_lab"}]}`, false, false},
		{"recipient failure flag", 200, `{"code":1000,"data":[{"code":1000,"success":false}]}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			httpClient := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				defer req.Body.Close()
				if req.Method != "POST" || req.URL.String() != "https://wxpusher.zjiecode.com/api/send/message/simple-push" || req.Header.Get("Content-Type") != "application/json" {
					t.Fatal("unexpected request")
				}
				want := "Gatus alert triggered [site-01]"
				if tc.resolved {
					want = "Gatus alert resolved [site-01]"
				}
				var body map[string]any
				if json.NewDecoder(req.Body).Decode(&body) != nil || !reflect.DeepEqual(body, map[string]any{
					"spt": "SPT_lab", "contentType": float64(1), "content": want,
				}) {
					t.Fatal("expected only the group token, fixed message, alert label and text type")
				}
				if tc.code == 0 {
					return nil, errors.New("SPT_lab")
				}
				return &http.Response{StatusCode: tc.code, Header: http.Header{"Location": {"https://example.org/"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			client.InjectHTTPClient(httpClient)
			a := &alert.Alert{Description: &desc, ProviderOverride: map[string]any{"label": "site-01"}}
			err := provider.Send(ep, a, result, tc.resolved)
			if calls != 1 || httpClient.CheckRedirect != nil {
				t.Fatal("unexpected retry, redirect or shared client mutation")
			}
			if (err == nil) != tc.wantOK || err != nil && strings.Contains(err.Error(), "SPT_lab") {
				t.Fatal("unexpected result or leaked credential")
			}
		})
	}
}

func TestConfigJSONOmitsRecipients(t *testing.T) {
	t.Parallel()
	provider := AlertProvider{
		DefaultConfig: Config{SPT: "SPT_default"},
		Overrides:     []Override{{Group: "lab", Config: Config{SPT: "SPT_lab"}}},
	}
	data, err := json.Marshal(provider)
	if err != nil || strings.Contains(string(data), "SPT_") {
		t.Fatal("serialized provider must omit default and group tokens")
	}
}

func TestSendDefaultRoute(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	provider := AlertProvider{DefaultConfig: Config{SPT: "SPT_default"}}
	for _, interrupted := range []bool{false, true} {
		calls := 0
		client.InjectHTTPClient(&http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			defer req.Body.Close()
			var body map[string]any
			if json.NewDecoder(req.Body).Decode(&body) != nil || !reflect.DeepEqual(body, map[string]any{
				"spt": "SPT_default", "contentType": float64(1), "content": "Gatus alert triggered",
			}) {
				t.Fatal("expected the default recipient and an unlabelled notification")
			}
			var r io.Reader = strings.NewReader(`{"code":1000,"data":[{"code":1000}]}`)
			if interrupted {
				// A complete JSON prefix does not establish that the response finished.
				r = io.MultiReader(r, iotest.ErrReader(io.ErrUnexpectedEOF))
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(r)}, nil
		})})
		err := provider.Send(&endpoint.Endpoint{}, &alert.Alert{}, nil, false)
		if calls != 1 || (err != nil) != interrupted {
			t.Fatalf("unexpected delivery result with interrupted=%t", interrupted)
		}
	}
}

func TestInvalidOverrideDoesNotSend(t *testing.T) {
	defer client.InjectHTTPClient(nil)
	client.InjectHTTPClient(&http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected request")
		return nil, nil
	})})
	provider := AlertProvider{DefaultConfig: Config{SPT: "SPT_default"}, Overrides: []Override{{Group: "lab"}}}
	if err := provider.Send(&endpoint.Endpoint{Group: "lab"}, nil, nil, false); err == nil {
		t.Fatal("missing group token must not fall back to default")
	}
}
