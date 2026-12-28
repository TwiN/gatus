package wxpusher

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config/endpoint"
)

const (
	pushURL         = "https://wxpusher.zjiecode.com/api/send/message/simple-push"
	maxResponseSize = 16 * 1024
)

var (
	validSPT   = regexp.MustCompile(`^SPT_[a-zA-Z0-9_-]+$`)
	validLabel = regexp.MustCompile(`^[\p{L}\p{N}_.-]{1,48}$`)
)

type Config struct {
	SPT   string `yaml:"spt" json:"-"`
	Label string `yaml:"label,omitempty"`
}

func (cfg *Config) Validate() error {
	if !validSPT.MatchString(cfg.SPT) {
		return errors.New("invalid or missing WxPusher SPT")
	}
	if cfg.Label != "" && (!validLabel.MatchString(cfg.Label) || strings.HasPrefix(cfg.Label, "SPT_")) {
		return errors.New("invalid WxPusher label")
	}
	return nil
}

func (cfg *Config) Merge(override *Config) {
	if override.SPT != "" {
		cfg.SPT = override.SPT
	}
	if override.Label != "" {
		cfg.Label = override.Label
	}
}

type AlertProvider struct {
	DefaultConfig Config       `yaml:",inline"`
	DefaultAlert  *alert.Alert `yaml:"default-alert,omitempty"`
	Overrides     []Override   `yaml:"overrides,omitempty"`
}

type Override struct {
	Group  string `yaml:"group"`
	Config `yaml:",inline"`
}

func (provider *AlertProvider) Validate() error {
	if err := provider.DefaultConfig.Validate(); err != nil {
		return err
	}
	groups := make(map[string]bool)
	for _, override := range provider.Overrides {
		if override.Group == "" || groups[override.Group] {
			return errors.New("empty or duplicate WxPusher group")
		}
		groups[override.Group] = true
		// A missing group token must not route alerts to the default recipient.
		if err := override.Config.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (provider *AlertProvider) GetDefaultAlert() *alert.Alert {
	return provider.DefaultAlert
}

func (provider *AlertProvider) GetConfig(group string, a *alert.Alert) (*Config, error) {
	cfg := provider.DefaultConfig
	for _, override := range provider.Overrides {
		if override.Group == group {
			if err := override.Config.Validate(); err != nil {
				return nil, err
			}
			cfg.Merge(&override.Config)
			break
		}
	}
	// Keep recipient credentials in alerting, outside endpoint definitions.
	if a != nil && len(a.ProviderOverride) != 0 {
		label, ok := a.ProviderOverride["label"].(string)
		if !ok || len(a.ProviderOverride) != 1 || label == "" {
			return nil, errors.New("WxPusher provider-override expects only a non-empty label")
		}
		cfg.Label = label
	}
	return &cfg, cfg.Validate()
}

func (provider *AlertProvider) ValidateOverrides(group string, a *alert.Alert) error {
	_, err := provider.GetConfig(group, a)
	return err
}

type status struct {
	Code    int   `json:"code"`
	Success *bool `json:"success"`
}

func (s status) accepted() bool {
	return s.Code == 1000 && (s.Success == nil || *s.Success)
}

// Send leaves endpoint names, URLs, descriptions and check results out of the notification.
func (provider *AlertProvider) Send(ep *endpoint.Endpoint, a *alert.Alert, _ *endpoint.Result, resolved bool) error {
	cfg, err := provider.GetConfig(ep.Group, a)
	if err != nil {
		return err
	}
	message := "Gatus alert triggered"
	if resolved {
		message = "Gatus alert resolved"
	}
	if cfg.Label != "" {
		message += " [" + cfg.Label + "]"
	}
	body, err := json.Marshal(struct {
		SPT         string `json:"spt"`
		Content     string `json:"content"`
		ContentType int    `json:"contentType"`
	}{cfg.SPT, message, 1})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, pushURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Prevent replay of the credential on redirect without changing the shared client.
	httpClient := *client.GetHTTPClient(nil)
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := httpClient.Do(req)
	if err != nil {
		return errors.New("WxPusher request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("WxPusher returned HTTP status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil || len(data) > maxResponseSize {
		return errors.New("failed to read WxPusher response")
	}
	var result struct {
		status
		Data []status `json:"data"`
	}
	if json.Unmarshal(data, &result) != nil || !result.accepted() || len(result.Data) != 1 || !result.Data[0].accepted() {
		return errors.New("WxPusher did not confirm acceptance for the recipient")
	}
	return nil
}
