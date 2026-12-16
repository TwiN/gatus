package api

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/config/endpoint/ui"
	"github.com/TwiN/gatus/v5/storage/store"
	"github.com/TwiN/gatus/v5/test"
	"github.com/TwiN/gatus/v5/watchdog"
)

func TestCertificateExpirationBadge(t *testing.T) {
	defer store.Get().Clear()
	ep := &endpoint.Endpoint{Name: "certificate"}
	now := time.Now()
	if err := store.Get().InsertEndpointResult(ep, &endpoint.Result{Timestamp: now.Add(-72 * time.Hour), CertificateExpiration: 60 * 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	router := New(&config.Config{}).Router()
	path := "/api/v1/endpoints/" + ep.Key() + "/certificate-expiration/badge.svg"
	for _, tc := range []struct {
		age      time.Duration
		validity time.Duration
		value    string
	}{
		{48 * time.Hour, 8*24*time.Hour + 12*time.Hour, "6d"},
		{12 * time.Hour, time.Hour, "expired"},
		{time.Hour, 90 * time.Minute, "<1h"},
		{0, 0, "unknown"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			if err := store.Get().InsertEndpointResult(ep, &endpoint.Result{Timestamp: now.Add(-tc.age), CertificateExpiration: tc.validity}); err != nil {
				t.Fatal(err)
			}
			response, err := router.Test(httptest.NewRequest(http.MethodGet, path, nil))
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "image/svg+xml" {
				t.Fatalf("expected SVG, got HTTP %d and Content-Type %q", response.StatusCode, response.Header.Get("Content-Type"))
			}
			if response.Header.Get("Cache-Control") != "no-cache, no-store, must-revalidate" || response.Header.Get("Expires") != "0" {
				t.Errorf("unexpected cache headers: %v", response.Header)
			}
			var svg struct {
				XMLName xml.Name `xml:"http://www.w3.org/2000/svg svg"`
				Text    []string `xml:"g>text"`
			}
			if err := xml.NewDecoder(response.Body).Decode(&svg); err != nil {
				t.Fatal(err)
			}
			if len(svg.Text) != 4 || strings.TrimSpace(svg.Text[1]) != "certificate" || strings.TrimSpace(svg.Text[3]) != tc.value {
				t.Errorf("unexpected badge text: %q", svg.Text)
			}
		})
	}
}

func TestCertificateExpirationBadgeAfterSlowCheck(t *testing.T) {
	defer store.Get().Clear()
	const headerDelay = 100 * time.Millisecond
	const bodyDelay = 3 * time.Second
	router := New(&config.Config{}).Router()
	router.Server().NoDefaultDate = true // Keep the process-wide Date ticker out of synctest.
	for _, tc := range []struct {
		name       string
		validity   time.Duration
		badgeDelay time.Duration
		value      string
		color      string
	}{
		{"expires after check", 32 * time.Second, 30 * time.Second, "expired", badgeColorHexVeryBad},
		{"under seven days", 7*24*time.Hour + 2*time.Second, 0, "6d", badgeColorHexVeryBad},
		{"expires at completion", bodyDelay, 0, "expired", badgeColorHexVeryBad},
		{"no certificate", 0, 0, "unknown", badgeColorHexUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ep := &endpoint.Endpoint{
					Name:       tc.name,
					URL:        "https://example.org/health",
					Conditions: []endpoint.Condition{"[BODY] == ok"},
					UIConfig:   ui.GetDefaultConfig(),
				}
				if tc.validity == 0 {
					ep.URL = "http://example.org/health"
				} else {
					ep.Conditions = append(ep.Conditions, "[CERTIFICATE_EXPIRATION] > 1s")
				}
				client.InjectHTTPClient(&http.Client{Transport: test.MockRoundTripper(func(*http.Request) *http.Response {
					time.Sleep(headerDelay)
					response := &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(&delayedBadgeBody{Reader: strings.NewReader("ok"), delay: bodyDelay}),
					}
					if tc.validity != 0 {
						response.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{NotAfter: time.Now().Add(tc.validity)}}}
					}
					return response
				})})
				defer client.InjectHTTPClient(nil)

				start := time.Now()
				result := ep.EvaluateHealth()
				if !result.Success {
					t.Fatalf("check failed: errors %v, conditions %+v", result.Errors, result.ConditionResults)
				}
				if result.Duration != headerDelay || !result.Timestamp.Equal(start.Add(headerDelay+bodyDelay)) {
					t.Errorf("expected %v response time and %v check time, got %v and %v", headerDelay, headerDelay+bodyDelay, result.Duration, result.Timestamp.Sub(start))
				}
				if err := store.Get().InsertEndpointResult(ep, result); err != nil {
					t.Fatal(err)
				}

				time.Sleep(tc.badgeDelay)
				path := "/api/v1/endpoints/" + ep.Key() + "/certificate-expiration/badge.svg"
				response, err := router.Test(httptest.NewRequest(http.MethodGet, path, nil))
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				if response.StatusCode != http.StatusOK {
					t.Fatalf("expected HTTP 200, got %d", response.StatusCode)
				}
				var svg struct {
					Text  []string `xml:"g>text"`
					Paths []struct {
						Fill string `xml:"fill,attr"`
					} `xml:"g>path"`
				}
				if err := xml.NewDecoder(response.Body).Decode(&svg); err != nil {
					t.Fatal(err)
				}
				if len(svg.Text) != 4 || strings.TrimSpace(svg.Text[3]) != tc.value {
					t.Errorf("expected badge value %q, got text %q", tc.value, svg.Text)
				}
				if len(svg.Paths) != 3 || svg.Paths[1].Fill != tc.color {
					t.Errorf("expected badge color %q, got paths %+v", tc.color, svg.Paths)
				}
			})
		})
	}
}

type delayedBadgeBody struct {
	io.Reader
	delay time.Duration
}

func (b *delayedBadgeBody) Read(p []byte) (int, error) {
	time.Sleep(b.delay)
	b.delay = 0
	return b.Reader.Read(p)
}

func TestCertificateExpirationBadgeValue(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		until time.Duration
		value string
		color string
	}{
		{"unavailable", 0, "unknown", badgeColorHexUnknown},
		{"expired", -time.Hour, "expired", badgeColorHexVeryBad},
		{"under an hour", 59 * time.Minute, "<1h", badgeColorHexVeryBad},
		{"one hour", time.Hour, "1h", badgeColorHexVeryBad},
		{"hours", 36 * time.Hour, "36h", badgeColorHexVeryBad},
		{"two days", 2 * day, "2d", badgeColorHexVeryBad},
		{"under seven days", 7*day - time.Second, "6d", badgeColorHexVeryBad},
		{"seven days", 7 * day, "7d", badgeColorHexPassable},
		{"thirty days", 30 * day, "30d", badgeColorHexPassable},
		{"over thirty days", 30*day + time.Second, "30d", badgeColorHexAwesome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &endpoint.Result{Timestamp: now, CertificateExpiration: tc.until}
			if value, color := certificateExpirationBadgeValue(result, now); value != tc.value || color != tc.color {
				t.Errorf("expected %q (%s), got %q (%s)", tc.value, tc.color, value, color)
			}
		})
	}
	t.Run("missing check timestamp", func(t *testing.T) {
		result := &endpoint.Result{CertificateExpiration: 60 * day}
		if value, color := certificateExpirationBadgeValue(result, now); value != "unknown" || color != badgeColorHexUnknown {
			t.Errorf("expected unknown (%s), got %q (%s)", badgeColorHexUnknown, value, color)
		}
	})
}

func TestBadge(t *testing.T) {
	defer store.Get().Clear()
	defer cache.Clear()
	cfg := &config.Config{
		Metrics: true,
		Endpoints: []*endpoint.Endpoint{
			{
				Name:  "frontend",
				Group: "core",
			},
			{
				Name:  "backend",
				Group: "core",
			},
		},
	}

	cfg.Endpoints[0].UIConfig = ui.GetDefaultConfig()
	cfg.Endpoints[1].UIConfig = ui.GetDefaultConfig()

	watchdog.UpdateEndpointStatus(cfg.Endpoints[0], &endpoint.Result{Success: true, Connected: true, Duration: time.Millisecond, Timestamp: time.Now()})
	watchdog.UpdateEndpointStatus(cfg.Endpoints[1], &endpoint.Result{Success: false, Connected: false, Duration: time.Second, Timestamp: time.Now()})
	api := New(cfg)
	router := api.Router()
	type Scenario struct {
		Name         string
		Path         string
		ExpectedCode int
		Gzip         bool
	}
	scenarios := []Scenario{
		{
			Name:         "badge-certificate-expiration-for-invalid-key",
			Path:         "/api/v1/endpoints/invalid_key/certificate-expiration/badge.svg",
			ExpectedCode: http.StatusNotFound,
		},
		{
			Name:         "badge-uptime-1h",
			Path:         "/api/v1/endpoints/core_frontend/uptimes/1h/badge.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-uptime-24h",
			Path:         "/api/v1/endpoints/core_backend/uptimes/24h/badge.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-uptime-7d",
			Path:         "/api/v1/endpoints/core_frontend/uptimes/7d/badge.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-uptime-with-invalid-duration",
			Path:         "/api/v1/endpoints/core_backend/uptimes/3d/badge.svg",
			ExpectedCode: http.StatusBadRequest,
		},
		{
			Name:         "badge-uptime-for-invalid-key",
			Path:         "/api/v1/endpoints/invalid_key/uptimes/7d/badge.svg",
			ExpectedCode: http.StatusNotFound,
		},
		{
			Name:         "badge-response-time-1h",
			Path:         "/api/v1/endpoints/core_frontend/response-times/1h/badge.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-response-time-24h",
			Path:         "/api/v1/endpoints/core_backend/response-times/24h/badge.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-response-time-7d",
			Path:         "/api/v1/endpoints/core_frontend/response-times/7d/badge.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-response-time-with-invalid-duration",
			Path:         "/api/v1/endpoints/core_backend/response-times/3d/badge.svg",
			ExpectedCode: http.StatusBadRequest,
		},
		{
			Name:         "badge-response-time-for-invalid-key",
			Path:         "/api/v1/endpoints/invalid_key/response-times/7d/badge.svg",
			ExpectedCode: http.StatusNotFound,
		},
		{
			Name:         "badge-health-up",
			Path:         "/api/v1/endpoints/core_frontend/health/badge.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-health-down",
			Path:         "/api/v1/endpoints/core_backend/health/badge.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-health-for-invalid-key",
			Path:         "/api/v1/endpoints/invalid_key/health/badge.svg",
			ExpectedCode: http.StatusNotFound,
		},
		{
			Name:         "badge-shields-health-up",
			Path:         "/api/v1/endpoints/core_frontend/health/badge.shields",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-shields-health-down",
			Path:         "/api/v1/endpoints/core_backend/health/badge.shields",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "badge-shields-health-for-invalid-key",
			Path:         "/api/v1/endpoints/invalid_key/health/badge.shields",
			ExpectedCode: http.StatusNotFound,
		},
		{
			Name:         "chart-response-time-24h",
			Path:         "/api/v1/endpoints/core_backend/response-times/24h/chart.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "chart-response-time-7d",
			Path:         "/api/v1/endpoints/core_frontend/response-times/7d/chart.svg",
			ExpectedCode: http.StatusOK,
		},
		{
			Name:         "chart-response-time-with-invalid-duration",
			Path:         "/api/v1/endpoints/core_backend/response-times/3d/chart.svg",
			ExpectedCode: http.StatusBadRequest,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			request := httptest.NewRequest("GET", scenario.Path, http.NoBody)
			if scenario.Gzip {
				request.Header.Set("Accept-Encoding", "gzip")
			}
			response, err := router.Test(request)
			if err != nil {
				return
			}
			if response.StatusCode != scenario.ExpectedCode {
				t.Errorf("%s %s should have returned %d, but returned %d instead", request.Method, request.URL, scenario.ExpectedCode, response.StatusCode)
			}
		})
	}
}

func TestGetBadgeColorFromUptime(t *testing.T) {
	scenarios := []struct {
		Uptime        float64
		ExpectedColor string
	}{
		{
			Uptime:        1,
			ExpectedColor: badgeColorHexAwesome,
		},
		{
			Uptime:        0.99,
			ExpectedColor: badgeColorHexAwesome,
		},
		{
			Uptime:        0.97,
			ExpectedColor: badgeColorHexGreat,
		},
		{
			Uptime:        0.95,
			ExpectedColor: badgeColorHexGreat,
		},
		{
			Uptime:        0.93,
			ExpectedColor: badgeColorHexGood,
		},
		{
			Uptime:        0.9,
			ExpectedColor: badgeColorHexGood,
		},
		{
			Uptime:        0.85,
			ExpectedColor: badgeColorHexPassable,
		},
		{
			Uptime:        0.7,
			ExpectedColor: badgeColorHexBad,
		},
		{
			Uptime:        0.65,
			ExpectedColor: badgeColorHexBad,
		},
		{
			Uptime:        0.6,
			ExpectedColor: badgeColorHexVeryBad,
		},
	}
	for _, scenario := range scenarios {
		t.Run("uptime-"+strconv.Itoa(int(scenario.Uptime*100)), func(t *testing.T) {
			if getBadgeColorFromUptime(scenario.Uptime) != scenario.ExpectedColor {
				t.Errorf("expected %s from %f, got %v", scenario.ExpectedColor, scenario.Uptime, getBadgeColorFromUptime(scenario.Uptime))
			}
		})
	}
}

func TestGetBadgeColorFromResponseTime(t *testing.T) {
	defer store.Get().Clear()
	defer cache.Clear()

	var (
		firstCondition  = endpoint.Condition("[STATUS] == 200")
		secondCondition = endpoint.Condition("[RESPONSE_TIME] < 500")
		thirdCondition  = endpoint.Condition("[CERTIFICATE_EXPIRATION] < 72h")
	)

	firstTestEndpoint := endpoint.Endpoint{
		Name:                    "a",
		URL:                     "https://example.org/what/ever",
		Method:                  "GET",
		Body:                    "body",
		Interval:                30 * time.Second,
		Conditions:              []endpoint.Condition{firstCondition, secondCondition, thirdCondition},
		Alerts:                  nil,
		NumberOfFailuresInARow:  0,
		NumberOfSuccessesInARow: 0,
		UIConfig:                ui.GetDefaultConfig(),
	}
	secondTestEndpoint := endpoint.Endpoint{
		Name:                    "b",
		URL:                     "https://example.org/what/ever",
		Method:                  "GET",
		Body:                    "body",
		Interval:                30 * time.Second,
		Conditions:              []endpoint.Condition{firstCondition, secondCondition, thirdCondition},
		Alerts:                  nil,
		NumberOfFailuresInARow:  0,
		NumberOfSuccessesInARow: 0,
		UIConfig: &ui.Config{
			Badge: &ui.Badge{
				ResponseTime: &ui.ResponseTime{
					Thresholds: []int{100, 500, 1000, 2000, 3000},
				},
			},
		},
	}
	cfg := &config.Config{
		Metrics:   true,
		Endpoints: []*endpoint.Endpoint{&firstTestEndpoint, &secondTestEndpoint},
	}

	testSuccessfulResult := endpoint.Result{
		Hostname:              "example.org",
		IP:                    "127.0.0.1",
		HTTPStatus:            200,
		Errors:                nil,
		Connected:             true,
		Success:               true,
		Timestamp:             time.Now(),
		Duration:              150 * time.Millisecond,
		CertificateExpiration: 10 * time.Hour,
		ConditionResults: []*endpoint.ConditionResult{
			{
				Condition: "[STATUS] == 200",
				Success:   true,
			},
			{
				Condition: "[RESPONSE_TIME] < 500",
				Success:   true,
			},
			{
				Condition: "[CERTIFICATE_EXPIRATION] < 72h",
				Success:   true,
			},
		},
	}

	store.Get().InsertEndpointResult(&firstTestEndpoint, &testSuccessfulResult)
	store.Get().InsertEndpointResult(&secondTestEndpoint, &testSuccessfulResult)

	scenarios := []struct {
		Key           string
		ResponseTime  int
		ExpectedColor string
	}{
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  10,
			ExpectedColor: badgeColorHexAwesome,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  50,
			ExpectedColor: badgeColorHexAwesome,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  75,
			ExpectedColor: badgeColorHexGreat,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  150,
			ExpectedColor: badgeColorHexGreat,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  201,
			ExpectedColor: badgeColorHexGood,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  300,
			ExpectedColor: badgeColorHexGood,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  301,
			ExpectedColor: badgeColorHexPassable,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  450,
			ExpectedColor: badgeColorHexPassable,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  700,
			ExpectedColor: badgeColorHexBad,
		},
		{
			Key:           firstTestEndpoint.Key(),
			ResponseTime:  1500,
			ExpectedColor: badgeColorHexVeryBad,
		},
		{
			Key:           secondTestEndpoint.Key(),
			ResponseTime:  50,
			ExpectedColor: badgeColorHexAwesome,
		},
		{
			Key:           secondTestEndpoint.Key(),
			ResponseTime:  1500,
			ExpectedColor: badgeColorHexPassable,
		},
		{
			Key:           secondTestEndpoint.Key(),
			ResponseTime:  2222,
			ExpectedColor: badgeColorHexBad,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Key+"-response-time-"+strconv.Itoa(scenario.ResponseTime), func(t *testing.T) {
			if getBadgeColorFromResponseTime(scenario.ResponseTime, scenario.Key, cfg) != scenario.ExpectedColor {
				t.Errorf("expected %s from %d, got %v", scenario.ExpectedColor, scenario.ResponseTime, getBadgeColorFromResponseTime(scenario.ResponseTime, scenario.Key, cfg))
			}
		})
	}
}

func TestGetBadgeColorFromHealth(t *testing.T) {
	scenarios := []struct {
		HealthStatus  string
		ExpectedColor string
	}{
		{
			HealthStatus:  HealthStatusUp,
			ExpectedColor: badgeColorHexAwesome,
		},
		{
			HealthStatus:  HealthStatusDown,
			ExpectedColor: badgeColorHexVeryBad,
		},
		{
			HealthStatus:  HealthStatusUnknown,
			ExpectedColor: badgeColorHexPassable,
		},
	}
	for _, scenario := range scenarios {
		t.Run("health-"+scenario.HealthStatus, func(t *testing.T) {
			if getBadgeColorFromHealth(scenario.HealthStatus) != scenario.ExpectedColor {
				t.Errorf("expected %s from %s, got %v", scenario.ExpectedColor, scenario.HealthStatus, getBadgeColorFromHealth(scenario.HealthStatus))
			}
		})
	}
}
