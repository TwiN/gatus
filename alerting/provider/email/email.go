package email

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/wneessen/go-mail"
	"github.com/wneessen/go-mail/smtp"
	"gopkg.in/yaml.v3"
)

var (
	ErrDuplicateGroupOverride = errors.New("duplicate group override")
	ErrMissingFromOrToFields  = errors.New("from and to fields are required")
	ErrInvalidPort            = errors.New("port must be between 1 and 65535 inclusively")
	ErrMissingHost            = errors.New("host is required")
)

type Config struct {
	From     string `yaml:"from"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	To       string `yaml:"to"`

	// ClientConfig is the configuration of the client used to communicate with the provider's target
	ClientConfig *client.Config `yaml:"client,omitempty"`
}

func (cfg *Config) Validate() error {
	if len(cfg.From) == 0 || len(cfg.To) == 0 {
		return ErrMissingFromOrToFields
	}
	if cfg.Port < 1 || cfg.Port > math.MaxUint16 {
		return ErrInvalidPort
	}
	if len(cfg.Host) == 0 {
		return ErrMissingHost
	}
	return nil
}

func (cfg *Config) Merge(override *Config) {
	if override.ClientConfig != nil {
		cfg.ClientConfig = override.ClientConfig
	}
	if len(override.From) > 0 {
		cfg.From = override.From
	}
	if len(override.Username) > 0 {
		cfg.Username = override.Username
	}
	if len(override.Password) > 0 {
		cfg.Password = override.Password
	}
	if len(override.Host) > 0 {
		cfg.Host = override.Host
	}
	if override.Port > 0 {
		cfg.Port = override.Port
	}
	if len(override.To) > 0 {
		cfg.To = override.To
	}
}

// AlertProvider is the configuration necessary for sending an alert using SMTP
type AlertProvider struct {
	DefaultConfig Config `yaml:",inline"`

	// DefaultAlert is the default alert configuration to use for endpoints with an alert of the appropriate type
	DefaultAlert *alert.Alert `yaml:"default-alert,omitempty"`

	// Overrides is a list of Override that may be prioritized over the default configuration
	Overrides []Override `yaml:"overrides,omitempty"`
}

// Override is a case under which the default integration is overridden
type Override struct {
	Group  string `yaml:"group"`
	Config `yaml:",inline"`
}

// Validate the provider's configuration
func (provider *AlertProvider) Validate() error {
	registeredGroups := make(map[string]bool)
	if provider.Overrides != nil {
		for _, override := range provider.Overrides {
			if isAlreadyRegistered := registeredGroups[override.Group]; isAlreadyRegistered || override.Group == "" || len(override.To) == 0 {
				return ErrDuplicateGroupOverride
			}
			registeredGroups[override.Group] = true
		}
	}
	return provider.DefaultConfig.Validate()
}

// Send an alert using the provider
func (provider *AlertProvider) Send(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) error {
	cfg, err := provider.GetConfig(ep.Group, alert)
	if err != nil {
		return err
	}

	subject, body := provider.buildMessageSubjectAndBody(ep, alert, result, resolved)
	message := mail.NewMsg(mail.WithNoDefaultUserAgent())
	if err := message.From(cfg.From); err != nil {
		return err
	}
	if err := message.To(strings.Split(cfg.To, ",")...); err != nil {
		return err
	}
	message.Subject(subject)
	message.SetBodyString(mail.TypeTextPlain, body)

	return cfg.sendSMTP(message)
}

func (cfg *Config) sendSMTP(message *mail.Msg) error {
	from, err := message.GetSender(false)
	if err != nil {
		return err
	}
	recipients, err := message.GetRecipients()
	if err != nil {
		return err
	}

	if strings.HasPrefix(cfg.Host, "unix://") {
		return fmt.Errorf("SMTP host %q must be a hostname or IP address", cfg.Host)
	}
	helo := "localhost"
	if cfg.Password == "" {
		if parts := strings.Split(cfg.From, "@"); len(parts) == 2 {
			helo = parts[1]
		}
	}
	options := []mail.Option{mail.WithPort(cfg.Port), mail.WithHELO(helo), mail.WithTLSPolicy(mail.TLSOpportunistic)}
	if cfg.Password != "" {
		options = append(options, mail.WithTimeout(10*time.Second))
		if cfg.Port == 465 {
			options = append(options, mail.WithSSL())
		}
	}
	if cfg.ClientConfig != nil && cfg.ClientConfig.Insecure {
		options = append(options, mail.WithTLSConfig(&tls.Config{ServerName: cfg.Host, InsecureSkipVerify: true}))
	}
	sender, err := mail.NewClient(cfg.Host, options...)
	if err != nil {
		return err
	}
	connection, err := cfg.openSMTPEnvelope(sender, from)
	if err != nil {
		return err
	}
	defer func() { _ = connection.Quit() }()

	seen := make(map[string]bool, len(recipients))
	for _, recipient := range recipients {
		if seen[recipient] {
			continue
		}
		seen[recipient] = true
		if err := connection.Rcpt(recipient); err != nil {
			return err
		}
	}
	writer, err := connection.Data()
	if err != nil {
		return err
	}
	if _, err := message.WriteTo(writer); err != nil {
		_ = writer.Close()
		return err
	}
	return writer.Close()
}

func (cfg *Config) openSMTPEnvelope(sender *mail.Client, from string) (*smtp.Client, error) {
	for attempt := 0; ; attempt++ {
		connection, err := sender.DialToSMTPClientWithContext(context.Background())
		if err != nil {
			return nil, err
		}
		if err := cfg.authenticateSMTP(connection); err != nil {
			_ = connection.Close()
			return nil, err
		}
		err = connection.Mail(from)
		if err == nil {
			return connection, nil
		}
		_ = connection.Close()
		var networkError net.Error
		retryable := errors.Is(err, io.EOF) || (errors.As(err, &networkError) && networkError.Timeout())
		if attempt > 0 || cfg.Password == "" || !retryable {
			return nil, err
		}
	}
}

func (cfg *Config) authenticateSMTP(connection *smtp.Client) error {
	if cfg.Password == "" {
		return nil
	}
	advertised, mechanisms := connection.Extension("AUTH")
	if !advertised {
		return nil
	}
	username := cfg.Username
	if username == "" {
		username = cfg.From
	}
	var auth smtp.Auth
	switch supported := strings.Fields(mechanisms); {
	case slices.Contains(supported, "CRAM-MD5"):
		auth = smtp.CRAMMD5Auth(username, cfg.Password)
	case slices.Contains(supported, "PLAIN"):
		auth = smtp.PlainAuth("", username, cfg.Password, cfg.Host, false)
	case slices.Contains(supported, "LOGIN"):
		auth = smtp.LoginAuth(username, cfg.Password, cfg.Host, false)
	default:
		return errors.New("SMTP server does not advertise a supported authentication method")
	}
	return connection.Auth(auth)
}

// buildMessageSubjectAndBody builds the message subject and body
func (provider *AlertProvider) buildMessageSubjectAndBody(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) (string, string) {
	var subject, message string
	if resolved {
		subject = fmt.Sprintf("%s: Alert resolved", ep.DisplayName())
		message = fmt.Sprintf("An alert for %s has been resolved after passing successfully %d time(s) in a row", ep.DisplayName(), alert.SuccessThreshold)
	} else {
		subject = fmt.Sprintf("%s: Alert triggered", ep.DisplayName())
		message = fmt.Sprintf("An alert for %s has been triggered due to having failed %d time(s) in a row", ep.DisplayName(), alert.FailureThreshold)
	}
	var formattedConditionResults string
	if len(result.ConditionResults) > 0 {
		formattedConditionResults = "\n\nCondition results:\n"
		for _, conditionResult := range result.ConditionResults {
			var prefix string
			if conditionResult.Success {
				prefix = "✅"
			} else {
				prefix = "❌"
			}
			formattedConditionResults += fmt.Sprintf("%s %s\n", prefix, conditionResult.Condition)
		}
	}
	var description string
	if alertDescription := alert.GetDescription(); len(alertDescription) > 0 {
		description = "\n\nAlert description: " + alertDescription
	}
	var extraLabels string
	if len(ep.ExtraLabels) > 0 {
		extraLabels = "\n\nExtra labels:\n"
		for key, value := range ep.ExtraLabels {
			extraLabels += fmt.Sprintf("  %s: %s\n", key, value)
		}
	}
	var formattedErrors string
	if len(result.Errors) > 0 {
		formattedErrors = "\n\nErrors:\n"
		for _, err := range result.Errors {
			formattedErrors += err + "\n"
		}
	}
	return subject, message + description + extraLabels + formattedConditionResults + formattedErrors
}

// GetDefaultAlert returns the provider's default alert configuration
func (provider *AlertProvider) GetDefaultAlert() *alert.Alert {
	return provider.DefaultAlert
}

// GetConfig returns the configuration for the provider with the overrides applied
func (provider *AlertProvider) GetConfig(group string, alert *alert.Alert) (*Config, error) {
	cfg := provider.DefaultConfig
	// Handle group overrides
	if provider.Overrides != nil {
		for _, override := range provider.Overrides {
			if group == override.Group {
				cfg.Merge(&override.Config)
				break
			}
		}
	}
	// Handle alert overrides
	if len(alert.ProviderOverride) != 0 {
		overrideConfig := Config{}
		if err := yaml.Unmarshal(alert.ProviderOverrideAsBytes(), &overrideConfig); err != nil {
			return nil, err
		}
		cfg.Merge(&overrideConfig)
	}
	// Validate the configuration
	err := cfg.Validate()
	return &cfg, err
}

// ValidateOverrides validates the alert's provider override and, if present, the group override
func (provider *AlertProvider) ValidateOverrides(group string, alert *alert.Alert) error {
	_, err := provider.GetConfig(group, alert)
	return err
}
