package api

import (
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/security"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/gofiber/fiber/v2"
)

func TestConfigHandler_ServeHTTP(t *testing.T) {
	securityConfig := &security.Config{
		OIDC: &security.OIDCConfig{
			IssuerURL:       "https://sso.gatus.io/",
			RedirectURL:     "http://localhost:80/authorization-code/callback",
			Scopes:          []string{"openid"},
			AllowedSubjects: []string{"user1@example.com"},
		},
	}
	handler := ConfigHandler{securityConfig: securityConfig}
	// Create a fake router. We're doing this because I need the gate to be initialized.
	app := fiber.New()
	app.Get("/api/v1/config", handler.GetConfig)
	err := securityConfig.ApplySecurityMiddleware(app)
	if err != nil {
		t.Error("expected err to be nil, but was", err)
	}
	// Test the config handler
	request := httptest.NewRequest("GET", "/api/v1/config", http.NoBody)
	response, err := app.Test(request)
	if err != nil {
		t.Error("expected err to be nil, but was", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Error("expected code to be 200, but was", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Error("expected err to be nil, but was", err)
	}
	if string(body) != `{"announcements":[],"authenticated":false,"oidc":true}` {
		t.Error("expected body to be `{\"announcements\":[],\"authenticated\":false,\"oidc\":true}`, but was", string(body))
	}
}

func TestConfigHandler_ServeHTTPWithOIDCBearerToken(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal("failed to generate RSA key:", err)
	}
	oidcServer := &oidctest.Server{
		PublicKeys: []oidctest.PublicKey{
			{
				PublicKey: priv.Public(),
				KeyID:     "test-key",
				Algorithm: oidc.RS256,
			},
		},
	}
	srv := httptest.NewServer(oidcServer)
	defer srv.Close()
	oidcServer.SetIssuer(srv.URL)

	securityConfig := &security.Config{
		OIDC: &security.OIDCConfig{
			IssuerURL:       srv.URL,
			RedirectURL:     "http://localhost:80/authorization-code/callback",
			ClientID:        "gatus-client",
			ClientSecret:    "gatus-secret",
			Scopes:          []string{"openid"},
			AllowedSubjects: []string{"user1@example.com"},
		},
	}
	handler := ConfigHandler{securityConfig: securityConfig}
	app := fiber.New()
	app.Get("/api/v1/config", handler.GetConfig)
	if err := securityConfig.RegisterHandlers(app); err != nil {
		t.Fatal("expected err to be nil, but was", err)
	}
	if err := securityConfig.ApplySecurityMiddleware(app); err != nil {
		t.Fatal("expected err to be nil, but was", err)
	}

	claims := fmt.Sprintf(`{"iss":%q,"aud":"gatus-client","sub":"user1@example.com","exp":%d}`, srv.URL, time.Now().Add(time.Hour).Unix())
	token := oidctest.SignIDToken(priv, "test-key", oidc.RS256, claims)

	request := httptest.NewRequest("GET", "/api/v1/config", http.NoBody)
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := app.Test(request)
	if err != nil {
		t.Fatal("expected err to be nil, but was", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Errorf("expected code to be 200, but was %d", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal("expected err to be nil, but was", err)
	}
	if string(body) != `{"announcements":[],"authenticated":true,"oidc":true}` {
		t.Errorf("expected body to be `{\"announcements\":[],\"authenticated\":true,\"oidc\":true}`, but was %s", string(body))
	}
}
