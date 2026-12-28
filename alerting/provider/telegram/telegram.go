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
	"strings"
	"unicode"
	"unicode/utf8"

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
	bodyAsJSON, _ := json.Marshal(Body{
		ChatID:    cfg.ID,
		Text:      formatMessage(ep, alert, result, resolved),
		ParseMode: "HTML",
		TopicID:   cfg.TopicID,
	})
	return bodyAsJSON
}

func formatMessage(ep *endpoint.Endpoint, alert *alert.Alert, result *endpoint.Result, resolved bool) string {
	var text strings.Builder
	name := html.EscapeString(ep.DisplayName())
	text.WriteString("⛑ <b>Gatus</b> \n")
	if resolved {
		fmt.Fprintf(&text, "An alert for <b>%s</b> has been resolved:\n—\n    <i>healthcheck passing successfully %d time(s) in a row</i>\n—  ", name, alert.SuccessThreshold)
	} else {
		fmt.Fprintf(&text, "An alert for <b>%s</b> has been triggered:\n—\n    <i>healthcheck failed %d time(s) in a row</i>\n—  ", name, alert.FailureThreshold)
	}
	if description := alert.GetDescription(); description != "" {
		fmt.Fprintf(&text, " \n<b>Description</b> \n%s  \n", formatDescription(description))
	}
	if len(result.ConditionResults) > 0 {
		text.WriteString("\n<b>Condition results</b>\n")
		for _, condition := range result.ConditionResults {
			prefix := "❌"
			if condition.Success {
				prefix = "✅"
			}
			fmt.Fprintf(&text, "%s - <code>%s</code>\n", prefix, html.EscapeString(condition.Condition))
		}
	}
	if !resolved && len(result.Errors) > 0 {
		if len(result.ConditionResults) == 0 {
			text.WriteByte('\n')
		}
		fmt.Fprintf(&text, "<b>Errors</b>\n<pre>%s\n</pre>\n", formatErrors(result.Errors))
	}
	return text.String()
}

const markdownMarkers = "*_`["

// formatDescription translates the non-nesting Markdown supported by Telegram.
// https://core.telegram.org/bots/api#markdown-style
func formatDescription(description string) string {
	var out strings.Builder
	text := html.EscapeString(description)
	for {
		i := markerIndex(text, markdownMarkers+"\\")
		if i < 0 {
			out.WriteString(text)
			return out.String()
		}
		out.WriteString(text[:i])
		entity, rest := formatEntity(text[i:])
		out.WriteString(entity)
		text = rest
	}
}

func formatEntity(text string) (string, string) {
	switch text[0] {
	case '\\':
		if len(text) > 1 && strings.IndexByte(markdownMarkers, text[1]) >= 0 {
			return text[1:2], text[2:]
		}
		return text[:1], text[1:]
	case '*', '_':
		body := text[1:]
		end := markerIndex(body, text[:1])
		if end < 0 {
			return text[:1], body
		}
		content, rest := body[:end], body[end+1:]
		if text[0] == '*' {
			return "<b>" + content + "</b>", rest
		}
		return "<i>" + content + "</i>", rest
	default:
		return formatLinkOrCode(text)
	}
}

// Search for any opening marker or a single closing emphasis marker.
func markerIndex(text, markers string) int {
	closing := markers == "*" || markers == "_"
	alnum := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	for start := 0; ; {
		i := strings.IndexAny(text[start:], markers)
		if i < 0 || (closing && splitsLinkOrCode(text[start:], i)) {
			return -1
		}
		i += start
		if text[i] != '_' {
			return i
		}
		// Keep underscores in identifiers like disk_usage literal.
		left, _ := utf8.DecodeLastRuneInString(text[:i])
		right, _ := utf8.DecodeRuneInString(text[i+1:])
		if !alnum(left) || !alnum(right) {
			return i
		}
		start = i + 1
	}
}

// A delimiter inside a link or code span cannot close emphasis.
func splitsLinkOrCode(text string, end int) bool {
	pos := 0
	for pos < end {
		i := strings.IndexAny(text[pos:end], "[`")
		if i < 0 {
			return false
		}
		_, rest := formatLinkOrCode(text[pos+i:])
		pos = len(text) - len(rest)
	}
	return pos > end
}

func formatLinkOrCode(text string) (string, string) {
	if text[0] == '[' {
		text = text[1:]
		end := strings.IndexAny(text, "[]")
		if end < 0 || text[end] != ']' {
			return "[", text
		}
		label, rest := text[:end], text[end+1:]
		if label == "" {
			return "", rest
		}
		href, ok := label, true // Telegram treats [url] as [url](url).
		if strings.HasPrefix(rest, "(") {
			href, rest, ok = strings.Cut(rest[1:], ")")
		}
		if !ok {
			return "[", text
		}
		return `<a href="` + href + `">` + label + "</a>", rest
	}
	marker := "`"
	if strings.HasPrefix(text, "```") {
		marker = "```"
	}
	code, rest, ok := strings.Cut(text[len(marker):], marker)
	if !ok {
		return marker, text[len(marker):]
	}
	if marker == "```" {
		return formatPre(code), rest
	}
	return "<code>" + code + "</code>", rest
}

func formatPre(code string) string {
	var lang string
	if i := strings.IndexAny(code, " \t\r\n`"); i >= 0 && code[i] != '`' {
		lang, code = code[:i], code[i:]
	}
	// Skip exactly one opening line break, preserving intentional blank lines.
	switch {
	case strings.HasPrefix(code, "\r\n"), strings.HasPrefix(code, "\n\r"):
		code = code[2:]
	case strings.HasPrefix(code, "\r"), strings.HasPrefix(code, "\n"):
		code = code[1:]
	}
	if lang != "" {
		return `<pre><code class="language-` + lang + `">` + code + "</code></pre>"
	}
	return "<pre>" + code + "</pre>"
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
