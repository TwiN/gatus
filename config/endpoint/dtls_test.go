package endpoint

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/client"
	"github.com/pion/dtls/v3"
)

func TestEvaluateHealthDTLS(t *testing.T) {
	t.Parallel()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(72 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}

	listener, err := dtls.ListenWithOptions(
		"udp",
		&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0},
		dtls.WithCertificates(cert),
		dtls.WithClientAuth(dtls.NoClientCert),
	)
	if err != nil {
		t.Fatalf("failed to start DTLS listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 1)
				_, _ = c.Read(buf)
			}(conn)
		}
	}()

	ep := &Endpoint{
		Name: "dtls-test",
		URL:  "dtls://" + listener.Addr().String(),
		Conditions: []Condition{
			"[CONNECTED] == true",
			"[CERTIFICATE_EXPIRATION] > 48h",
		},
		ClientConfig: &client.Config{
			Insecure: true,
			Timeout:  3 * time.Second,
		},
	}
	if err := ep.ValidateAndSetDefaults(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
	result := ep.EvaluateHealth()
	if !result.Success {
		t.Fatalf("expected DTLS health check to succeed, got errors=%v conditions=%v", result.Errors, result.ConditionResults)
	}
	if !result.Connected {
		t.Fatal("expected Connected=true")
	}
	if result.CertificateExpiration <= 48*time.Hour {
		t.Fatalf("expected CertificateExpiration > 48h, got %v", result.CertificateExpiration)
	}
}
