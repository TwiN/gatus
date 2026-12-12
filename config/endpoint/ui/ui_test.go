package ui

import (
	"errors"
	"slices"
	"testing"
)

func TestValidateAndSetDefaults(t *testing.T) {
	tests := []struct {
		name    string
		config  *Config
		wantErr error
	}{
		{
			name: "with-valid-config",
			config: &Config{
				Badge: &Badge{
					ResponseTime: &ResponseTime{Thresholds: []int{50, 200, 300, 500, 750}},
				},
			},
			wantErr: nil,
		},
		{
			name: "with-invalid-threshold-length",
			config: &Config{
				Badge: &Badge{
					ResponseTime: &ResponseTime{Thresholds: []int{50, 200, 300, 500}},
				},
			},
			wantErr: ErrInvalidBadgeResponseTimeConfig,
		},
		{
			name: "with-invalid-thresholds-order",
			config: &Config{
				Badge: &Badge{ResponseTime: &ResponseTime{Thresholds: []int{50, 200, 500, 300, 750}}},
			},
			wantErr: ErrInvalidBadgeResponseTimeConfig,
		},
		{
			name:    "with-no-badge-configured", // should give default badge cfg
			config:  &Config{},
			wantErr: nil,
		},
		{
			name:    "with-only-badge-label",
			config:  &Config{Badge: &Badge{Label: "frontend"}},
			wantErr: nil,
		},
		{
			name:    "with-empty-response-time",
			config:  &Config{Badge: &Badge{ResponseTime: &ResponseTime{}}},
			wantErr: ErrInvalidBadgeResponseTimeConfig,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.config.ValidateAndSetDefaults(); !errors.Is(err, tt.wantErr) {
				t.Errorf("Expected error %v, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestValidateAndSetDefaults_BadgeWithOnlyLabel(t *testing.T) {
	t.Parallel()
	config := &Config{Badge: &Badge{Label: "frontend"}}
	if err := config.ValidateAndSetDefaults(); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if config.Badge.Label != "frontend" {
		t.Errorf("expected label to be preserved, got %q", config.Badge.Label)
	}
	if want := GetDefaultConfig().Badge.ResponseTime.Thresholds; !slices.Equal(config.Badge.ResponseTime.Thresholds, want) {
		t.Errorf("expected thresholds %v, got %v", want, config.Badge.ResponseTime.Thresholds)
	}
}
