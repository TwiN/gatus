package telegram

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"gopkg.in/yaml.v3"
)

const ApiURL = "https://api.telegram.org"

var (
	ErrTokenNotSet            = errors.New("token not set")
	ErrIDNotSet               = errors.New("id not set")
	ErrDuplicateGroupOverride = errors.New("duplicate group override")
)

type Config struct {
	Token   string `yaml:"token"`
	ID      string `yaml:"id"`
	TopicID string `yaml:"topic-id,omitempty"`
	ApiUrl  string `yaml:"api-url"`

	ClientConfig *client.Config `yaml:"client,omitempty"`
}

func (cfg *Config) Validate() error {
	if len(cfg.ApiUrl) == 0 {
		cfg.ApiUrl = ApiURL
	}
	if len(cfg.Token) == 0 {
		return ErrTokenNotSet
	}
	if len(cfg.ID) == 0 {
		return ErrIDNotSet
	}
	return nil
}

func (cfg *Config) Merge(override *Config) {
	if override.ClientConfig != nil {
		cfg.ClientConfig = override.ClientConfig
	}
	if len(override.Token) > 0 {
		cfg.Token = override.Token
	}
	if len(override.ID) > 0 {
		cfg.ID = override.ID
	}
	if len(override.TopicID) > 0 {
		cfg.TopicID = override.TopicID
	}
	if len(override.ApiUrl) > 0 {
		cfg.ApiUrl = override.ApiUrl
	}
}

// AlertProvider is the configuration necessary for sending an alert using Telegram
type AlertProvider struct {
	DefaultConfig Config `yaml:",inline"`

	// DefaultAlert is the default alert configuration to use for endpoints with an alert of the appropriate type
	DefaultAlert *alert.Alert `yaml:"default-alert,omitempty"`

	// Overrides is a list of overrides that may be prioritized over the default configuration
	Overrides []*Override `yaml:"overrides,omitempty"`
}

// Override is a configuration that may be prioritized over the default configuration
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
	buffer := bytes.NewBuffer(provider.buildRequestBody(cfg, ep, alert, result, resolved))
	request, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/bot%s/sendMessage", cfg.ApiUrl, cfg.Token), buffer)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.GetHTTPClient(cfg.ClientConfig).Do(request)
	if err != nil {
		return redactTokenFromError(err, cfg.Token)
	}
	defer response.Body.Close()
	if response.StatusCode > 399 {
		body, _ := io.ReadAll(response.Body)
		return fmt.Errorf("call to provider alert returned status code %d: %s", response.StatusCode, string(body))
	}
	return err
}

// redactTokenFromError replaces the bot token in a *url.Error's URL (and its
// message string) so the token is never exposed in log output.
func redactTokenFromError(err error, token string) error {
	if token == "" {
		return err
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL = strings.ReplaceAll(urlErr.URL, token, "<redacted>")
		return urlErr
	}
	return err
}

// maxErrorsLength is the maximum length in bytes of the errors in a message, which keeps the message
// well below Telegram's limit of 4096 characters
const maxErrorsLength = 1500

type Body struct {
	ChatID    string `json:"chat_id"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode"`
	TopicID   string `json:"message_thread_id,omitempty"`
}

// buildRequestBody builds the request body for the provider
func (provider *AlertProvider) buildRequestBody(cfg *Config, ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) []byte {
	var message string
	if resolved {
		message = fmt.Sprintf("An alert for <b>%s</b> has been resolved:\n—\n    <i>healthcheck passing successfully %d time(s) in a row</i>\n—  ", html.EscapeString(ep.DisplayName()), alert.SuccessThreshold)
	} else {
		message = fmt.Sprintf("An alert for <b>%s</b> has been triggered:\n—\n    <i>healthcheck failed %d time(s) in a row</i>\n—  ", html.EscapeString(ep.DisplayName()), alert.FailureThreshold)
	}
	var formattedConditionResults string
	if len(result.ConditionResults) > 0 {
		formattedConditionResults = "\n<b>Condition results</b>\n"
		for _, conditionResult := range result.ConditionResults {
			var prefix string
			if conditionResult.Success {
				prefix = "✅"
			} else {
				prefix = "❌"
			}
			formattedConditionResults += fmt.Sprintf("%s - <code>%s</code>\n", prefix, html.EscapeString(conditionResult.Condition))
		}
	}
	if !resolved && len(result.Errors) > 0 {
		if len(formattedConditionResults) == 0 {
			formattedConditionResults = "\n"
		}
		formattedConditionResults += "<b>Errors</b>\n<pre>" + formatErrors(result.Errors) + "</pre>\n"
	}
	var text string
	if len(alert.GetDescription()) > 0 {
		text = fmt.Sprintf("⛑ <b>Gatus</b> \n%s \n<b>Description</b> \n%s  \n%s", message, formatDescription(alert.GetDescription()), formattedConditionResults)
	} else {
		text = fmt.Sprintf("⛑ <b>Gatus</b> \n%s%s", message, formattedConditionResults)
	}
	bodyAsJSON, _ := json.Marshal(Body{
		ChatID:    cfg.ID,
		Text:      text,
		ParseMode: "HTML",
		TopicID:   cfg.TopicID,
	})
	return bodyAsJSON
}

// legacyMarkdownEntityRegex matches the entities supported by Telegram's legacy Markdown, as well as the
// characters that can be escaped outside of an entity. Entities cannot be nested.
//
// See https://core.telegram.org/bots/api#markdown-style
var legacyMarkdownEntityRegex = regexp.MustCompile("(?s)\\\\[_*`\\[]|```.*?```|`[^`]*`|\\*[^*]*\\*|_[^_]*_|\\[[^]]+]\\([^)]*\\)")

// formatDescription converts an alert description to HTML supported by Telegram.
//
// Descriptions may contain Telegram's legacy Markdown (e.g. links), because messages used to be sent with
// that parse mode. Anything that isn't a complete entity is kept as literal text.
func formatDescription(description string) string {
	// Escaping first is safe, because html.EscapeString neither adds nor removes Markdown characters
	return legacyMarkdownEntityRegex.ReplaceAllStringFunc(html.EscapeString(description), func(entity string) string {
		switch {
		case strings.HasPrefix(entity, "\\"):
			return entity[1:]
		case strings.HasPrefix(entity, "```"):
			return "<pre>" + strings.Trim(entity[3:len(entity)-3], "\n") + "</pre>"
		case strings.HasPrefix(entity, "`"):
			return "<code>" + entity[1:len(entity)-1] + "</code>"
		case strings.HasPrefix(entity, "*"):
			return "<b>" + entity[1:len(entity)-1] + "</b>"
		case strings.HasPrefix(entity, "_"):
			return "<i>" + entity[1:len(entity)-1] + "</i>"
		default:
			text, link, _ := strings.Cut(entity[1:len(entity)-1], "](")
			return fmt.Sprintf("<a href=\"%s\">%s</a>", link, text)
		}
	})
}

// formatErrors joins the errors into text that is safe to put in a pre block.
//
// The errors are truncated before they are escaped, so that an HTML entity is never cut in half. Escaping
// doesn't count towards Telegram's limit, which applies to the message after its entities are parsed.
func formatErrors(errs []string) string {
	formattedErrors := strings.Join(errs, "\n")
	if len(formattedErrors) > maxErrorsLength {
		// The cut may split a multi-byte character, ToValidUTF8 drops the incomplete rest
		formattedErrors = strings.ToValidUTF8(formattedErrors[:maxErrorsLength], "") + "…"
	}
	return html.EscapeString(formattedErrors)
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
