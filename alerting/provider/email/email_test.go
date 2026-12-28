package email

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
)

func TestAlertProvider_Validate(t *testing.T) {
	invalidProvider := AlertProvider{}
	if err := invalidProvider.Validate(); err == nil {
		t.Error("provider shouldn't have been valid")
	}
	validProvider := AlertProvider{DefaultConfig: Config{From: "from@example.com", Password: "password", Host: "smtp.gmail.com", Port: 587, To: "to@example.com"}}
	if err := validProvider.Validate(); err != nil {
		t.Error("provider should've been valid")
	}
}

func TestAlertProvider_ValidateWithNoCredentials(t *testing.T) {
	validProvider := AlertProvider{DefaultConfig: Config{From: "from@example.com", Host: "smtp-relay.gmail.com", Port: 587, To: "to@example.com"}}
	if err := validProvider.Validate(); err != nil {
		t.Error("provider should've been valid")
	}
}

func TestAlertProvider_ValidateWithOverride(t *testing.T) {
	providerWithInvalidOverrideGroup := AlertProvider{
		Overrides: []Override{
			{
				Config: Config{To: "to@example.com"},
				Group:  "",
			},
		},
	}
	if err := providerWithInvalidOverrideGroup.Validate(); err == nil {
		t.Error("provider Group shouldn't have been valid")
	}
	providerWithInvalidOverrideTo := AlertProvider{
		Overrides: []Override{
			{
				Config: Config{To: ""},
				Group:  "group",
			},
		},
	}
	if err := providerWithInvalidOverrideTo.Validate(); err == nil {
		t.Error("provider integration key shouldn't have been valid")
	}
	providerWithValidOverride := AlertProvider{
		DefaultConfig: Config{
			From:     "from@example.com",
			Password: "password",
			Host:     "smtp.gmail.com",
			Port:     587,
			To:       "to@example.com",
		},
		Overrides: []Override{
			{
				Config: Config{To: "to@example.com"},
				Group:  "group",
			},
		},
	}
	if err := providerWithValidOverride.Validate(); err != nil {
		t.Error("provider should've been valid")
	}
}

func TestAlertProvider_buildRequestBody(t *testing.T) {
	firstDescription := "description-1"
	secondDescription := "description-2"
	scenarios := []struct {
		Name            string
		Provider        AlertProvider
		Alert           alert.Alert
		Resolved        bool
		Endpoint        endpoint.Endpoint
		Result          endpoint.Result
		ExpectedSubject string
		ExpectedBody    string
	}{
		{
			Name:     "triggered",
			Provider: AlertProvider{},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			Endpoint: endpoint.Endpoint{Name: "endpoint-name"},
			Result: endpoint.Result{ConditionResults: []*endpoint.ConditionResult{
				{Condition: "[CONNECTED] == true", Success: false},
				{Condition: "[STATUS] == 200", Success: false},
			}},
			ExpectedSubject: "endpoint-name: Alert triggered",
			ExpectedBody:    "An alert for endpoint-name has been triggered due to having failed 3 time(s) in a row\n\nAlert description: description-1\n\nCondition results:\n❌ [CONNECTED] == true\n❌ [STATUS] == 200\n",
		},
		{
			Name:     "resolved",
			Provider: AlertProvider{},
			Alert:    alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			Endpoint: endpoint.Endpoint{Name: "endpoint-name"},
			Result: endpoint.Result{ConditionResults: []*endpoint.ConditionResult{
				{Condition: "[CONNECTED] == true", Success: true},
				{Condition: "[STATUS] == 200", Success: true},
			}},
			ExpectedSubject: "endpoint-name: Alert resolved",
			ExpectedBody:    "An alert for endpoint-name has been resolved after passing successfully 5 time(s) in a row\n\nAlert description: description-2\n\nCondition results:\n✅ [CONNECTED] == true\n✅ [STATUS] == 200\n",
		},
		{
			Name:     "triggered-with-errors",
			Provider: AlertProvider{},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Endpoint: endpoint.Endpoint{Name: "endpoint-name"},
			Result: endpoint.Result{
				ConditionResults: []*endpoint.ConditionResult{
					{Condition: "[CONNECTED] == true", Success: false},
					{Condition: "[STATUS] == 200", Success: false},
				},
				Errors: []string{"connection refused", "certificate has expired"},
			},
			ExpectedSubject: "endpoint-name: Alert triggered",
			ExpectedBody:    "An alert for endpoint-name has been triggered due to having failed 3 time(s) in a row\n\nAlert description: description-1\n\nCondition results:\n❌ [CONNECTED] == true\n❌ [STATUS] == 200\n\n\nErrors:\nconnection refused\ncertificate has expired\n",
		},
		{
			Name:            "errors-only",
			Provider:        AlertProvider{},
			Alert:           alert.Alert{FailureThreshold: 3},
			Endpoint:        endpoint.Endpoint{Name: "Disk", Group: "server"},
			Result:          endpoint.Result{Errors: []string{"disk usage exceeds 90%"}},
			ExpectedSubject: "server/Disk: Alert triggered",
			ExpectedBody:    "An alert for server/Disk has been triggered due to having failed 3 time(s) in a row\n\nErrors:\ndisk usage exceeds 90%\n",
		},
		{
			Name:     "triggered-with-single-extra-label",
			Provider: AlertProvider{},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			Endpoint: endpoint.Endpoint{Name: "endpoint-name", ExtraLabels: map[string]string{"environment": "production"}},
			Result: endpoint.Result{ConditionResults: []*endpoint.ConditionResult{
				{Condition: "[CONNECTED] == true", Success: false},
				{Condition: "[STATUS] == 200", Success: false},
			}},
			ExpectedSubject: "endpoint-name: Alert triggered",
			ExpectedBody:    "An alert for endpoint-name has been triggered due to having failed 3 time(s) in a row\n\nAlert description: description-1\n\nExtra labels:\n  environment: production\n\n\nCondition results:\n❌ [CONNECTED] == true\n❌ [STATUS] == 200\n",
		},
		{
			Name:     "resolved-with-single-extra-label",
			Provider: AlertProvider{},
			Alert:    alert.Alert{Description: &secondDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: true,
			Endpoint: endpoint.Endpoint{Name: "endpoint-name", ExtraLabels: map[string]string{"service": "api"}},
			Result: endpoint.Result{ConditionResults: []*endpoint.ConditionResult{
				{Condition: "[CONNECTED] == true", Success: true},
				{Condition: "[STATUS] == 200", Success: true},
			}},
			ExpectedSubject: "endpoint-name: Alert resolved",
			ExpectedBody:    "An alert for endpoint-name has been resolved after passing successfully 5 time(s) in a row\n\nAlert description: description-2\n\nExtra labels:\n  service: api\n\n\nCondition results:\n✅ [CONNECTED] == true\n✅ [STATUS] == 200\n",
		},
		{
			Name:     "triggered-with-no-extra-labels",
			Provider: AlertProvider{},
			Alert:    alert.Alert{Description: &firstDescription, SuccessThreshold: 5, FailureThreshold: 3},
			Resolved: false,
			Endpoint: endpoint.Endpoint{Name: "endpoint-name", ExtraLabels: map[string]string{}},
			Result: endpoint.Result{ConditionResults: []*endpoint.ConditionResult{
				{Condition: "[CONNECTED] == true", Success: false},
				{Condition: "[STATUS] == 200", Success: false},
			}},
			ExpectedSubject: "endpoint-name: Alert triggered",
			ExpectedBody:    "An alert for endpoint-name has been triggered due to having failed 3 time(s) in a row\n\nAlert description: description-1\n\nCondition results:\n❌ [CONNECTED] == true\n❌ [STATUS] == 200\n",
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			subject, body := scenario.Provider.buildMessageSubjectAndBody(
				&scenario.Endpoint,
				&scenario.Alert,
				&scenario.Result,
				scenario.Resolved,
			)
			if subject != scenario.ExpectedSubject {
				t.Errorf("expected subject to be %s, got %s", scenario.ExpectedSubject, subject)
			}
			if body != scenario.ExpectedBody {
				t.Errorf("expected body to be %s, got %s", scenario.ExpectedBody, body)
			}
		})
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
	scenarios := []struct {
		Name           string
		Provider       AlertProvider
		InputGroup     string
		InputAlert     alert.Alert
		ExpectedOutput Config
	}{
		{
			Name: "provider-no-override-specify-no-group-should-default",
			Provider: AlertProvider{
				DefaultConfig: Config{From: "from@example.com", To: "to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
				Overrides:     nil,
			},
			InputGroup:     "",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{From: "from@example.com", To: "to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
		},
		{
			Name: "provider-no-override-specify-group-should-default",
			Provider: AlertProvider{
				DefaultConfig: Config{From: "from@example.com", To: "to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
				Overrides:     nil,
			},
			InputGroup:     "group",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{From: "from@example.com", To: "to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
		},
		{
			Name: "provider-with-override-specify-no-group-should-default",
			Provider: AlertProvider{
				DefaultConfig: Config{From: "from@example.com", To: "to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
				Overrides: []Override{
					{
						Group:  "group",
						Config: Config{To: "to01@example.com"},
					},
				},
			},
			InputGroup:     "",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{From: "from@example.com", To: "to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
		},
		{
			Name: "provider-with-override-specify-group-should-override",
			Provider: AlertProvider{
				DefaultConfig: Config{From: "from@example.com", To: "to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
				Overrides: []Override{
					{
						Group:  "group",
						Config: Config{To: "group-to@example.com"},
					},
				},
			},
			InputGroup:     "group",
			InputAlert:     alert.Alert{},
			ExpectedOutput: Config{From: "from@example.com", To: "group-to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
		},
		{
			Name: "provider-with-group-override-and-alert-override--alert-override-should-take-precedence",
			Provider: AlertProvider{
				DefaultConfig: Config{From: "from@example.com", To: "to@example.com", Host: "smtp.gmail.com", Port: 587, Password: "password"},
				Overrides: []Override{
					{
						Group:  "group",
						Config: Config{To: "group-to@example.com"},
					},
				},
			},
			InputGroup:     "group",
			InputAlert:     alert.Alert{ProviderOverride: map[string]any{"to": "alert-to@example.com", "host": "smtp.example.com", "port": 588, "password": "hunter2"}},
			ExpectedOutput: Config{From: "from@example.com", To: "alert-to@example.com", Host: "smtp.example.com", Port: 588, Password: "hunter2"},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			got, err := scenario.Provider.GetConfig(scenario.InputGroup, &scenario.InputAlert)
			if err != nil {
				t.Fatalf("unexpected error: %s", err)
			}
			if got.From != scenario.ExpectedOutput.From {
				t.Errorf("expected from to be %s, got %s", scenario.ExpectedOutput.From, got.From)
			}
			if got.To != scenario.ExpectedOutput.To {
				t.Errorf("expected to be %s, got %s", scenario.ExpectedOutput.To, got.To)
			}
			if got.Host != scenario.ExpectedOutput.Host {
				t.Errorf("expected host to be %s, got %s", scenario.ExpectedOutput.Host, got.Host)
			}
			if got.Port != scenario.ExpectedOutput.Port {
				t.Errorf("expected port to be %d, got %d", scenario.ExpectedOutput.Port, got.Port)
			}
			if got.Password != scenario.ExpectedOutput.Password {
				t.Errorf("expected password to be %s, got %s", scenario.ExpectedOutput.Password, got.Password)
			}
			// Test ValidateOverrides as well, since it really just calls GetConfig
			if err = scenario.Provider.ValidateOverrides(scenario.InputGroup, &scenario.InputAlert); err != nil {
				t.Errorf("unexpected error: %s", err)
			}
		})
	}
}

func TestAlertProvider_SendSMTP(t *testing.T) {
	t.Parallel()

	tlsFixture := httptest.NewTLSServer(http.NotFoundHandler())
	serverTLS := tlsFixture.TLS.Clone()
	tlsFixture.Close()

	for _, test := range []struct {
		name              string
		password          string
		startTLS          bool
		rejectCertificate bool
		failQuit          bool
		dropFirstMail     bool
		wantHELO          string
		wantAuth          string
	}{
		{name: "relay", wantHELO: "example.test"},
		{name: "accepted DATA with failed QUIT", failQuit: true, wantHELO: "example.test"},
		{name: "MAIL FROM disconnect", password: "test-password", dropFirstMail: true, wantHELO: "localhost"},
		{name: "untrusted STARTTLS certificate", startTLS: true, rejectCertificate: true},
		{name: "credentials with no AUTH extension", password: "test-password", wantHELO: "localhost"},
		{name: "STARTTLS with PLAIN", password: "test-password", startTLS: true, wantHELO: "localhost", wantAuth: "\x00alerts@example.test\x00test-password"},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()

			type result struct {
				delivery testSMTPDelivery
				err      error
			}
			done := make(chan result, 1)
			go func() {
				var certificate *tls.Config
				if test.startTLS {
					certificate = serverTLS
				}
				if test.dropFirstMail {
					first, err := receiveTestSMTP(listener, certificate, false, true)
					if err != nil || first.from != "<alerts@example.test>" || len(first.data) > 0 {
						done <- result{err: fmt.Errorf("first SMTP attempt did not stop at MAIL FROM: %v", err)}
						return
					}
				}
				delivery, err := receiveTestSMTP(listener, certificate, test.failQuit, false)
				done <- result{delivery, err}
			}()

			provider := AlertProvider{DefaultConfig: Config{
				From:     "alerts@example.test",
				To:       "first@example.test, second@example.test, first@example.test",
				Host:     "127.0.0.1",
				Port:     listener.Addr().(*net.TCPAddr).Port,
				Password: test.password,
			}}
			if test.startTLS && !test.rejectCertificate {
				provider.DefaultConfig.ClientConfig = &client.Config{Insecure: true}
			}
			err = provider.Send(&endpoint.Endpoint{Name: "café"},
				&alert.Alert{FailureThreshold: 1}, &endpoint.Result{}, false)
			if test.rejectCertificate {
				var certError x509.UnknownAuthorityError
				if !errors.As(err, &certError) {
					t.Fatalf("expected certificate rejection, got %v", err)
				}
				if failure := <-done; failure.err == nil || len(failure.delivery.data) != 0 {
					t.Fatal("SMTP fixture did not reject the TLS connection")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

			got := <-done
			if got.err != nil {
				t.Fatal(got.err)
			}
			if got.delivery.helo != test.wantHELO || got.delivery.auth != test.wantAuth || got.delivery.encrypted != test.startTLS {
				t.Errorf("HELO = %q, authenticated = %t, TLS = %t", got.delivery.helo, got.delivery.auth != "", got.delivery.encrypted)
			}
			if got.delivery.from != "<alerts@example.test>" ||
				!slices.Equal(got.delivery.to, []string{"<first@example.test>", "<second@example.test>"}) {
				t.Errorf("envelope from %q to %q", got.delivery.from, got.delivery.to)
			}
			message, err := mail.ReadMessage(bytes.NewReader(got.delivery.data))
			if err != nil {
				t.Fatal(err)
			}
			decodedSubject, err := new(mime.WordDecoder).DecodeHeader(message.Header.Get("Subject"))
			if err != nil || decodedSubject != "café: Alert triggered" {
				t.Errorf("subject = %q, error = %v", decodedSubject, err)
			}
			mediaType, _, err := mime.ParseMediaType(message.Header.Get("Content-Type"))
			if err != nil || mediaType != "text/plain" {
				t.Errorf("content type = %q, error = %v", mediaType, err)
			}
			body := message.Body
			if message.Header.Get("Content-Transfer-Encoding") == "quoted-printable" {
				body = quotedprintable.NewReader(body)
			}
			content, err := io.ReadAll(body)
			if err != nil || !strings.Contains(string(content), "An alert for café has been triggered") {
				t.Errorf("body = %q, error = %v", content, err)
			}
		})
	}
}

type testSMTPDelivery struct {
	helo      string
	auth      string
	from      string
	to        []string
	data      []byte
	encrypted bool
}

func receiveTestSMTP(listener net.Listener, serverTLS *tls.Config, failQuit, dropOnMail bool) (delivery testSMTPDelivery, err error) {
	connection, err := listener.Accept()
	if err != nil {
		return delivery, err
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return delivery, err
	}
	pipe := textproto.NewConn(connection)
	if err := pipe.PrintfLine("220 fixture"); err != nil {
		return delivery, err
	}

	for {
		line, err := pipe.ReadLine()
		if err != nil {
			return delivery, err
		}
		response := "250 OK"
		switch {
		case strings.HasPrefix(line, "EHLO "):
			delivery.helo = strings.TrimPrefix(line, "EHLO ")
			switch {
			case delivery.encrypted:
				response = "250-fixture\r\n250 AUTH PLAIN"
			case serverTLS != nil:
				response = "250-fixture\r\n250 STARTTLS"
			}
		case line == "STARTTLS":
			if err := pipe.PrintfLine("220 Ready"); err != nil {
				return delivery, err
			}
			secured := tls.Server(connection, serverTLS)
			if err := secured.Handshake(); err != nil {
				return delivery, err
			}
			delivery.encrypted = true
			pipe = textproto.NewConn(secured)
			continue
		case strings.HasPrefix(line, "AUTH PLAIN "):
			auth, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, "AUTH PLAIN "))
			if err != nil {
				return delivery, err
			}
			delivery.auth = string(auth)
			response = "235 Authenticated"
		case strings.HasPrefix(line, "MAIL FROM:"):
			delivery.from = strings.Fields(strings.TrimPrefix(line, "MAIL FROM:"))[0]
			if dropOnMail {
				return delivery, nil
			}
		case strings.HasPrefix(line, "RCPT TO:"):
			delivery.to = append(delivery.to, strings.Fields(strings.TrimPrefix(line, "RCPT TO:"))[0])
		case line == "DATA":
			if err := pipe.PrintfLine("354 Send data"); err != nil {
				return delivery, err
			}
			delivery.data, err = pipe.ReadDotBytes()
			if err != nil {
				return delivery, err
			}
		case line == "QUIT":
			if failQuit {
				return delivery, pipe.PrintfLine("500 Closing")
			}
			return delivery, pipe.PrintfLine("221 Bye")
		case line == "NOOP" || line == "RSET":
		default:
			return delivery, fmt.Errorf("unexpected SMTP command %q", line)
		}
		if err := pipe.PrintfLine("%s", response); err != nil {
			return delivery, err
		}
	}
}
