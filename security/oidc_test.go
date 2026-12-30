package security

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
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

func TestOIDCConfig_callbackHandler(t *testing.T) {
	const (
		callbackPath = "/authorization-code/callback"
		clientID     = "client-id"
		subject      = "user-123"
		employeeID   = "employee-12345"
		state        = "test-state"
		nonce        = "test-nonce"
		code         = "test-code"
		accessDenied = "/?error=access_denied"
	)
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: privateKey}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	provider := httptest.NewServer(mux)
	t.Cleanup(provider.Close)
	now := time.Now()
	idToken, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer:   provider.URL,
		Subject:  subject,
		Audience: jwt.Audience{clientID},
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(time.Hour)),
	}).Claims(map[string]any{"nonce": nonce, "employee_id": employeeID}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                provider.URL,
			"authorization_endpoint":                provider.URL + "/authorize",
			"token_endpoint":                        provider.URL + "/token",
			"jwks_uri":                              provider.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{string(jose.EdDSA)},
		}); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(jose.JSONWebKeySet{
			Keys: []jose.JSONWebKey{{Key: publicKey, Algorithm: string(jose.EdDSA), Use: "sig"}},
		}); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != code {
			http.Error(w, "invalid authorization code", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{
			"access_token": "test-access-token",
			"token_type":   "Bearer",
			"id_token":     idToken,
		}); err != nil {
			t.Error(err)
		}
	})

	c := &OIDCConfig{
		IssuerURL:    provider.URL,
		RedirectURL:  "http://localhost" + callbackPath,
		ClientID:     clientID,
		ClientSecret: "client-secret",
		Scopes:       []string{"openid"},
		SessionTTL:   DefaultOIDCSessionTTL,
	}
	if err := c.initialize(); err != nil {
		t.Fatal("expected no error, but got", err)
	}
	tests := []struct {
		name            string
		stateCookie     string
		code            string
		claimToCheck    string
		allowedSubjects []string
		wantStatus      int
		wantLocation    string
		wantSession     bool
	}{
		{
			name:       "missing state cookie",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:        "mismatched state",
			stateCookie: "other-state",
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "failed token exchange",
			stateCookie: state,
			wantStatus:  http.StatusInternalServerError,
		},
		{
			name:            "matching custom claim creates a session",
			stateCookie:     state,
			code:            code,
			claimToCheck:    "employee_id",
			allowedSubjects: []string{employeeID},
			wantStatus:      http.StatusFound,
			wantLocation:    "/",
			wantSession:     true,
		},
		{
			name:            "nonmatching custom claim is denied even when sub matches",
			stateCookie:     state,
			code:            code,
			claimToCheck:    "employee_id",
			allowedSubjects: []string{subject},
			wantStatus:      http.StatusFound,
			wantLocation:    accessDenied,
		},
		{
			name:            "missing custom claim is denied even when sub matches",
			stateCookie:     state,
			code:            code,
			claimToCheck:    "missing_claim",
			allowedSubjects: []string{subject},
			wantStatus:      http.StatusFound,
			wantLocation:    accessDenied,
		},
		{
			name:         "missing custom claim is ignored without an allowlist",
			stateCookie:  state,
			code:         code,
			claimToCheck: "missing_claim",
			wantStatus:   http.StatusFound,
			wantLocation: "/",
			wantSession:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c.ClaimToCheck = tt.claimToCheck
			c.AllowedSubjects = tt.allowedSubjects
			request := httptest.NewRequest(http.MethodGet, callbackPath+"?state="+state+"&code="+tt.code, nil)
			if tt.stateCookie != "" {
				request.AddCookie(&http.Cookie{Name: cookieNameState, Value: tt.stateCookie})
			}
			request.AddCookie(&http.Cookie{Name: cookieNameNonce, Value: nonce})
			recorder := httptest.NewRecorder()
			c.callbackHandler(recorder, request)
			response := recorder.Result()
			defer response.Body.Close()
			if response.StatusCode != tt.wantStatus {
				t.Fatalf("callback status = %d, want %d; body: %s", response.StatusCode, tt.wantStatus, recorder.Body)
			}
			if location := response.Header.Get("Location"); location != tt.wantLocation {
				t.Errorf("Location = %q, want %q", location, tt.wantLocation)
			}
			hasSessionCookie := false
			for _, cookie := range response.Cookies() {
				if cookie.Name == cookieNameSession {
					hasSessionCookie = true
					if sessionSubject, ok := sessions.Get(cookie.Value); !ok || sessionSubject != subject {
						t.Errorf("session subject = %q, want %q", sessionSubject, subject)
					}
				}
			}
			if hasSessionCookie != tt.wantSession {
				t.Errorf("session cookie present = %t, want %t", hasSessionCookie, tt.wantSession)
			}
		})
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

func TestOIDCConfig_isAuthorized(t *testing.T) {
	const subject = "User-123"
	const claims = `{"preferred_username":"john.doe","email":"john@example.com"}`
	tests := []struct {
		name            string
		allowedSubjects []string
		claimToCheck    string
		claims          string
		expected        bool
	}{
		{
			name:            "default subject matches case insensitively",
			allowedSubjects: []string{"other-user", "user-123"},
			expected:        true,
		},
		{
			name:            "explicit sub uses the default subject comparison",
			allowedSubjects: []string{"user-123"},
			claimToCheck:    "sub",
			expected:        true,
		},
		{
			name:            "default subject does not match",
			allowedSubjects: []string{"other-user"},
		},
		{
			name:            "preferred username matches",
			allowedSubjects: []string{"other-user", "john.doe"},
			claimToCheck:    "preferred_username",
			claims:          claims,
			expected:        true,
		},
		{
			name:            "email claim matches",
			allowedSubjects: []string{"john@example.com"},
			claimToCheck:    "email",
			claims:          claims,
			expected:        true,
		},
		{
			name:            "custom claims are case sensitive",
			allowedSubjects: []string{"John.Doe"},
			claimToCheck:    "preferred_username",
			claims:          claims,
		},
		{
			name:            "missing claim does not fall back to sub or match an empty entry",
			allowedSubjects: []string{subject, ""},
			claimToCheck:    "missing",
			claims:          claims,
		},
		{
			name:            "empty claim does not match an empty entry",
			allowedSubjects: []string{""},
			claimToCheck:    "email",
			claims:          `{"email":""}`,
		},
		{
			name:            "non-string claim does not match",
			allowedSubjects: []string{"john.doe", ""},
			claimToCheck:    "preferred_username",
			claims:          `{"preferred_username":["john.doe"]}`,
		},
		{
			name:            "claims that cannot be decoded are denied",
			allowedSubjects: []string{subject, ""},
			claimToCheck:    "email",
			claims:          `[]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &OIDCConfig{
				AllowedSubjects: tt.allowedSubjects,
				ClaimToCheck:    tt.claimToCheck,
			}
			decodeClaims := func(dst any) error {
				return json.Unmarshal([]byte(tt.claims), dst)
			}
			if got := c.isAuthorized(subject, decodeClaims); got != tt.expected {
				t.Errorf("isAuthorized() = %v, want %v", got, tt.expected)
			}
		})
	}
}
