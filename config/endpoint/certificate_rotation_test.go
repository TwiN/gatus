package endpoint

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/client"
)

func newRotationTestCertificate(t *testing.T, serial int64, expiration time.Time) *tls.Certificate {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     expiration,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, publicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{cert}, PrivateKey: privateKey}
}

func TestEndpointCertificateRotation(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		name := "direct"
		if redirect {
			name = "redirect"
		}
		t.Run(name, func(t *testing.T) {
			soon := newRotationTestCertificate(t, 1, time.Now().Add(time.Hour))
			renewed := newRotationTestCertificate(t, 2, time.Now().Add(72*time.Hour))
			var current atomic.Pointer[tls.Certificate]
			current.Store(soon)

			// Reuse a single address and keep connections open across cert rotation,
			// as TLS servers commonly do during an in-place certificate reload.
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			server.TLS = &tls.Config{
				GetConfigForClient: func(_ *tls.ClientHelloInfo) (*tls.Config, error) {
					return &tls.Config{Certificates: []tls.Certificate{*current.Load()}}, nil
				},
			}
			server.StartTLS()
			defer server.Close()
			target := server.URL
			if redirect {
				redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, server.URL, http.StatusFound)
				}))
				defer redirectServer.Close()
				target = redirectServer.URL
			}

			ep := &Endpoint{
				Name:         "rotation",
				URL:          target,
				ClientConfig: &client.Config{Insecure: true, Timeout: 5 * time.Second},
				Conditions:   []Condition{"[STATUS] == 204", "[CERTIFICATE_EXPIRATION] > 24h"},
			}
			if err := ep.ValidateAndSetDefaults(); err != nil {
				t.Fatal(err)
			}
			defer ep.Close()

			// All three probes must use the certificate currently presented
			// by the server: renewal clears the alert and a downgrade reopens it.
			if result := ep.EvaluateHealth(); result.Success || !result.Connected || result.CertificateExpiration <= 0 {
				t.Fatalf("expected expiring certificate to fail, got %+v", result)
			}
			current.Store(renewed)
			if result := ep.EvaluateHealth(); !result.Success || result.CertificateExpiration < 24*time.Hour {
				t.Fatalf("renewed certificate was not observed: %+v", result)
			}
			current.Store(soon)
			if result := ep.EvaluateHealth(); result.Success || !result.Connected || result.CertificateExpiration >= 24*time.Hour {
				t.Fatalf("certificate downgrade was not observed: %+v", result)
			}
		})
	}
}

func TestEndpointCertificateFreshConnectionsOnlyWhenNeeded(t *testing.T) {
	tests := []struct {
		name       string
		url        string
		conditions []Condition
		store      map[string]string
		want       bool
	}{
		{"status only", "https://example.com", []Condition{"[STATUS] == 200"}, nil, false},
		{"expiry condition", "https://example.com", []Condition{"[CERTIFICATE_EXPIRATION] > 24h"}, nil, true},
		{"suite store", "https://example.com", []Condition{"[STATUS] == 200"}, map[string]string{"expiry": CertificateExpirationPlaceholder}, true},
		{"raw TLS already reconnects", "tls://example.com:443", []Condition{"[CERTIFICATE_EXPIRATION] > 24h"}, nil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ep := &Endpoint{Name: test.name, URL: test.url, Conditions: test.conditions, Store: test.store}
			if err := ep.ValidateAndSetDefaults(); err != nil {
				t.Fatal(err)
			}
			if ep.ClientConfig.DisableKeepAlives != test.want {
				t.Errorf("DisableKeepAlives = %v, want %v", ep.ClientConfig.DisableKeepAlives, test.want)
			}
		})
	}
}

// TestEndpointCertificateRotationAfterRevalidation covers callers that reuse an
// endpoint after changing its conditions. File-based hot reload builds fresh endpoints.
func TestEndpointCertificateRotationAfterRevalidation(t *testing.T) {
	soon := newRotationTestCertificate(t, 1, time.Now().Add(time.Hour))
	renewed := newRotationTestCertificate(t, 2, time.Now().Add(72*time.Hour))
	var current atomic.Pointer[tls.Certificate]
	current.Store(soon)
	var handshakes atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{
		GetConfigForClient: func(_ *tls.ClientHelloInfo) (*tls.Config, error) {
			handshakes.Add(1)
			return &tls.Config{Certificates: []tls.Certificate{*current.Load()}}, nil
		},
	}
	server.StartTLS()
	defer server.Close()
	ep := &Endpoint{
		Name:         "revalidation",
		URL:          server.URL,
		ClientConfig: &client.Config{Insecure: true, Timeout: 5 * time.Second},
		Conditions:   []Condition{"[STATUS] == 204"},
	}
	if err := ep.ValidateAndSetDefaults(); err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	for i := 0; i < 2; i++ {
		if result := ep.EvaluateHealth(); !result.Success {
			t.Fatalf("status probe failed: %+v", result)
		}
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("ordinary status probes should share one TLS connection; got %d handshakes", got)
	}

	// Rotate without closing the original pooled connection, then enable expiry checks.
	current.Store(renewed)
	ep.Conditions = append(ep.Conditions, "[CERTIFICATE_EXPIRATION] > 24h")
	if err := ep.ValidateAndSetDefaults(); err != nil {
		t.Fatal(err)
	}
	if result := ep.EvaluateHealth(); !result.Success || result.CertificateExpiration < 24*time.Hour {
		t.Fatalf("revalidated certificate check did not observe renewal: %+v", result)
	}
	current.Store(soon)
	if result := ep.EvaluateHealth(); result.Success || result.CertificateExpiration >= 24*time.Hour {
		t.Fatalf("certificate downgrade was not observed after revalidation: %+v", result)
	}

	// Removing the expiry condition should restore normal connection pooling.
	ep.Conditions = ep.Conditions[:1]
	if err := ep.ValidateAndSetDefaults(); err != nil {
		t.Fatal(err)
	}
	before := handshakes.Load()
	for i := 0; i < 2; i++ {
		if result := ep.EvaluateHealth(); !result.Success {
			t.Fatalf("status probe failed after removing expiry condition: %+v", result)
		}
	}
	if got := handshakes.Load() - before; got != 1 {
		t.Fatalf("expected connection pooling to be restored; got %d new handshakes", got)
	}
}
