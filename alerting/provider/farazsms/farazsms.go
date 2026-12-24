package farazsms

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"gopkg.in/yaml.v3"
)

const (
	defaultAPIURL       = "https://api.iranpayamak.com/ws/v1/sms/simple"
	defaultNumberFormat = "english"
)

var (
	ErrAPIKeyNotSet           = errors.New("api-key not set")
	ErrLineNumberNotSet       = errors.New("line-number not set")
	ErrRecipientsNotSet       = errors.New("recipients not set")
	ErrInvalidNumberFormat    = errors.New("number-format must be either 'english' or 'persian'")
	ErrDuplicateGroupOverride = errors.New("duplicate group override")
)

// Config is the configuration for the Faraz SMS alerting provider.
// See https://docs.farazsms.com for API documentation.
type Config struct {
	APIKey       string   `yaml:"api-key"`
	LineNumber   string   `yaml:"line-number"`
	Recipients   []string `yaml:"recipients"`
	NumberFormat string   `yaml:"number-format,omitempty"`
}

// Validate checks that the Faraz SMS configuration is valid.
func (cfg *Config) Validate() error {
	if len(cfg.APIKey) == 0 {
		return ErrAPIKeyNotSet
	}
	if len(cfg.LineNumber) == 0 {
		return ErrLineNumberNotSet
	}
	if len(cfg.Recipients) == 0 {
		return ErrRecipientsNotSet
	}
	if cfg.NumberFormat != "" && cfg.NumberFormat != "english" && cfg.NumberFormat != "persian" {
		return ErrInvalidNumberFormat
	}
	return nil
}

// Merge overrides non-empty fields from override into cfg.
func (cfg *Config) Merge(override *Config) {
	if len(override.APIKey) > 0 {
		cfg.APIKey = override.APIKey
	}
	if len(override.LineNumber) > 0 {
		cfg.LineNumber = override.LineNumber
	}
	if len(override.Recipients) > 0 {
		cfg.Recipients = override.Recipients
	}
	if len(override.NumberFormat) > 0 {
		cfg.NumberFormat = override.NumberFormat
	}
}

// AlertProvider is the configuration necessary for sending an alert using Faraz SMS.
type AlertProvider struct {
	DefaultConfig Config `yaml:",inline"`

	// DefaultAlert is the default alert configuration to use for endpoints with an alert of the appropriate type.
	DefaultAlert *alert.Alert `yaml:"default-alert,omitempty"`

	// Overrides is a list of Override that may be prioritized over the default configuration.
	Overrides []Override `yaml:"overrides,omitempty"`
}

// Override is a case under which the default integration is overridden.
type Override struct {
	Group  string `yaml:"group"`
	Config `yaml:",inline"`
}

type smsRequest struct {
	Text         string   `json:"text"`
	Recipients   []string `json:"recipients"`
	LineNumber   string   `json:"line_number"`
	NumberFormat string   `json:"number_format"`
}

type smsResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// Validate the provider's configuration.
func (provider *AlertProvider) Validate() error {
	registeredGroups := make(map[string]bool)
	if provider.Overrides != nil {
		for _, override := range provider.Overrides {
			if isAlreadyRegistered := registeredGroups[override.Group]; isAlreadyRegistered || override.Group == "" {
				return ErrDuplicateGroupOverride
			}
			registeredGroups[override.Group] = true
		}
	}
	return provider.DefaultConfig.Validate()
}

// Send an alert using the Faraz SMS provider.
func (provider *AlertProvider) Send(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) error {
	cfg, err := provider.GetConfig(ep.Group, alert)
	if err != nil {
		return err
	}
	message := provider.buildMessage(ep, alert, resolved)
	return provider.sendSMS(cfg, message)
}

func (provider *AlertProvider) sendSMS(cfg *Config, message string) error {
	numberFormat := cfg.NumberFormat
	if numberFormat == "" {
		numberFormat = defaultNumberFormat
	}
	payload := smsRequest{
		Text:         message,
		Recipients:   cfg.Recipients,
		LineNumber:   cfg.LineNumber,
		NumberFormat: numberFormat,
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodPost, defaultAPIURL, bytes.NewBuffer(payloadBytes))
	if err != nil {
		return err
	}
	request.Header.Set("Api-Key", cfg.APIKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := client.GetHTTPClient(nil).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode >= 400 {
		return fmt.Errorf("call to farazsms alert returned status code %d: %s", response.StatusCode, string(body))
	}
	if len(body) > 0 {
		var apiResp smsResponse
		if err := json.Unmarshal(body, &apiResp); err == nil && apiResp.Status != "" && apiResp.Status != "success" {
			return fmt.Errorf("farazsms alert returned status %q: %s", apiResp.Status, string(body))
		}
	}
	return nil
}

// buildMessage builds the SMS message content for the alert.
func (provider *AlertProvider) buildMessage(ep *endpoint.Endpoint, alert *alert.Alert, resolved bool) string {
	if resolved {
		return fmt.Sprintf("RESOLVED: %s - %s", ep.DisplayName(), alert.GetDescription())
	}
	return fmt.Sprintf("TRIGGERED: %s - %s", ep.DisplayName(), alert.GetDescription())
}

// GetDefaultAlert returns the provider's default alert configuration.
func (provider *AlertProvider) GetDefaultAlert() *alert.Alert {
	return provider.DefaultAlert
}

// GetConfig returns the configuration for the provider with the overrides applied.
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

// ValidateOverrides validates the alert's provider override and, if present, the group override.
func (provider *AlertProvider) ValidateOverrides(group string, alert *alert.Alert) error {
	_, err := provider.GetConfig(group, alert)
	return err
}
