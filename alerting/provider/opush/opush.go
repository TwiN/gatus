package opush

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

const (
	DefaultLevel         = "timeSensitive"
	DefaultResolvedLevel = "active"

	maxResponseBodySize = 64 * 1024
)

var (
	ErrPushURLNotSet          = errors.New("push-url not set")
	ErrInvalidPushURL         = errors.New("push-url must be an http or https URL without query or fragment")
	ErrInvalidLevel           = errors.New("level and resolved-level must be one of: active, timeSensitive, passive, critical")
	ErrDuplicateGroupOverride = errors.New("duplicate group override")
)

var validLevels = map[string]bool{
	"active":        true,
	"timeSensitive": true,
	"passive":       true,
	"critical":      true,
}

type Config struct {
	// PushURL is the Opush push URL of a device (https://opu.sh/<push-key>)
	// or of a team channel (https://opu.sh/c/<channel-key>)
	PushURL string `yaml:"push-url"`

	// Title of the notification
	// default: "Gatus: <endpoint>"
	Title string `yaml:"title,omitempty"`

	// Level of triggered alerts: active, timeSensitive, passive or critical
	// default: timeSensitive
	Level string `yaml:"level,omitempty"`

	// Level of resolved alerts: active, timeSensitive, passive or critical
	// default: active
	ResolvedLevel string `yaml:"resolved-level,omitempty"`

	// NotificationGroup groups notifications with the same name together on the device
	NotificationGroup string `yaml:"notification-group,omitempty"`

	// Sound played when the notification arrives
	Sound string `yaml:"sound,omitempty"`

	// URL opened when the notification is tapped
	URL string `yaml:"url,omitempty"`
}

func (cfg *Config) Validate() error {
	if cfg.Level == "" {
		cfg.Level = DefaultLevel
	}
	if cfg.ResolvedLevel == "" {
		cfg.ResolvedLevel = DefaultResolvedLevel
	}
	if cfg.PushURL == "" {
		return ErrPushURLNotSet
	}
	parsedURL, err := url.Parse(cfg.PushURL)
	// ContainsAny also catches a bare trailing "?" or "#", which url.Parse turns into an empty RawQuery or Fragment
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" || parsedURL.RawQuery != "" || parsedURL.Fragment != "" || strings.ContainsAny(cfg.PushURL, "?#") {
		return ErrInvalidPushURL
	}
	if !validLevels[cfg.Level] || !validLevels[cfg.ResolvedLevel] {
		return ErrInvalidLevel
	}
	return nil
}

func (cfg *Config) Merge(override *Config) {
	if len(override.PushURL) > 0 {
		cfg.PushURL = override.PushURL
	}
	if len(override.Title) > 0 {
		cfg.Title = override.Title
	}
	if len(override.Level) > 0 {
		cfg.Level = override.Level
	}
	if len(override.ResolvedLevel) > 0 {
		cfg.ResolvedLevel = override.ResolvedLevel
	}
	if len(override.NotificationGroup) > 0 {
		cfg.NotificationGroup = override.NotificationGroup
	}
	if len(override.Sound) > 0 {
		cfg.Sound = override.Sound
	}
	if len(override.URL) > 0 {
		cfg.URL = override.URL
	}
}

// AlertProvider is the configuration necessary for sending an alert using Opush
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
		if isAlreadyRegistered := registeredGroups[override.Group]; isAlreadyRegistered || override.Group == "" {
			return ErrDuplicateGroupOverride
		}
		registeredGroups[override.Group] = true
	}
	return provider.DefaultConfig.Validate()
}

// Send an alert using the provider
// Reference doc for Opush: https://opu.sh/docs
func (provider *AlertProvider) Send(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) error {
	cfg, err := provider.GetConfig(ep.Group, alert)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodPost, cfg.PushURL, bytes.NewBuffer(provider.buildRequestBody(cfg, ep, alert, result, resolved)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.GetHTTPClient(nil).Do(request)
	if err != nil {
		// The push URL is a credential; keep it out of the error
		var urlError *url.Error
		if errors.As(err, &urlError) {
			return fmt.Errorf("call to Opush alert provider failed: %w", urlError.Err)
		}
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBodySize))
	if err != nil {
		return fmt.Errorf("failed to read response from Opush alert provider: %w", err)
	}
	if response.StatusCode > 399 {
		return fmt.Errorf("call to Opush alert provider returned status code %d: %s", response.StatusCode, string(body))
	}
	// Opush repeats the status in its JSON response
	var responseBody struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &responseBody) == nil && responseBody.Code != 0 && responseBody.Code != http.StatusOK {
		return fmt.Errorf("call to Opush alert provider returned code %d: %s", responseBody.Code, responseBody.Message)
	}
	return nil
}

type Body struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Level string `json:"level"`
	Group string `json:"group,omitempty"`
	Sound string `json:"sound,omitempty"`
	URL   string `json:"url,omitempty"`
}

// buildRequestBody builds the request body for the provider
func (provider *AlertProvider) buildRequestBody(cfg *Config, ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) []byte {
	var message string
	level := cfg.Level
	if resolved {
		level = cfg.ResolvedLevel
		message = fmt.Sprintf("An alert for %s has been resolved after passing successfully %d time(s) in a row", ep.DisplayName(), alert.SuccessThreshold)
	} else {
		message = fmt.Sprintf("An alert for %s has been triggered due to having failed %d time(s) in a row", ep.DisplayName(), alert.FailureThreshold)
	}
	if description := alert.GetDescription(); len(description) > 0 {
		message += " with the following description: " + description
	}
	if result != nil {
		for _, conditionResult := range result.ConditionResults {
			prefix := "❌"
			if conditionResult.Success {
				prefix = "✅"
			}
			message += fmt.Sprintf("\n%s - %s", prefix, conditionResult.Condition)
		}
	}
	title := "Gatus: " + ep.DisplayName()
	if cfg.Title != "" {
		title = cfg.Title
	}
	body, _ := json.Marshal(Body{
		Title: title,
		Body:  message,
		Level: level,
		Group: cfg.NotificationGroup,
		Sound: cfg.Sound,
		URL:   cfg.URL,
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
