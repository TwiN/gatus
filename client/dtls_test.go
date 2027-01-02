package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/dtls/v3"
)

func generateTestDTLSCert(t *testing.T, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
}

func startTestDTLSServer(t *testing.T, cert tls.Certificate, echo bool) string {
	t.Helper()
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
				if !echo {
					return
				}
				buf := make([]byte, 1024)
				n, err := c.Read(buf)
				if err != nil {
					return
				}
				_, _ = c.Write(buf[:n])
			}(conn)
		}
	}()

	return listener.Addr().String()
}

func TestCanPerformDTLS(t *testing.T) {
	t.Parallel()
	expectedExpiry := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	cert := generateTestDTLSCert(t, expectedExpiry)
	serverAddr := startTestDTLSServer(t, cert, true)

	// Start an unresponsive UDP socket to verify handshake timeout handling.
	silentConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("failed to start silent UDP socket: %v", err)
	}
	t.Cleanup(func() { _ = silentConn.Close() })

	t.Run("invalid address", func(t *testing.T) {
		t.Parallel()
		connected, _, _, err := CanPerformDTLS("test", "", &Config{Timeout: time.Second})
		if err == nil || connected {
			t.Fatalf("expected error and connected=false, got connected=%v err=%v", connected, err)
		}
	})

	t.Run("timeout on unresponsive udp endpoint", func(t *testing.T) {
		t.Parallel()
		connected, _, _, err := CanPerformDTLS(silentConn.LocalAddr().String(), "", &Config{Insecure: true, Timeout: 300 * time.Millisecond})
		if err == nil || connected {
			t.Fatalf("expected timeout error and connected=false, got connected=%v err=%v", connected, err)
		}
	})

	t.Run("untrusted cert rejected when insecure is false", func(t *testing.T) {
		t.Parallel()
		connected, _, _, err := CanPerformDTLS(serverAddr, "", &Config{Insecure: false, Timeout: 3 * time.Second})
		if err == nil || connected {
			t.Fatalf("expected certificate verification error, got connected=%v err=%v", connected, err)
		}
	})

	t.Run("valid handshake returns certificate when insecure is true", func(t *testing.T) {
		t.Parallel()
		connected, response, peerCert, err := CanPerformDTLS(serverAddr, "", &Config{Insecure: true, Timeout: 3 * time.Second})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !connected {
			t.Fatal("expected connected=true")
		}
		if len(response) != 0 {
			t.Fatalf("expected empty response, got %q", response)
		}
		if peerCert == nil {
			t.Fatal("expected peer certificate")
		}
		if !peerCert.NotAfter.Equal(expectedExpiry.UTC()) {
			t.Fatalf("expected NotAfter=%v, got %v", expectedExpiry.UTC(), peerCert.NotAfter)
		}
	})

	t.Run("sends body with local address placeholder and reads response", func(t *testing.T) {
		t.Parallel()
		connected, response, peerCert, err := CanPerformDTLS(serverAddr, "ping [LOCAL_ADDRESS]", &Config{Insecure: true, Timeout: 3 * time.Second})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !connected || peerCert == nil {
			t.Fatalf("expected connected=true and non-nil cert, got connected=%v cert=%v", connected, peerCert)
		}
		resp := string(response)
		if !strings.HasPrefix(resp, "ping ") || strings.Contains(resp, "[LOCAL_ADDRESS]") {
			t.Fatalf("unexpected echoed response: %q", resp)
		}
	})
}
