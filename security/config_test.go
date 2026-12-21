package security

import (
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/gofiber/fiber/v2"
	"golang.org/x/oauth2"
)

func TestConfig_ValidateAndSetDefaults(t *testing.T) {
	validBasicConfig := &BasicConfig{
		Username:                        "test",
		PasswordBcryptHashBase64Encoded: "somevalue",
	}
	validOIDCConfig := &OIDCConfig{
		IssuerURL:    "testurl",
		RedirectURL:  "testredirecturl/authorization-code/callback",
		ClientID:     "testid",
		ClientSecret: "testsecret",
		Scopes:       []string{"testscope"},
	}

	type Scenario struct {
		Name        string
		Config      *Config
		ExpectValid bool
	}
	scenarios := []Scenario{
		{
			Name: "empty",
			Config: &Config{
				Basic: nil,
				OIDC:  nil,
			},
			ExpectValid: true,
		},
		{
			Name: "empty-basic",
			Config: &Config{
				Basic: &BasicConfig{},
				OIDC:  nil,
			},
			ExpectValid: false,
		},
		{
			Name: "empty-oidc",
			Config: &Config{
				Basic: nil,
				OIDC:  &OIDCConfig{},
			},
			ExpectValid: false,
		},
		{
			Name: "valid-basic-only",
			Config: &Config{
				Basic: validBasicConfig,
				OIDC:  nil,
			},
			ExpectValid: true,
		},
		{
			Name: "valid-oidc-only",
			Config: &Config{
				Basic: nil,
				OIDC:  validOIDCConfig,
			},
			ExpectValid: true,
		},
		{
			Name: "valid-basic-and-oidc",
			Config: &Config{
				Basic: validBasicConfig,
				OIDC:  validOIDCConfig,
			},
			ExpectValid: true,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			isValid := scenario.Config.ValidateAndSetDefaults()
			if isValid && !scenario.ExpectValid {
				t.Errorf("scenario %s: expected config to be invalid", scenario.Name)
			} else if !isValid && scenario.ExpectValid {
				t.Errorf("scenario %s: expected config to be valid", scenario.Name)
			}
		})
	}
}

func TestConfig_ApplySecurityMiddleware(t *testing.T) {
	///////////
	// BASIC //
	///////////
	t.Run("basic", func(t *testing.T) {
		// Bcrypt
		c := &Config{Basic: &BasicConfig{
			Username:                        "john.doe",
			PasswordBcryptHashBase64Encoded: "JDJhJDA4JDFoRnpPY1hnaFl1OC9ISlFsa21VS09wOGlPU1ZOTDlHZG1qeTFvb3dIckRBUnlHUmNIRWlT",
		}}
		app := fiber.New()
		if err := c.ApplySecurityMiddleware(app); err != nil {
			t.Error("expected no error, got", err)
		}
		app.Get("/test", func(c *fiber.Ctx) error {
			return c.SendStatus(200)
		})
		// Try to access the route without basic auth
		request := httptest.NewRequest("GET", "/test", http.NoBody)
		response, err := app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 401 {
			t.Error("expected code to be 401, but was", response.StatusCode)
		}
		// Try again, but with basic auth
		request = httptest.NewRequest("GET", "/test", http.NoBody)
		request.SetBasicAuth("john.doe", "hunter2")
		response, err = app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 200 {
			t.Error("expected code to be 200, but was", response.StatusCode)
		}
	})
	//////////
	// OIDC //
	//////////
	t.Run("oidc", func(t *testing.T) {
		c := &Config{OIDC: &OIDCConfig{
			IssuerURL:       "https://sso.gatus.io/",
			RedirectURL:     "http://localhost:80/authorization-code/callback",
			Scopes:          []string{"openid"},
			AllowedSubjects: []string{"user1@example.com"},
			SessionTTL:      DefaultOIDCSessionTTL,
			oauth2Config:    oauth2.Config{},
			verifier:        nil,
		}}
		app := fiber.New()
		if err := c.ApplySecurityMiddleware(app); err != nil {
			t.Error("expected no error, got", err)
		}
		app.Get("/test", func(c *fiber.Ctx) error {
			return c.SendStatus(200)
		})
		// Try without any session cookie
		request := httptest.NewRequest("GET", "/test", http.NoBody)
		response, err := app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 401 {
			t.Error("expected code to be 401, but was", response.StatusCode)
		}
		// Try with a session cookie
		request = httptest.NewRequest("GET", "/test", http.NoBody)
		request.AddCookie(&http.Cookie{Name: "session", Value: "123"})
		response, err = app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 401 {
			t.Error("expected code to be 401, but was", response.StatusCode)
		}
	})
	t.Run("oidc-bearer-token", func(t *testing.T) {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal("failed to generate RSA key:", err)
		}
		var jwksRequests atomic.Int32
		oidcServer := &oidctest.Server{
			PublicKeys: []oidctest.PublicKey{
				{
					PublicKey: priv.Public(),
					KeyID:     "test-key",
					Algorithm: oidc.RS256,
				},
			},
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/jwks" {
				jwksRequests.Add(1)
			}
			oidcServer.ServeHTTP(w, r)
		}))
		defer srv.Close()
		oidcServer.SetIssuer(srv.URL)

		c := &Config{OIDC: &OIDCConfig{
			IssuerURL:       srv.URL,
			RedirectURL:     "http://localhost:80/authorization-code/callback",
			ClientID:        "gatus-client",
			ClientSecret:    "gatus-secret",
			Scopes:          []string{"openid"},
			AllowedSubjects: []string{"service-account@example.com"},
			SessionTTL:      DefaultOIDCSessionTTL,
		}}
		app := fiber.New()
		if err := c.RegisterHandlers(app); err != nil {
			t.Fatal("expected no error from RegisterHandlers, got", err)
		}
		protected := app.Group("/api")
		if err := c.ApplySecurityMiddleware(protected); err != nil {
			t.Fatal("expected no error from ApplySecurityMiddleware, got", err)
		}
		protected.Get("/test", func(ctx *fiber.Ctx) error {
			return ctx.SendStatus(200)
		})

		signToken := func(sub, aud string, exp time.Time) string {
			claims := fmt.Sprintf(`{"iss":%q,"aud":%q,"sub":%q,"exp":%d}`, srv.URL, aud, sub, exp.Unix())
			return oidctest.SignIDToken(priv, "test-key", oidc.RS256, claims)
		}

		// Valid bearer token
		validToken := signToken("service-account@example.com", "gatus-client", time.Now().Add(time.Hour))
		request := httptest.NewRequest("GET", "/api/test", http.NoBody)
		request.Header.Set("Authorization", "Bearer "+validToken)
		response, err := app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 200 {
			t.Errorf("expected status 200, got %d", response.StatusCode)
		}
		// Second request with same token should hit cache without calling JWKS again
		jwksCountAfterFirst := jwksRequests.Load()
		request = httptest.NewRequest("GET", "/api/test", http.NoBody)
		request.Header.Set("Authorization", "bearer "+validToken)
		request.AddCookie(&http.Cookie{Name: cookieNameSession, Value: "stale-session"})
		response, err = app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 200 {
			t.Errorf("expected status 200 with cached bearer token, got %d", response.StatusCode)
		}
		if jwksRequests.Load() != jwksCountAfterFirst {
			t.Errorf("expected cached token not to re-query JWKS")
		}

		// Disallowed subject
		disallowedToken := signToken("other@example.com", "gatus-client", time.Now().Add(time.Hour))
		request = httptest.NewRequest("GET", "/api/test", http.NoBody)
		request.Header.Set("Authorization", "Bearer "+disallowedToken)
		response, err = app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 401 {
			t.Errorf("expected status 401 for disallowed subject, got %d", response.StatusCode)
		}

		// Wrong audience
		wrongAudToken := signToken("service-account@example.com", "other-client", time.Now().Add(time.Hour))
		request = httptest.NewRequest("GET", "/api/test", http.NoBody)
		request.Header.Set("Authorization", "Bearer "+wrongAudToken)
		response, err = app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 401 {
			t.Errorf("expected status 401 for wrong audience, got %d", response.StatusCode)
		}

		// Expired token
		expiredToken := signToken("service-account@example.com", "gatus-client", time.Now().Add(-time.Minute))
		request = httptest.NewRequest("GET", "/api/test", http.NoBody)
		request.Header.Set("Authorization", "Bearer "+expiredToken)
		response, err = app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 401 {
			t.Errorf("expected status 401 for expired token, got %d", response.StatusCode)
		}

		// Malformed token
		request = httptest.NewRequest("GET", "/api/test", http.NoBody)
		request.Header.Set("Authorization", "Bearer not-a-jwt")
		response, err = app.Test(request)
		if err != nil {
			t.Fatal("expected no error, got", err)
		}
		if response.StatusCode != 401 {
			t.Errorf("expected status 401 for malformed token, got %d", response.StatusCode)
		}
	})
}

func TestConfig_RegisterHandlers(t *testing.T) {
	c := &Config{}
	app := fiber.New()
	c.RegisterHandlers(app)
	// Try to access the OIDC handler. This should fail, because the security config doesn't have OIDC
	request := httptest.NewRequest("GET", "/oidc/login", http.NoBody)
	response, err := app.Test(request)
	if err != nil {
		t.Fatal("expected no error, got", err)
	}
	if response.StatusCode != 404 {
		t.Error("expected code to be 404, but was", response.StatusCode)
	}
	// Set an empty OIDC config. This should fail, because the IssuerURL is required.
	c.OIDC = &OIDCConfig{}
	if err := c.RegisterHandlers(app); err == nil {
		t.Fatal("expected an error, but got none")
	}
	// Set the OIDC config and try again
	c.OIDC = &OIDCConfig{
		IssuerURL:       "https://sso.gatus.io/",
		RedirectURL:     "http://localhost:80/authorization-code/callback",
		Scopes:          []string{"openid"},
		AllowedSubjects: []string{"user1@example.com"},
	}
	if err := c.RegisterHandlers(app); err != nil {
		t.Fatal("expected no error, but got", err)
	}
	request = httptest.NewRequest("GET", "/oidc/login", http.NoBody)
	response, err = app.Test(request)
	if err != nil {
		t.Fatal("expected no error, got", err)
	}
	if response.StatusCode != 302 {
		t.Error("expected code to be 302, but was", response.StatusCode)
	}
}
