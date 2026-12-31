package main

import (
	"testing"

	"github.com/TwiN/gatus/v5/config"
)

// TestShutdown_StopsCurrentConfig ensures that a graceful shutdown stops the configuration that is currently running,
// and not the one loaded at startup. Before this was fixed, a SIGTERM received after a configuration reload would call
// stop() with the configuration loaded at startup, which meant that resources tied to the reloaded configuration
// (e.g. SSH tunnels) were never closed.
func TestShutdown_StopsCurrentConfig(t *testing.T) {
	initialConfig, reloadedConfig := &config.Config{}, &config.Config{}
	t.Cleanup(func() { setCurrentConfig(nil) })
	// This is what start() does on startup, and again every time the configuration file is reloaded
	setCurrentConfig(initialConfig)
	setCurrentConfig(reloadedConfig)

	var stoppedConfigs []*config.Config
	saved := false
	shutdown(func(cfg *config.Config) {
		if saved {
			t.Error("expected stop to be called before save")
		}
		stoppedConfigs = append(stoppedConfigs, cfg)
	}, func() {
		saved = true
	})
	if len(stoppedConfigs) != 1 {
		t.Fatalf("expected stop to be called once, got %d calls", len(stoppedConfigs))
	}
	if stoppedConfigs[0] == initialConfig {
		t.Error("expected the reloaded configuration to be stopped, but the initial configuration was stopped instead")
	} else if stoppedConfigs[0] != reloadedConfig {
		t.Error("expected the reloaded configuration to be stopped")
	}
	if !saved {
		t.Error("expected save to be called")
	}
}

func TestShutdown_WithoutCurrentConfig(t *testing.T) {
	setCurrentConfig(nil)
	stopped, saved := false, false
	shutdown(func(*config.Config) { stopped = true }, func() { saved = true })
	if stopped {
		t.Error("expected stop not to be called when there is no current configuration")
	}
	if !saved {
		t.Error("expected save to be called even when there is no current configuration")
	}
}
