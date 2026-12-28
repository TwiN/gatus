package security

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

func TestOIDCConfig_ValidateAndSetDefaults(t *testing.T) {
	c := &OIDCConfig{
		IssuerURL:       "https://sso.gatus.io/",
		RedirectURL:     "http://localhost:80/authorization-code/callback",
		ClientID:        "client-id",
		ClientSecret:    "client-secret",
		Scopes:          []string{"openid"},
		AllowedSubjects: []string{"user1@example.com"},
		SessionTTL:      0, // Not set! ValidateAndSetDefaults should set it to DefaultOIDCSessionTTL
	}
	if !c.ValidateAndSetDefaults() {
		t.Error("OIDCConfig should be valid")
	}
	if c.SessionTTL != DefaultOIDCSessionTTL {
		t.Error("expected SessionTTL to be set to DefaultOIDCSessionTTL")
	}
}

func TestOIDCConfig_initialize(t *testing.T) {
	setRetryConfig := func(t *testing.T, maxAttempts int, delay time.Duration) {
		t.Helper()
		origMaxAttempts, origRetryDelay := oidcInitMaxAttempts, oidcInitRetryDelay
		oidcInitMaxAttempts = maxAttempts
		oidcInitRetryDelay = delay
		t.Cleanup(func() {
			oidcInitMaxAttempts = origMaxAttempts
			oidcInitRetryDelay = origRetryDelay
		})
	}

	newMockOIDCServer := func(t *testing.T, failCount int32) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var attempts atomic.Int32
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/.well-known/openid-configuration" {
				http.NotFound(w, r)
				return
			}
			if attempts.Add(1) <= failCount {
				http.Error(w, "provider starting up", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q}`,
				server.URL, server.URL+"/auth", server.URL+"/token", server.URL+"/jwks")
		}))
		t.Cleanup(server.Close)
		return server, &attempts
	}

	t.Run("succeeds on first attempt without delay", func(t *testing.T) {
		setRetryConfig(t, 3, 5*time.Second)
		server, attempts := newMockOIDCServer(t, 0)
		c := &OIDCConfig{
			IssuerURL:    server.URL,
			RedirectURL:  "http://localhost:80/authorization-code/callback",
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			Scopes:       []string{"openid"},
		}
		start := time.Now()
		if err := c.initialize(); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Errorf("expected immediate success without retry delay, took %s", elapsed)
		}
		if got := attempts.Load(); got != 1 {
			t.Errorf("expected 1 discovery request, got %d", got)
		}
		if c.verifier == nil {
			t.Error("expected verifier to be initialized")
		}
		if c.oauth2Config.Endpoint.AuthURL != server.URL+"/auth" {
			t.Errorf("expected AuthURL %q, got %q", server.URL+"/auth", c.oauth2Config.Endpoint.AuthURL)
		}
		if c.oauth2Config.Endpoint.TokenURL != server.URL+"/token" {
			t.Errorf("expected TokenURL %q, got %q", server.URL+"/token", c.oauth2Config.Endpoint.TokenURL)
		}
	})

	t.Run("retries transient failures and succeeds", func(t *testing.T) {
		setRetryConfig(t, 3, time.Millisecond)
		server, attempts := newMockOIDCServer(t, 2)
		c := &OIDCConfig{
			IssuerURL:    server.URL,
			RedirectURL:  "http://localhost:80/authorization-code/callback",
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			Scopes:       []string{"openid"},
		}
		if err := c.initialize(); err != nil {
			t.Fatalf("expected recovery after transient failures, got %v", err)
		}
		if got := attempts.Load(); got != 3 {
			t.Errorf("expected 3 discovery requests, got %d", got)
		}
		if c.verifier == nil {
			t.Error("expected verifier to be initialized")
		}
		if c.oauth2Config.Endpoint.AuthURL != server.URL+"/auth" {
			t.Errorf("expected AuthURL %q, got %q", server.URL+"/auth", c.oauth2Config.Endpoint.AuthURL)
		}
	})

	t.Run("fails after exhausting all attempts", func(t *testing.T) {
		setRetryConfig(t, 3, time.Millisecond)
		server, attempts := newMockOIDCServer(t, 10)
		c := &OIDCConfig{
			IssuerURL:    server.URL,
			RedirectURL:  "http://localhost:80/authorization-code/callback",
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			Scopes:       []string{"openid"},
		}
		err := c.initialize()
		if err == nil {
			t.Fatal("expected an error, got nil")
		}
		if !strings.Contains(err.Error(), "after 3 attempts") || !strings.Contains(err.Error(), "503") {
			t.Errorf("expected wrapped error mentioning 3 attempts and 503, got %v", err)
		}
		if got := attempts.Load(); got != 3 {
			t.Errorf("expected 3 discovery requests, got %d", got)
		}
		if c.verifier != nil {
			t.Error("expected verifier to remain nil on failure")
		}
	})

	t.Run("wraps underlying network error on persistent unavailability", func(t *testing.T) {
		setRetryConfig(t, 3, time.Millisecond)
		server := httptest.NewServer(http.NotFoundHandler())
		unreachableURL := server.URL
		server.Close()
		c := &OIDCConfig{
			IssuerURL:    unreachableURL,
			RedirectURL:  "http://localhost:80/authorization-code/callback",
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			Scopes:       []string{"openid"},
		}
		err := c.initialize()
		if err == nil {
			t.Fatal("expected an error, got nil")
		}
		if !strings.Contains(err.Error(), "after 3 attempts") {
			t.Errorf("expected error mentioning 3 attempts, got %v", err)
		}
		var urlErr *url.Error
		if !errors.As(err, &urlErr) {
			t.Errorf("expected error to wrap *url.Error, got %T (%v)", err, err)
		}
	})

	t.Run("fails immediately on invalid issuer URL without retrying", func(t *testing.T) {
		setRetryConfig(t, 3, 5*time.Second)
		invalidURLs := []string{"", "not-a-url", "://bad", "ftp://example.com", "https://", "https://:8080"}
		start := time.Now()
		for _, issuerURL := range invalidURLs {
			c := &OIDCConfig{IssuerURL: issuerURL}
			if err := c.initialize(); err == nil {
				t.Errorf("expected error for invalid issuer URL %q, got nil", issuerURL)
			}
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Errorf("expected immediate failures without retry delay, took %s", elapsed)
		}
	})
}

func TestOIDCConfig_callbackHandler(t *testing.T) {
	c := &OIDCConfig{
		IssuerURL:       "https://sso.gatus.io/",
		RedirectURL:     "http://localhost:80/authorization-code/callback",
		ClientID:        "client-id",
		ClientSecret:    "client-secret",
		Scopes:          []string{"openid"},
		AllowedSubjects: []string{"user1@example.com"},
	}
	if err := c.initialize(); err != nil {
		t.Fatal("expected no error, but got", err)
	}
	// Try with no state cookie
	request, _ := http.NewRequest("GET", "/authorization-code/callback", nil)
	responseRecorder := httptest.NewRecorder()
	c.callbackHandler(responseRecorder, request)
	if responseRecorder.Code != http.StatusBadRequest {
		t.Error("expected code to be 400, but was", responseRecorder.Code)
	}
	// Try with state cookie
	request, _ = http.NewRequest("GET", "/authorization-code/callback", nil)
	request.AddCookie(&http.Cookie{Name: cookieNameState, Value: "fake-state"})
	responseRecorder = httptest.NewRecorder()
	c.callbackHandler(responseRecorder, request)
	if responseRecorder.Code != http.StatusBadRequest {
		t.Error("expected code to be 400, but was", responseRecorder.Code)
	}
	// Try with state cookie and state query parameter
	request, _ = http.NewRequest("GET", "/authorization-code/callback?state=fake-state", nil)
	request.AddCookie(&http.Cookie{Name: cookieNameState, Value: "fake-state"})
	responseRecorder = httptest.NewRecorder()
	c.callbackHandler(responseRecorder, request)
	// Exchange should fail, so 500.
	if responseRecorder.Code != http.StatusInternalServerError {
		t.Error("expected code to be 500, but was", responseRecorder.Code)
	}
}

func TestOIDCConfig_setSessionCookie(t *testing.T) {
	c := &OIDCConfig{}
	responseRecorder := httptest.NewRecorder()
	c.setSessionCookie(responseRecorder, &oidc.IDToken{Subject: "test@example.com"})
	if len(responseRecorder.Result().Cookies()) == 0 {
		t.Error("expected cookie to be set")
	}
}

func TestOIDCConfig_setSessionCookieWithCustomTTL(t *testing.T) {
	customTTL := 30 * time.Minute
	c := &OIDCConfig{SessionTTL: customTTL}
	responseRecorder := httptest.NewRecorder()
	c.setSessionCookie(responseRecorder, &oidc.IDToken{Subject: "test@example.com"})
	cookies := responseRecorder.Result().Cookies()
	if len(cookies) == 0 {
		t.Error("expected cookie to be set")
	}
	sessionCookie := cookies[0]
	if sessionCookie.MaxAge != int(customTTL.Seconds()) {
		t.Errorf("expected cookie MaxAge to be %d, but was %d", int(customTTL.Seconds()), sessionCookie.MaxAge)
	}
}
