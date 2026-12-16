package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loadAPIConfig runs the api subcommand with args and returns the config
// it would have started with.
func loadAPIConfig(t *testing.T, args ...string) (apiConfig, error) {
	t.Helper()
	var got apiConfig
	cmd := newRootCmd(
		func(_ context.Context, _ *slog.Logger, cfg apiConfig) error { got = cfg; return nil },
		func(context.Context, *slog.Logger, depositIndexerConfig) error { return nil },
	)
	cmd.SetArgs(append([]string{"api"}, args...))
	err := cmd.ExecuteContext(context.Background())
	return got, err
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const fileConfig = `
listen: ":9000"
beacon-url: http://file:5052
state-timeout: 30s
log-level: warn
`

func TestDefaults(t *testing.T) {
	cfg, err := loadAPIConfig(t)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8080" || cfg.BeaconURL != "http://localhost:5052" || cfg.StateTimeout != 2*time.Minute || cfg.LogLevel != "info" {
		t.Errorf("defaults: %+v", cfg)
	}
}

func TestConfigFile(t *testing.T) {
	cfg, err := loadAPIConfig(t, "--config", writeConfig(t, fileConfig))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":9000" || cfg.BeaconURL != "http://file:5052" || cfg.StateTimeout != 30*time.Second || cfg.LogLevel != "warn" {
		t.Errorf("from file: %+v", cfg)
	}
}

func TestPriorityFlagOverEnvOverFile(t *testing.T) {
	path := writeConfig(t, fileConfig)
	t.Setenv("LAUNCHPAD_CONFIG", path)
	t.Setenv("LAUNCHPAD_BEACON_URL", "http://env:5052")
	t.Setenv("LAUNCHPAD_STATE_TIMEOUT", "45s")

	cfg, err := loadAPIConfig(t, "--state-timeout", "1m")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Config != path {
		t.Errorf("config path %q, want %q from LAUNCHPAD_CONFIG", cfg.Config, path)
	}
	if cfg.Listen != ":9000" {
		t.Errorf("listen %q, want file value", cfg.Listen)
	}
	if cfg.BeaconURL != "http://env:5052" {
		t.Errorf("beacon-url %q, want env over file", cfg.BeaconURL)
	}
	if cfg.StateTimeout != time.Minute {
		t.Errorf("state-timeout %s, want flag over env and file", cfg.StateTimeout)
	}
}

func TestConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"missing file", []string{"--config", filepath.Join(t.TempDir(), "nope.yaml")}, nil, "read config file"},
		{"bad duration in file", []string{"--config", writeConfig(t, "state-timeout: soon\n")}, nil, "parse config"},
		{"bad log level in env", nil, map[string]string{"LAUNCHPAD_LOG_LEVEL": "loud"}, "log-level"},
		{"unknown flag", []string{"--nope"}, nil, "unknown flag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			_, err := loadAPIConfig(t, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want it to mention %q", err, tt.want)
			}
		})
	}
}
