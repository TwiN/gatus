package hook2push

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"gopkg.in/yaml.v3"
)

const urlPrefix = "https://hook2push.com/h/"

var (
	ErrInvalidURL             = errors.New("url must be a hook2push endpoint URL (https://hook2push.com/h/<token>)")
	ErrDuplicateGroupOverride = errors.New("duplicate group override")
)

type Config struct {
	URL           string `yaml:"url"`                      // Endpoint URL, which contains the endpoint's token
	Secret        string `yaml:"secret,omitempty"`         // Secret of the endpoint, only needed if the endpoint is secured
	Title         string `yaml:"title,omitempty"`          // Title of the notification. Defaults to "Gatus: <endpoint>"
	Tag           string `yaml:"tag,omitempty"`            // Tag of the notification, which can be switched on and off in the app
	TimeSensitive bool   `yaml:"time-sensitive,omitempty"` // Whether triggered alerts are delivered during a Focus
}

func (cfg *Config) Validate() error {
	if len(strings.TrimPrefix(cfg.URL, urlPrefix)) == 0 || !strings.HasPrefix(cfg.URL, urlPrefix) {
		return ErrInvalidURL
	}
	return nil
}

func (cfg *Config) Merge(override *Config) {
	if len(override.URL) > 0 {
		cfg.URL = override.URL
		// The secret belongs to the endpoint, so it must not be sent to a different one
		cfg.Secret = override.Secret
	}
	if len(override.Secret) > 0 {
		cfg.Secret = override.Secret
	}
	if len(override.Title) > 0 {
		cfg.Title = override.Title
	}
	if len(override.Tag) > 0 {
		cfg.Tag = override.Tag
	}
	if override.TimeSensitive {
		cfg.TimeSensitive = true
	}
}

// AlertProvider is the configuration necessary for sending an alert using hook2push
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
	for _, override := range provider.Overrides {
		if len(override.Group) == 0 || registeredGroups[override.Group] {
			return ErrDuplicateGroupOverride
		}
		registeredGroups[override.Group] = true
	}
	return provider.DefaultConfig.Validate()
}

// Send an alert using the provider
// Reference doc for hook2push: https://hook2push.com/docs
func (provider *AlertProvider) Send(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) error {
	cfg, err := provider.GetConfig(ep.Group, alert)
	if err != nil {
		return err
	}
	buffer := bytes.NewBuffer(provider.buildRequestBody(cfg, ep, alert, result, resolved))
	request, err := http.NewRequest(http.MethodPost, cfg.URL, buffer)
	if err != nil {
		return ErrInvalidURL
	}
	request.Header.Set("Content-Type", "application/json")
	if len(cfg.Secret) > 0 {
		request.Header.Set("Authorization", "Bearer "+cfg.Secret)
	}
	response, err := client.GetHTTPClient(nil).Do(request)
	if err != nil {
		// The URL contains the token of the endpoint, so it must not end up in the logs
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("call to provider alert failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode > 399 {
		body, _ := io.ReadAll(response.Body)
		return fmt.Errorf("call to provider alert returned status code %d: %s", response.StatusCode, string(body))
	}
	return nil
}

type Body struct {
	Title         string `json:"title"`
	Body          string `json:"body"`
	Tag           string `json:"tag,omitempty"`
	TimeSensitive bool   `json:"time_sensitive,omitempty"`
}

// buildRequestBody builds the request body for the provider
func (provider *AlertProvider) buildRequestBody(cfg *Config, ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) []byte {
	var message string
	if resolved {
		message = fmt.Sprintf("An alert for %s has been resolved after passing successfully %d time(s) in a row", ep.DisplayName(), alert.SuccessThreshold)
	} else {
		message = fmt.Sprintf("An alert for %s has been triggered due to having failed %d time(s) in a row", ep.DisplayName(), alert.FailureThreshold)
	}
	if len(alert.GetDescription()) > 0 {
		message += " with the following description: " + alert.GetDescription()
	}
	for _, conditionResult := range result.ConditionResults {
		prefix := "✕"
		if conditionResult.Success {
			prefix = "✓"
		}
		message += fmt.Sprintf("\n%s - %s", prefix, conditionResult.Condition)
	}
	title := "Gatus: " + ep.DisplayName()
	if len(cfg.Title) > 0 {
		title = cfg.Title
	}
	body, _ := json.Marshal(Body{
		Title:         title,
		Body:          message,
		Tag:           cfg.Tag,
		TimeSensitive: cfg.TimeSensitive && !resolved,
	})
	return body
}

// GetDefaultAlert returns the provider's default alert configuration
func (provider *AlertProvider) GetDefaultAlert() *alert.Alert {
	return provider.DefaultAlert
}

// GetConfig returns the configuration for the provider with the overrides applied
func (provider *AlertProvider) GetConfig(group string, alert *alert.Alert) (*Config, error) {
	cfg := provider.DefaultConfig
	// Handle group overrides
	for _, override := range provider.Overrides {
		if group == override.Group {
			cfg.Merge(&override.Config)
			break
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
