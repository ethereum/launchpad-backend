package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/net/http/httpguts"
)

// envPrefix prefixes the environment variable for every setting:
// --beacon-url is LAUNCHPAD_BEACON_URL.
const envPrefix = "LAUNCHPAD"

// commonConfig holds settings shared by every subcommand.
type commonConfig struct {
	Config   string `mapstructure:"config"`
	LogLevel string `mapstructure:"log-level"`
}

// apiConfig holds the settings of the api subcommand.
type apiConfig struct {
	commonConfig `mapstructure:",squash"`

	Listen       string        `mapstructure:"listen"`
	BeaconURL    string        `mapstructure:"beacon-url"`
	StateTimeout time.Duration `mapstructure:"state-timeout"`
	// BeaconHeaders are extra "Name: value" headers sent to the beacon
	// node, e.g. an API key. Treat the values as credentials: never log them.
	BeaconHeaders []string `mapstructure:"beacon-header"`
}

// beaconHeaders parses BeaconHeaders into a header map.
func (c apiConfig) beaconHeaders() (map[string]string, error) {
	return parseHeaders(c.BeaconHeaders)
}

// parseHeaders parses "Name: value" pairs. Errors name the position but
// never quote the input, which may hold a credential.
func parseHeaders(pairs []string) (map[string]string, error) {
	headers := make(map[string]string, len(pairs))
	for i, pair := range pairs {
		name, value, ok := strings.Cut(pair, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || !httpguts.ValidHeaderFieldName(name) || value == "" || !httpguts.ValidHeaderFieldValue(value) {
			return nil, fmt.Errorf("beacon-header %d: want \"Name: value\" with a non-empty name and value", i+1)
		}
		headers[name] = value
	}
	return headers, nil
}

// depositIndexerConfig holds the settings of the deposit-indexer subcommand.
type depositIndexerConfig struct {
	commonConfig `mapstructure:",squash"`
}

type (
	apiRunner            func(ctx context.Context, log *slog.Logger, cfg apiConfig) error
	depositIndexerRunner func(ctx context.Context, log *slog.Logger, cfg depositIndexerConfig) error
)

func newRootCmd(api apiRunner, depositIndexer depositIndexerRunner) *cobra.Command {
	root := &cobra.Command{
		Use:           "launchpad-backend",
		Short:         "Serve the Staking Launchpad's beaconcha.in-compatible API",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	pf := root.PersistentFlags()
	pf.String("config", "", "path to a YAML config file (env "+envPrefix+"_CONFIG)")
	pf.String("log-level", "info", "log level: debug, info, warn or error")

	root.AddCommand(newAPICmd(api), newDepositIndexerCmd(depositIndexer))
	return root
}

func newAPICmd(run apiRunner) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "api",
		Short: "Serve the HTTP API, indexing beacon state in memory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var cfg apiConfig
			log, err := loadConfig(cmd, &cfg, &cfg.commonConfig)
			if err != nil {
				return err
			}
			if _, err := cfg.beaconHeaders(); err != nil {
				return err
			}
			return run(cmd.Context(), log, cfg)
		},
	}
	f := cmd.Flags()
	f.String("listen", ":8080", "HTTP listen address")
	f.String("beacon-url", "http://localhost:5052", "beacon node REST API URL")
	f.Duration("state-timeout", 2*time.Minute, "timeout for fetching one beacon state")
	f.StringArray("beacon-header", nil, `extra header for beacon node requests, "Name: value"; repeatable (env: comma-separated)`)
	return cmd
}

func newDepositIndexerCmd(run depositIndexerRunner) *cobra.Command {
	return &cobra.Command{
		Use:   "deposit-indexer",
		Short: "Index deposit contract logs into Postgres",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var cfg depositIndexerConfig
			log, err := loadConfig(cmd, &cfg, &cfg.commonConfig)
			if err != nil {
				return err
			}
			return run(cmd.Context(), log, cfg)
		},
	}
}

// loadConfig fills dst from cmd's flags, LAUNCHPAD_* environment variables
// and the YAML file named by --config, in that order of priority, falling
// back to the flags' defaults. common must point into dst. It returns a
// logger at the configured level.
func loadConfig(cmd *cobra.Command, dst any, common *commonConfig) (*slog.Logger, error) {
	v := viper.New()
	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()
	// Binding the flags also registers every key, which AutomaticEnv
	// needs to find its environment variable.
	if err := v.BindPFlags(cmd.Flags()); err != nil {
		return nil, fmt.Errorf("bind flags: %w", err)
	}
	if err := v.BindPFlags(cmd.InheritedFlags()); err != nil {
		return nil, fmt.Errorf("bind flags: %w", err)
	}

	if path := v.GetString("config"); path != "" {
		v.SetConfigFile(path)
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("read config file: %w", err)
		}
	}
	if err := v.Unmarshal(dst); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(common.LogLevel)); err != nil {
		return nil, fmt.Errorf("log-level: %w", err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if common.Config != "" {
		log.Info("loaded config file", "path", common.Config)
	}
	return log, nil
}
