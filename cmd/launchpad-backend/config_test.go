package main

import (
	"context"
	"fmt"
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
	// database-url and execution-url are required: supply them unless the
	// test set its own.
	if _, ok := os.LookupEnv("LAUNCHPAD_DATABASE_URL"); !ok {
		t.Setenv("LAUNCHPAD_DATABASE_URL", "postgres://api@db/launchpad")
	}
	if _, ok := os.LookupEnv("LAUNCHPAD_EXECUTION_URL"); !ok {
		t.Setenv("LAUNCHPAD_EXECUTION_URL", "http://el:8545")
	}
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
	if cfg.Listen != ":8080" || cfg.BeaconURL != "http://localhost:5052" || cfg.StateTimeout != 2*time.Minute || cfg.LogLevel != "info" ||
		cfg.DatabaseURL != "postgres://api@db/launchpad" || cfg.DatabaseMaxConns != 2 || cfg.MaxDepositLag != 10*time.Minute ||
		fmt.Sprint(cfg.CORSOrigins) != "[*]" || cfg.MaxIndexLag != 4 || cfg.Network != "" || cfg.ExecutionURL != "http://el:8545" ||
		cfg.MaxGapAge != 36*time.Second || cfg.MaxGapBlocks != 64 || cfg.ExecutionPoll != 2*time.Second {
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
		{"unitless duration in file", []string{"--config", writeConfig(t, "state-timeout: 30\n")}, nil, "not a string with a unit"},
		{"unitless float duration in file", []string{"--config", writeConfig(t, "max-gap-age: 1.5\n")}, nil, "not a string with a unit"},
		{"bool duration in file", []string{"--config", writeConfig(t, "state-timeout: true\n")}, nil, "not a string with a unit"},
		{"list duration in file", []string{"--config", writeConfig(t, "state-timeout: [30s]\n")}, nil, "not a string with a unit"},
		{"unitless duration in env", nil, map[string]string{"LAUNCHPAD_STATE_TIMEOUT": "30"}, "parse config"},
		{"zero state timeout", []string{"--state-timeout", "0s"}, nil, "state-timeout must be positive"},
		{"negative state timeout in file", []string{"--config", writeConfig(t, "state-timeout: -1m\n")}, nil, "state-timeout must be positive"},
		{"bad log level in env", nil, map[string]string{"LAUNCHPAD_LOG_LEVEL": "loud"}, "log-level"},
		{"pprof without metrics", []string{"--pprof", "--metrics-listen", ""}, nil, "pprof needs metrics-listen"},
		{"unknown flag", []string{"--nope"}, nil, "unknown flag"},
		{"no database", nil, map[string]string{"LAUNCHPAD_DATABASE_URL": ""}, "database-url is required"},
		{"no connections", []string{"--database-max-conns", "0"}, nil, "database-max-conns must be at least 1"},
		{"zero deposit lag", []string{"--max-deposit-lag", "0s"}, nil, "max-deposit-lag must be positive"},
		{"no cors origins", []string{"--cors-origins", ""}, nil, "cors-origins must list"},
		{"no execution node", nil, map[string]string{"LAUNCHPAD_EXECUTION_URL": ""}, "execution-url is required"},
		{"zero gap age", []string{"--max-gap-age", "0s"}, nil, "max-gap-age must be positive"},
		{"no gap blocks", []string{"--max-gap-blocks", "0"}, nil, "max-gap-blocks must be at least 1"},
		{"zero execution poll", []string{"--execution-poll", "0s"}, nil, "execution-poll must be positive"},
		{"bad execution header", []string{"--execution-header", "nocolon"}, nil, "execution-header 1"},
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

func TestBeaconHeaders(t *testing.T) {
	want := map[string]string{"X-API-KEY": "secret", "X-Other": "a:b"}
	check := func(t *testing.T, cfg apiConfig, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got, err := cfg.beaconHeaders()
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("headers %v, want %v", got, want)
		}
	}
	t.Run("flags", func(t *testing.T) {
		cfg, err := loadAPIConfig(t, "--beacon-header", "X-API-KEY: secret", "--beacon-header", "X-Other:a:b")
		check(t, cfg, err)
	})
	t.Run("env", func(t *testing.T) {
		t.Setenv("LAUNCHPAD_BEACON_HEADER", "X-API-KEY: secret,X-Other: a:b")
		cfg, err := loadAPIConfig(t)
		check(t, cfg, err)
	})
	t.Run("file", func(t *testing.T) {
		cfg, err := loadAPIConfig(t, "--config", writeConfig(t, "beacon-header:\n  - \"X-API-KEY: secret\"\n  - \"X-Other: a:b\"\n"))
		check(t, cfg, err)
	})
	t.Run("none", func(t *testing.T) {
		cfg, err := loadAPIConfig(t)
		if err != nil || len(cfg.BeaconHeaders) != 0 {
			t.Errorf("default headers %v, err %v", cfg.BeaconHeaders, err)
		}
	})
}

func TestCORSOriginsFromEnv(t *testing.T) {
	t.Setenv("LAUNCHPAD_CORS_ORIGINS", "https://a.example,https://b.example")
	cfg, err := loadAPIConfig(t)
	if err != nil || fmt.Sprint(cfg.CORSOrigins) != "[https://a.example https://b.example]" {
		t.Errorf("cors-origins %v, err %v", cfg.CORSOrigins, err)
	}
}

func TestBadBeaconHeaderIsNotEchoed(t *testing.T) {
	for _, h := range []string{"no-colon-secret", ": secret", "X-API-KEY:", "Bad Name: secret", "X(Key): secret", "X-API-KEY: sec\x00ret", "X-API-KEY: sec\x7fret"} {
		_, err := loadAPIConfig(t, "--beacon-header", h)
		if err == nil || !strings.Contains(err.Error(), "beacon-header 1") {
			t.Errorf("%q: error %v, want a beacon-header error", h, err)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: error echoes the value: %v", h, err)
		}
	}
}

// loadIndexerConfig runs the deposit-indexer subcommand with args and
// returns the config it would have started with.
func loadIndexerConfig(t *testing.T, args ...string) (depositIndexerConfig, error) {
	t.Helper()
	var got depositIndexerConfig
	cmd := newRootCmd(
		func(context.Context, *slog.Logger, apiConfig) error { return nil },
		func(_ context.Context, _ *slog.Logger, cfg depositIndexerConfig) error { got = cfg; return nil },
	)
	cmd.SetArgs(append([]string{"deposit-indexer"}, args...))
	err := cmd.ExecuteContext(context.Background())
	return got, err
}

func TestDepositIndexerConfig(t *testing.T) {
	t.Setenv("LAUNCHPAD_DATABASE_URL", "postgres://indexer@db/launchpad")
	t.Setenv("LAUNCHPAD_EXECUTION_HEADER", "X-API-Key: secret")
	cfg, err := loadIndexerConfig(t, "--network", "hoodi", "--execution-url", "http://el:8545", "--start-block", "100")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Network != "hoodi" || cfg.DatabaseURL != "postgres://indexer@db/launchpad" || cfg.ExecutionURL != "http://el:8545" ||
		cfg.StartBlock != "100" || cfg.ChainID != "" {
		t.Errorf("config %+v", cfg)
	}
	if cfg.Confirmations != 12 || cfg.Rewind != 64 || cfg.LogRange != 2000 || cfg.PollInterval != 12*time.Second ||
		cfg.DatabaseMaxConns != 4 || cfg.SessionTimeout != time.Minute || cfg.ExecutionTimeout != 30*time.Second {
		t.Errorf("defaults %+v", cfg)
	}
	if h, err := parseHeaders("execution-header", cfg.ExecutionHeaders); err != nil || h["X-API-Key"] != "secret" {
		t.Errorf("headers %v, %v", h, err)
	}
}

func TestDepositIndexerConfigBeaconWithoutNetwork(t *testing.T) {
	t.Setenv("LAUNCHPAD_BEACON_HEADER", "X-API-KEY: secret")
	cfg, err := loadIndexerConfig(t, "--beacon-url", "http://cl:5052", "--database-url", "postgres://x", "--execution-url", "http://el")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Network != "" || cfg.BeaconURL != "http://cl:5052" {
		t.Errorf("config %+v", cfg)
	}
	if h, err := parseHeaders("beacon-header", cfg.BeaconHeaders); err != nil || h["X-API-KEY"] != "secret" {
		t.Errorf("headers %v, %v", h, err)
	}
}

func TestDepositIndexerConfigErrors(t *testing.T) {
	ok := []string{"--network", "mainnet", "--database-url", "postgres://x", "--execution-url", "http://el"}
	tests := []struct {
		name string
		drop string
		add  []string
		want string
	}{
		{"no network or beacon", "--network", nil, "network or beacon-url is required"},
		{"no database", "--database-url", nil, "database-url is required"},
		{"bad beacon header", "", []string{"--beacon-header", "secret"}, "beacon-header 1"},
		{"no execution url", "--execution-url", nil, "execution-url is required"},
		{"one connection", "", []string{"--database-max-conns", "1"}, "database-max-conns must be at least 2"},
		{"short session timeout", "", []string{"--session-timeout", "1s"}, "session-timeout must be at least 4s"},
		{"zero log range", "", []string{"--log-range", "0"}, "log-range"},
		{"zero execution timeout", "", []string{"--execution-timeout", "0s"}, "execution-timeout must be positive"},
		{"bad header", "", []string{"--execution-header", "secret"}, "execution-header 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var args []string
			for i := 0; i < len(ok); i += 2 {
				if ok[i] != tt.drop {
					args = append(args, ok[i], ok[i+1])
				}
			}
			_, err := loadIndexerConfig(t, append(args, tt.add...)...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("error echoes a header value: %v", err)
			}
		})
	}
}

func TestVersion(t *testing.T) {
	var out strings.Builder
	cmd := newRootCmd(nil, nil)
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != version+"\n" {
		t.Fatalf("version printed %q, want %q", got, version+"\n")
	}
}
