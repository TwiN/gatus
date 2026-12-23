package teampager

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"unicode/utf8"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"gopkg.in/yaml.v3"
)

var (
	ErrWebhookURLNotSet       = errors.New("webhook-url not set")
	ErrInvalidWebhookURL      = errors.New("webhook-url must be an absolute https URL")
	ErrWebhookKeyNotSet       = errors.New("webhook-key not set")
	ErrDuplicateGroupOverride = errors.New("duplicate group override")
)

// maxMessageBytes caps the message sent to TeamPager, so that an endpoint with a very long description or many
// conditions still produces a page instead of a rejected request
const maxMessageBytes = 64 * 1024

type Config struct {
	WebhookURL string `yaml:"webhook-url"` // TeamPager incoming webhook URL (Organization → Integrations), may include ?scheduleId=
	WebhookKey string `yaml:"webhook-key"` // TeamPager webhook secret, sent in the X-Webhook-Key header
}

func (cfg *Config) Validate() error {
	if len(cfg.WebhookURL) == 0 {
		return ErrWebhookURLNotSet
	}
	if parsedURL, err := url.Parse(cfg.WebhookURL); err != nil || parsedURL.Scheme != "https" || len(parsedURL.Host) == 0 {
		return ErrInvalidWebhookURL
	}
	if len(cfg.WebhookKey) == 0 {
		return ErrWebhookKeyNotSet
	}
	return nil
}

func (cfg *Config) Merge(override *Config) {
	if len(override.WebhookURL) > 0 {
		cfg.WebhookURL = override.WebhookURL
	}
	if len(override.WebhookKey) > 0 {
		cfg.WebhookKey = override.WebhookKey
	}
}

// AlertProvider is the configuration necessary for sending an alert using TeamPager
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
			if isAlreadyRegistered := registeredGroups[override.Group]; isAlreadyRegistered || override.Group == "" {
				return ErrDuplicateGroupOverride
			}
			registeredGroups[override.Group] = true
			// An override may only set some fields, so validate it merged with the default configuration
			cfg := provider.DefaultConfig
			cfg.Merge(&override.Config)
			if err := cfg.Validate(); err != nil {
				return err
			}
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
	body, err := provider.buildRequestBody(ep, alert, result, resolved)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodPost, cfg.WebhookURL, bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Webhook-Key", cfg.WebhookKey)
	response, err := client.GetHTTPClient(nil).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		body, _ := io.ReadAll(response.Body)
		return fmt.Errorf("call to teampager alert returned status code %d: %s", response.StatusCode, string(body))
	}
	return nil
}

type Body struct {
	Summary  string `json:"summary"`
	Message  string `json:"message"`
	DedupKey string `json:"dedupKey"`
	Status   string `json:"status"`
}

// buildRequestBody builds the request body for the provider
//
// TeamPager opens a page for a "firing" event and resolves the page that has the same dedupKey on a "resolved"
// event, so the dedupKey must be stable for a given endpoint.
func (provider *AlertProvider) buildRequestBody(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) ([]byte, error) {
	var summary, message, status string
	if resolved {
		summary = fmt.Sprintf("RESOLVED: %s", ep.DisplayName())
		message = fmt.Sprintf("An alert for %s has been resolved after passing successfully %d time(s) in a row", ep.DisplayName(), alert.SuccessThreshold)
		status = "resolved"
	} else {
		summary = fmt.Sprintf("TRIGGERED: %s", ep.DisplayName())
		message = fmt.Sprintf("An alert for %s has been triggered due to having failed %d time(s) in a row", ep.DisplayName(), alert.FailureThreshold)
		status = "firing"
	}
	if alertDescription := alert.GetDescription(); len(alertDescription) > 0 {
		message += "\n\nDescription: " + alertDescription
	}
	if len(result.ConditionResults) > 0 {
		message += "\n\nCondition results:\n"
		for _, conditionResult := range result.ConditionResults {
			var prefix string
			if conditionResult.Success {
				prefix = "✓"
			} else {
				prefix = "✗"
			}
			message += fmt.Sprintf("%s %s\n", prefix, conditionResult.Condition)
		}
	}
	body := Body{
		Summary:  summary,
		Message:  truncateMessage(message),
		DedupKey: fmt.Sprintf("gatus-%s", ep.Key()),
		Status:   status,
	}
	bodyAsJSON, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return bodyAsJSON, nil
}

// truncateMessage shortens message to at most maxMessageBytes without splitting a UTF-8 character
func truncateMessage(message string) string {
	if len(message) <= maxMessageBytes {
		return message
	}
	const marker = "\n…"
	cut := maxMessageBytes - len(marker)
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + marker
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
