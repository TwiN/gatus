package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/config"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/config/suite"
	"github.com/TwiN/gatus/v5/storage"
	"github.com/TwiN/gatus/v5/storage/store"
)

// TestInitializeStorageSeedsLastReminderSentOnRestore covers the three restore
// branches in initializeStorage (regular, external, suite). LastReminderSent
// is yaml:"-" and is never persisted, so after a restart it is zero even when
// Triggered is restored from storage. Seeding it to time.Now() is what keeps
// the first post-restart reminder from firing immediately (#1854).
func TestInitializeStorageSeedsLastReminderSentOnRestore(t *testing.T) {
	enabled := true
	newAlert := func() *alert.Alert {
		return &alert.Alert{
			Type:                    alert.TypeCustom,
			Enabled:                 &enabled,
			FailureThreshold:        2,
			SuccessThreshold:        3,
			Triggered:               true,
			MinimumReminderInterval: time.Hour,
		}
	}

	persistedRegular := &endpoint.Endpoint{
		Name:                   "regular",
		URL:                    "https://example.com",
		Alerts:                 []*alert.Alert{newAlert()},
		NumberOfFailuresInARow: 2,
	}
	persistedExternal := &endpoint.ExternalEndpoint{
		Name:                   "external",
		Group:                  "g",
		Token:                  "token",
		Alerts:                 []*alert.Alert{newAlert()},
		NumberOfFailuresInARow: 2,
	}
	persistedSuiteEndpoint := &endpoint.Endpoint{
		Name:                   "suite-ep",
		URL:                    "https://suite.example",
		Alerts:                 []*alert.Alert{newAlert()},
		NumberOfFailuresInARow: 2,
	}

	storageCfg := &storage.Config{Type: storage.TypeSQLite, Path: filepath.Join(t.TempDir(), "gatus.db")}
	if err := storageCfg.ValidateAndSetDefaults(); err != nil {
		t.Fatal(err)
	}
	if err := store.Initialize(storageCfg); err != nil {
		t.Fatal(err)
	}
	if err := store.Get().UpsertTriggeredEndpointAlert(persistedRegular, persistedRegular.Alerts[0]); err != nil {
		t.Fatal(err)
	}
	if err := store.Get().UpsertTriggeredEndpointAlert(persistedExternal.ToEndpoint(), persistedExternal.Alerts[0]); err != nil {
		t.Fatal(err)
	}
	if err := store.Get().UpsertTriggeredEndpointAlert(persistedSuiteEndpoint, persistedSuiteEndpoint.Alerts[0]); err != nil {
		t.Fatal(err)
	}
	store.Get().Close()

	// Fresh objects as after YAML load: Triggered=false, LastReminderSent zero.
	regular := &endpoint.Endpoint{
		Name:   "regular",
		URL:    "https://example.com",
		Alerts: []*alert.Alert{newAlert()},
	}
	regular.Alerts[0].Triggered = false
	ee := &endpoint.ExternalEndpoint{
		Name:   "external",
		Group:  "g",
		Token:  "token",
		Alerts: []*alert.Alert{newAlert()},
	}
	ee.Alerts[0].Triggered = false
	sep := &endpoint.Endpoint{
		Name:   "suite-ep",
		URL:    "https://suite.example",
		Alerts: []*alert.Alert{newAlert()},
	}
	sep.Alerts[0].Triggered = false
	s := &suite.Suite{Name: "suite", Endpoints: []*endpoint.Endpoint{sep}}

	cfg := &config.Config{
		Storage:           storageCfg,
		Endpoints:         []*endpoint.Endpoint{regular},
		ExternalEndpoints: []*endpoint.ExternalEndpoint{ee},
		Suites:            []*suite.Suite{s},
	}
	initializeStorage(cfg)
	t.Cleanup(func() { store.Get().Close() })

	tests := []struct {
		name             string
		triggered        bool
		lastReminderSent time.Time
	}{
		{name: "regular-endpoint", triggered: regular.Alerts[0].Triggered, lastReminderSent: regular.LastReminderSent},
		{name: "external-endpoint", triggered: ee.Alerts[0].Triggered, lastReminderSent: ee.LastReminderSent},
		{name: "suite-endpoint", triggered: sep.Alerts[0].Triggered, lastReminderSent: sep.LastReminderSent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.triggered {
				t.Fatalf("%s: expected Triggered to be restored from storage", tt.name)
			}
			if tt.lastReminderSent.IsZero() {
				t.Fatalf("%s: expected LastReminderSent to be seeded on restore", tt.name)
			}
			if time.Since(tt.lastReminderSent) > time.Minute {
				t.Fatalf("%s: expected LastReminderSent to be seeded to approximately now, got %s", tt.name, tt.lastReminderSent)
			}
		})
	}
}

func TestPreserveLastReminderSentAcrossConfigReload(t *testing.T) {
	enabled := true
	newAlert := func() *alert.Alert {
		return &alert.Alert{
			Type:                    alert.TypeCustom,
			Enabled:                 &enabled,
			FailureThreshold:        2,
			SuccessThreshold:        3,
			Triggered:               true,
			MinimumReminderInterval: 24 * time.Hour,
		}
	}
	freshRegular := func() *endpoint.Endpoint {
		ep := &endpoint.Endpoint{Name: "regular", URL: "https://example.com", Alerts: []*alert.Alert{newAlert()}}
		ep.Alerts[0].Triggered = false
		return ep
	}

	storageCfg := &storage.Config{Type: storage.TypeSQLite, Path: filepath.Join(t.TempDir(), "gatus.db")}
	if err := storageCfg.ValidateAndSetDefaults(); err != nil {
		t.Fatal(err)
	}
	persisted := &endpoint.Endpoint{Name: "regular", URL: "https://example.com", Alerts: []*alert.Alert{newAlert()}, NumberOfFailuresInARow: 2}
	if err := store.Initialize(storageCfg); err != nil {
		t.Fatal(err)
	}
	if err := store.Get().UpsertTriggeredEndpointAlert(persisted, persisted.Alerts[0]); err != nil {
		t.Fatal(err)
	}
	store.Get().Close()

	beforeReload := time.Now().Add(-25 * time.Hour)
	previous := &config.Config{
		Storage:   storageCfg,
		Endpoints: []*endpoint.Endpoint{freshRegular()},
	}
	initializeStorage(previous)
	previous.Endpoints[0].LastReminderSent = beforeReload
	t.Cleanup(func() { store.Get().Close() })

	reloaded := &config.Config{
		Storage:   storageCfg,
		Endpoints: []*endpoint.Endpoint{freshRegular()},
	}
	preserveLastReminderSentAcrossConfigReload(previous, reloaded)
	initializeStorage(reloaded)

	if reloaded.Endpoints[0].LastReminderSent.IsZero() {
		t.Fatal("expected LastReminderSent to be preserved across config reload")
	}
	if reloaded.Endpoints[0].LastReminderSent.Sub(beforeReload).Abs() > time.Second {
		t.Fatalf("expected preserved LastReminderSent %s, got %s", beforeReload, reloaded.Endpoints[0].LastReminderSent)
	}
	if time.Since(reloaded.Endpoints[0].LastReminderSent) < 24*time.Hour {
		t.Fatal("preserved timestamp should still respect minimum-reminder-interval after reload")
	}
}

func TestPreserveLastReminderSentAcrossConfigReload_skipsWhenAlertsChange(t *testing.T) {
	enabled := true
	baseAlert := func() *alert.Alert {
		return &alert.Alert{
			Type:                    alert.TypeCustom,
			Enabled:                 &enabled,
			FailureThreshold:        2,
			SuccessThreshold:        3,
			Triggered:               true,
			MinimumReminderInterval: time.Hour,
		}
	}

	storageCfg := &storage.Config{Type: storage.TypeSQLite, Path: filepath.Join(t.TempDir(), "gatus.db")}
	if err := storageCfg.ValidateAndSetDefaults(); err != nil {
		t.Fatal(err)
	}
	persisted := &endpoint.Endpoint{
		Name: "regular", URL: "https://example.com", Alerts: []*alert.Alert{baseAlert()}, NumberOfFailuresInARow: 2,
	}
	if err := store.Initialize(storageCfg); err != nil {
		t.Fatal(err)
	}
	if err := store.Get().UpsertTriggeredEndpointAlert(persisted, persisted.Alerts[0]); err != nil {
		t.Fatal(err)
	}
	store.Get().Close()

	previous := &config.Config{
		Storage: storageCfg,
		Endpoints: []*endpoint.Endpoint{{
			Name: "regular", URL: "https://example.com", Alerts: []*alert.Alert{baseAlert()},
		}},
	}
	initializeStorage(previous)
	previous.Endpoints[0].LastReminderSent = time.Now().Add(-48 * time.Hour)
	t.Cleanup(func() { store.Get().Close() })

	changedAlert := baseAlert()
	changedAlert.FailureThreshold = 5
	reloaded := &config.Config{
		Storage: storageCfg,
		Endpoints: []*endpoint.Endpoint{{
			Name: "regular", URL: "https://example.com", Alerts: []*alert.Alert{changedAlert},
		}},
	}
	reloaded.Endpoints[0].Alerts[0].Triggered = false

	preserveLastReminderSentAcrossConfigReload(previous, reloaded)
	if !reloaded.Endpoints[0].LastReminderSent.IsZero() {
		t.Fatal("should not preserve LastReminderSent when alert configuration changed")
	}

	initializeStorage(reloaded)
	if reloaded.Endpoints[0].Alerts[0].Triggered {
		t.Fatal("triggered state from the previous alert configuration should not be restored")
	}
	if !reloaded.Endpoints[0].LastReminderSent.IsZero() {
		t.Fatal("LastReminderSent should remain zero when no triggered alert is restored")
	}
}
