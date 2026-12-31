package mezon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"gopkg.in/yaml.v3"
)

const (
	maxFieldRunes = 240
	maxJSONBytes  = 3000
)

var (
	ErrWebhookURLNotSet       = errors.New("webhook-url not set")
	ErrDuplicateGroupOverride = errors.New("duplicate group override")
)

type Config struct {
	WebhookURL string `yaml:"webhook-url"`
	Title      string `yaml:"title,omitempty"`
}

func (cfg *Config) Validate() error {
	if len(cfg.WebhookURL) == 0 {
		return ErrWebhookURLNotSet
	}
	return nil
}

func (cfg *Config) Merge(override *Config) {
	if len(override.WebhookURL) > 0 {
		cfg.WebhookURL = override.WebhookURL
	}
	if len(override.Title) > 0 {
		cfg.Title = override.Title
	}
}

// AlertProvider is the configuration necessary for sending an alert using Mezon.
type AlertProvider struct {
	DefaultConfig Config       `yaml:",inline"`
	DefaultAlert  *alert.Alert `yaml:"default-alert,omitempty"`
	Overrides     []Override   `yaml:"overrides,omitempty"`
}

// Override is a case under which the default integration is overridden.
type Override struct {
	Group  string `yaml:"group"`
	Config `yaml:",inline"`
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

// Send an alert using the provider.
func (provider *AlertProvider) Send(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) error {
	cfg, err := provider.GetConfig(ep.Group, alert)
	if err != nil {
		return err
	}
	buffer := bytes.NewBuffer(provider.buildRequestBody(cfg, ep, alert, result, resolved))
	request, err := http.NewRequest(http.MethodPost, cfg.WebhookURL, buffer)
	if err != nil {
		return redactURLFromError(err, cfg.WebhookURL)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.GetHTTPClient(nil).Do(request)
	if err != nil {
		return redactURLFromError(err, cfg.WebhookURL)
	}
	defer response.Body.Close()
	if response.StatusCode > 399 {
		body, _ := io.ReadAll(response.Body)
		return fmt.Errorf("call to provider alert returned status code %d: %s", response.StatusCode, strings.ReplaceAll(string(body), cfg.WebhookURL, "<redacted>"))
	}
	return nil
}

type Body struct {
	Type    string  `json:"type"`
	Message Message `json:"message"`
}

type Message struct {
	Text  string `json:"t"`
	Marks []Mark `json:"mk,omitempty"`
}

type Mark struct {
	Type  string `json:"type"`
	Start int    `json:"s"`
	End   int    `json:"e"`
}

type section struct {
	header string
	lines  []string
}

func (provider *AlertProvider) buildRequestBody(cfg *Config, ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) []byte {
	title := cfg.Title
	if len(title) == 0 {
		title = "Gatus"
	}
	var firstLine, summary string
	if resolved {
		firstLine = "🟢 " + title
		summary = fmt.Sprintf("An alert for %s has been resolved after passing successfully %d time(s) in a row", ep.DisplayName(), alert.SuccessThreshold)
	} else {
		firstLine = "🔴 " + title
		summary = fmt.Sprintf("An alert for %s has been triggered due to having failed %d time(s) in a row", ep.DisplayName(), alert.FailureThreshold)
	}
	text := firstLine + "\n" + summary
	if alertDescription := alert.GetDescription(); len(alertDescription) > 0 {
		text += "\n" + truncateRunes(alertDescription, maxFieldRunes)
	}
	if result != nil {
		var sections []section
		if len(result.ConditionResults) > 0 {
			lines := make([]string, 0, len(result.ConditionResults))
			for _, cr := range result.ConditionResults {
				prefix := "❌"
				if cr.Success {
					prefix = "✅"
				}
				lines = append(lines, fmt.Sprintf("%s %s", prefix, cr.Condition))
			}
			sections = append(sections, section{header: "Condition results:", lines: lines})
		}
		if !resolved && len(result.Errors) > 0 {
			lines := make([]string, 0, len(result.Errors))
			for _, e := range result.Errors {
				lines = append(lines, "- "+truncateRunes(e, maxFieldRunes))
			}
			sections = append(sections, section{header: "Errors:", lines: lines})
		}
		full := false
		omitted := 0
		for _, sec := range sections {
			if full {
				omitted += len(sec.lines)
				continue
			}
			for i, line := range sec.lines {
				var next string
				if i == 0 {
					next = text + "\n" + sec.header + "\n" + line
				} else {
					next = text + "\n" + line
				}
				if jsonStringLen(next) > maxJSONBytes {
					full = true
					omitted += len(sec.lines) - i
					break
				}
				text = next
			}
		}
		if omitted > 0 {
			text += fmt.Sprintf("\n... and %d more", omitted)
		}
	}
	bodyAsJSON, _ := json.Marshal(Body{
		Type: "hook",
		Message: Message{
			Text:  text,
			Marks: []Mark{{Type: "b", Start: 0, End: utf16Len(firstLine)}},
		},
	})
	return bodyAsJSON
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func jsonStringLen(s string) int {
	b, _ := json.Marshal(s)
	return len(b)
}

func redactURLFromError(err error, secretURL string) error {
	if secretURL == "" {
		return err
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		inner := urlErr.Err
		if inner != nil && strings.Contains(inner.Error(), secretURL) {
			inner = errors.New(strings.ReplaceAll(inner.Error(), secretURL, "<redacted>"))
		}
		return &url.Error{
			Op:  urlErr.Op,
			URL: "<redacted>",
			Err: inner,
		}
	}
	if strings.Contains(err.Error(), secretURL) {
		return errors.New(strings.ReplaceAll(err.Error(), secretURL, "<redacted>"))
	}
	return err
}

// GetDefaultAlert returns the provider's default alert configuration.
func (provider *AlertProvider) GetDefaultAlert() *alert.Alert {
	return provider.DefaultAlert
}

// GetConfig returns the configuration for the provider with the overrides applied.
func (provider *AlertProvider) GetConfig(group string, alert *alert.Alert) (*Config, error) {
	cfg := provider.DefaultConfig
	if provider.Overrides != nil {
		for _, override := range provider.Overrides {
			if group == override.Group {
				cfg.Merge(&override.Config)
				break
			}
		}
	}
	if len(alert.ProviderOverride) != 0 {
		overrideConfig := Config{}
		if err := yaml.Unmarshal(alert.ProviderOverrideAsBytes(), &overrideConfig); err != nil {
			return nil, err
		}
		cfg.Merge(&overrideConfig)
	}
	err := cfg.Validate()
	return &cfg, err
}

// ValidateOverrides validates the alert's provider override and, if present, the group override.
func (provider *AlertProvider) ValidateOverrides(group string, alert *alert.Alert) error {
	_, err := provider.GetConfig(group, alert)
	return err
}
