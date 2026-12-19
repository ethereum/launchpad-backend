package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/net/http/httpguts"
)

// envPrefix prefixes the environment variable for every setting:
// --beacon-url is LAUNCHPAD_BEACON_URL.
const envPrefix = "LAUNCHPAD"

// commonConfig holds settings shared by every subcommand.
type commonConfig struct {
	Config        string `mapstructure:"config"`
	LogLevel      string `mapstructure:"log-level"`
	MetricsListen string `mapstructure:"metrics-listen"`
	Pprof         bool   `mapstructure:"pprof"`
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
	// DatabaseURL is a read-only Postgres user's URL. Like the indexer's,
	// it holds the password unless PGPASSWORD supplies it. Never log it.
	DatabaseURL      string        `mapstructure:"database-url"`
	DatabaseMaxConns int32         `mapstructure:"database-max-conns"`
	MaxDepositLag    time.Duration `mapstructure:"max-deposit-lag"`
	CORSOrigins      []string      `mapstructure:"cors-origins"`
	MaxIndexLag      uint64        `mapstructure:"max-index-lag"`

	// Network, if set, is checked against the beacon node's chain.
	Network      string `mapstructure:"network"`
	ExecutionURL string `mapstructure:"execution-url"`
	// ExecutionHeaders are like depositIndexerConfig's. Never log them.
	ExecutionHeaders []string      `mapstructure:"execution-header"`
	MaxGapAge        time.Duration `mapstructure:"max-gap-age"`
	MaxGapBlocks     int           `mapstructure:"max-gap-blocks"`
	ExecutionPoll    time.Duration `mapstructure:"execution-poll"`
}

// beaconHeaders parses BeaconHeaders into a header map.
func (c apiConfig) beaconHeaders() (map[string]string, error) {
	return parseHeaders("beacon-header", c.BeaconHeaders)
}

// validate checks the settings that have no usable default.
func (c apiConfig) validate() error {
	if c.StateTimeout <= 0 {
		return errors.New("state-timeout must be positive")
	}
	if c.DatabaseURL == "" {
		return errors.New("database-url is required")
	}
	if c.DatabaseMaxConns < 1 {
		return errors.New("database-max-conns must be at least 1")
	}
	if c.MaxDepositLag <= 0 {
		return errors.New("max-deposit-lag must be positive")
	}
	if len(c.CORSOrigins) == 0 {
		return errors.New(`cors-origins must list at least one origin, or "*"`)
	}
	if c.ExecutionURL == "" {
		return errors.New("execution-url is required")
	}
	if c.MaxGapAge <= 0 {
		return errors.New("max-gap-age must be positive")
	}
	if c.MaxGapBlocks < 1 {
		return errors.New("max-gap-blocks must be at least 1")
	}
	if c.ExecutionPoll <= 0 {
		return errors.New("execution-poll must be positive")
	}
	if _, err := parseHeaders("execution-header", c.ExecutionHeaders); err != nil {
		return err
	}
	_, err := c.beaconHeaders()
	return err
}

// parseHeaders parses the "Name: value" pairs of setting. Errors name the
// position but never quote the input, which may hold a credential.
func parseHeaders(setting string, pairs []string) (map[string]string, error) {
	headers := make(map[string]string, len(pairs))
	for i, pair := range pairs {
		name, value, ok := strings.Cut(pair, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || !httpguts.ValidHeaderFieldName(name) || value == "" || !httpguts.ValidHeaderFieldValue(value) {
			return nil, fmt.Errorf("%s %d: want \"Name: value\" with a non-empty name and value", setting, i+1)
		}
		headers[name] = value
	}
	return headers, nil
}

// depositIndexerConfig holds the settings of the deposit-indexer subcommand.
type depositIndexerConfig struct {
	commonConfig `mapstructure:",squash"`

	Network string `mapstructure:"network"`
	// DatabaseURL holds the password unless PGPASSWORD supplies it. Never
	// log it.
	DatabaseURL      string `mapstructure:"database-url"`
	DatabaseMaxConns int32  `mapstructure:"database-max-conns"`
	ExecutionURL     string `mapstructure:"execution-url"`
	// ExecutionHeaders are "Name: value" headers for the execution node,
	// e.g. an API key. Never log them.
	ExecutionHeaders []string `mapstructure:"execution-header"`
	// ExecutionTimeout bounds each execution node call.
	ExecutionTimeout time.Duration `mapstructure:"execution-timeout"`
	// BeaconURL, if set, is a beacon node to check the network against.
	BeaconURL string `mapstructure:"beacon-url"`
	// BeaconHeaders are like apiConfig's. Never log them.
	BeaconHeaders []string      `mapstructure:"beacon-header"`
	Confirmations uint64        `mapstructure:"confirmations"`
	Rewind        uint64        `mapstructure:"rewind"`
	LogRange      uint64        `mapstructure:"log-range"`
	PollInterval  time.Duration `mapstructure:"poll-interval"`
	// SessionTimeout is how long Postgres keeps the indexer lock once the
	// indexer goes silent.
	SessionTimeout time.Duration `mapstructure:"session-timeout"`

	// Overrides for the network preset. Empty keeps the preset's value.
	ChainID            string `mapstructure:"chain-id"`
	DepositContract    string `mapstructure:"deposit-contract"`
	StartBlock         string `mapstructure:"start-block"`
	GenesisForkVersion string `mapstructure:"genesis-fork-version"`
}

// validate checks the settings that have no usable default.
func (c depositIndexerConfig) validate() error {
	if c.Network == "" && c.BeaconURL == "" {
		return errors.New("network or beacon-url is required")
	}
	if c.DatabaseURL == "" {
		return errors.New("database-url is required")
	}
	// The indexer lock holds one connection for the whole run; migrating
	// and committing need another.
	if c.DatabaseMaxConns < 2 {
		return errors.New("database-max-conns must be at least 2")
	}
	if c.ExecutionURL == "" {
		return errors.New("execution-url is required")
	}
	if c.ExecutionTimeout <= 0 {
		return errors.New("execution-timeout must be positive")
	}
	if c.LogRange == 0 {
		return errors.New("log-range must be at least 1")
	}
	if c.PollInterval <= 0 {
		return errors.New("poll-interval must be positive")
	}
	// The keepalive pings every quarter of it.
	if c.SessionTimeout < 4*time.Second {
		return errors.New("session-timeout must be at least 4s")
	}
	if _, err := parseHeaders("execution-header", c.ExecutionHeaders); err != nil {
		return err
	}
	_, err := parseHeaders("beacon-header", c.BeaconHeaders)
	return err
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
	pf.String("metrics-listen", ":9090", "address for Prometheus /metrics, kept off the public network; empty disables it")
	pf.Bool("pprof", false, "also serve Go's profiles at /debug/pprof/ on metrics-listen")

	root.AddCommand(newAPICmd(api), newDepositIndexerCmd(depositIndexer), &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run:   func(cmd *cobra.Command, _ []string) { cmd.Println(version) },
	})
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
			if err := cfg.validate(); err != nil {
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
	f.String("database-url", "", "Postgres URL for a read-only user (required); prefer LAUNCHPAD_DATABASE_URL, and PGPASSWORD for the password")
	f.Int32("database-max-conns", 2, "most Postgres connections to open; overrides pool_max_conns in database-url")
	f.Duration("max-deposit-lag", 10*time.Minute, "how old the deposit index may be before validator/eth1/{address} returns 503")
	f.Uint64("max-index-lag", 4, "slots the beacon index may trail the wall clock before /readyz returns 503")
	f.StringSlice("cors-origins", []string{"*"}, `origins browsers may call the API from; "*" for any (env: comma-separated)`)
	f.String("network", "", "network preset to check the beacon node's chain against: mainnet or hoodi (optional)")
	f.String("execution-url", "", "execution node JSON-RPC URL, paired with beacon-url, for validator/{pubkeys}/deposits (required)")
	f.StringArray("execution-header", nil, `extra header for execution node requests, "Name: value"; repeatable (env: comma-separated)`)
	f.Duration("max-gap-age", 36*time.Second, "how old the execution head may be before validator/{pubkeys}/deposits returns 503")
	f.Int("max-gap-blocks", 64, "most execution blocks to walk back to the beacon state before validator/{pubkeys}/deposits returns 503")
	f.Duration("execution-poll", 2*time.Second, "how often to poll the execution head for new deposits")
	return cmd
}

func newDepositIndexerCmd(run depositIndexerRunner) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deposit-indexer",
		Short: "Index deposit contract logs into Postgres",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var cfg depositIndexerConfig
			log, err := loadConfig(cmd, &cfg, &cfg.commonConfig)
			if err != nil {
				return err
			}
			if err := cfg.validate(); err != nil {
				return err
			}
			return run(cmd.Context(), log, cfg)
		},
	}
	f := cmd.Flags()
	f.String("network", "", "network preset: mainnet or hoodi (required unless beacon-url is set)")
	f.String("beacon-url", "", "beacon node REST API URL to read and check the chain ID, deposit contract and genesis fork version against (optional)")
	f.StringArray("beacon-header", nil, `extra header for beacon node requests, "Name: value"; repeatable (env: comma-separated)`)
	f.String("database-url", "", "Postgres URL for a read-write user (required); prefer LAUNCHPAD_DATABASE_URL, and PGPASSWORD for the password")
	f.Int32("database-max-conns", 4, "most Postgres connections to open (at least 2); overrides pool_max_conns in database-url")
	f.String("execution-url", "", "execution node JSON-RPC URL (required)")
	f.StringArray("execution-header", nil, `extra header for execution node requests, "Name: value"; repeatable (env: comma-separated)`)
	f.Duration("execution-timeout", 30*time.Second, "longest one execution node call (or batch) may take; a timed-out eth_getLogs halves the range")
	f.Uint64("confirmations", 12, "blocks to stay behind the execution head")
	f.Uint64("rewind", 64, "blocks to delete and re-index after a reorg")
	f.Uint64("log-range", 2000, "most blocks per eth_getLogs call (halved when the node rejects a range)")
	f.Duration("poll-interval", 12*time.Second, "how long to wait when caught up, and after an error")
	f.Duration("session-timeout", time.Minute, "how long Postgres keeps the indexer lock after the indexer goes silent, e.g. its host went down; a standby indexer takes over then (at least 4s)")
	f.String("chain-id", "", "override the preset's chain ID")
	f.String("deposit-contract", "", "override the preset's deposit contract address")
	f.String("start-block", "", "override the preset's first block to index")
	f.String("genesis-fork-version", "", "override the preset's genesis fork version (4 bytes hex)")
	return cmd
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
	if err := v.Unmarshal(dst, viper.DecodeHook(mapstructure.ComposeDecodeHookFunc(
		requireDurationStrings,
		// Viper's defaults, which a custom hook replaces.
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
	))); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	if common.Pprof && common.MetricsListen == "" {
		return nil, errors.New("pprof needs metrics-listen: profiles are only served there")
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

// requireDurationStrings accepts a duration only as a string with a unit,
// like 30s. Viper decodes loosely, so YAML's `state-timeout: 30` would
// otherwise be 30 nanoseconds and `state-timeout: true` 1 nanosecond.
// Flags and environment variables always arrive as strings.
func requireDurationStrings(from, to reflect.Type, data any) (any, error) {
	if to != reflect.TypeFor[time.Duration]() || from.Kind() == reflect.String {
		return data, nil
	}
	return nil, fmt.Errorf("duration %v (%s) is not a string with a unit: write it like 30s or 2m", data, from)
}
