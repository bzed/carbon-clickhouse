package carbon

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	rb "github.com/lomik/carbon-clickhouse/helper/RowBinary"
	"github.com/lomik/carbon-clickhouse/helper/config"
	"github.com/lomik/carbon-clickhouse/helper/tags"
	"github.com/lomik/carbon-clickhouse/receiver"
	"github.com/lomik/carbon-clickhouse/uploader"
	"github.com/lomik/zapwriter"
)

const (
	MetricEndpointLocal = "local"
)

type commonConfig struct {
	MetricPrefix   string           `toml:"metric-prefix"`
	MetricInterval *config.Duration `toml:"metric-interval"`
	MetricEndpoint string           `toml:"metric-endpoint"`
	MaxCPU         int              `toml:"max-cpu"`
	Enabled        bool             `toml:"enabled"`
	BlacklistRegex string           `toml:"blacklist-regex"`
}

type udpConfig struct {
	Listen         string           `toml:"listen"`
	Enabled        bool             `toml:"enabled"`
	LogIncomplete  bool             `toml:"log-incomplete"`
	DropFuture     *config.Duration `toml:"drop-future"`
	DropPast       *config.Duration `toml:"drop-past"`
	DropLongerThan uint16           `toml:"drop-longer-than"`
}

type tcpConfig struct {
	Listen         string           `toml:"listen"`
	Enabled        bool             `toml:"enabled"`
	DropFuture     *config.Duration `toml:"drop-future"`
	DropPast       *config.Duration `toml:"drop-past"`
	DropLongerThan uint16           `toml:"drop-longer-than"`
	ReadTimeout    *config.Duration `toml:"read-timeout"`
	MaxConnections int              `toml:"max-connections"`
}

type pickleConfig struct {
	Listen         string           `toml:"listen"`
	Enabled        bool             `toml:"enabled"`
	DropFuture     *config.Duration `toml:"drop-future"`
	DropPast       *config.Duration `toml:"drop-past"`
	DropLongerThan uint16           `toml:"drop-longer-than"`
	MaxConnections int              `toml:"max-connections"`
}

type grpcConfig struct {
	Listen         string           `toml:"listen"`
	Enabled        bool             `toml:"enabled"`
	DropFuture     *config.Duration `toml:"drop-future"`
	DropPast       *config.Duration `toml:"drop-past"`
	DropLongerThan uint16           `toml:"drop-longer-than"`
	// MaxConcurrentStreams caps concurrent HTTP/2 streams per gRPC
	// connection. 0 or unset means the built-in default (256), not
	// "unlimited".
	MaxConcurrentStreams uint32 `toml:"max-concurrent-streams"`
}

type promConfig struct {
	Listen         string           `toml:"listen"`
	Enabled        bool             `toml:"enabled"`
	DropFuture     *config.Duration `toml:"drop-future"`
	DropPast       *config.Duration `toml:"drop-past"`
	DropLongerThan uint16           `toml:"drop-longer-than"`
	// MaxInflightRequests bounds the concurrent HTTP requests one listener
	// serves at once; 0 means receiver.DefaultMaxInflightRequests.
	MaxInflightRequests uint32 `toml:"max-in-flight-requests"`
}

type telegrafHttpJsonConfig struct {
	Listen         string           `toml:"listen"`
	Enabled        bool             `toml:"enabled"`
	DropFuture     *config.Duration `toml:"drop-future"`
	DropPast       *config.Duration `toml:"drop-past"`
	DropLongerThan uint16           `toml:"drop-longer-than"`
	Concat         string           `toml:"concat"`
	// MaxInflightRequests bounds the concurrent HTTP requests one listener
	// serves at once; 0 means receiver.DefaultMaxInflightRequests.
	MaxInflightRequests uint32 `toml:"max-in-flight-requests"`
}

type pprofConfig struct {
	Listen  string `toml:"listen"`
	Enabled bool   `toml:"enabled"`
}

type dataConfig struct {
	Path         string                    `toml:"path"`
	ChunkMaxSize config.Size               `toml:"chunk-max-size"`
	FileInterval *config.Duration          `toml:"chunk-interval"`
	AutoInterval *config.ChunkAutoInterval `toml:"chunk-auto-interval"`
	CompAlgo     *config.Compression       `toml:"compression"`
	CompLevel    int                       `toml:"compression-level"`
	UTCDate      bool                      `toml:"utc-date"`
	MaxSize      config.Size               `toml:"max-size"`
	MinFree      config.Size               `toml:"min-free"`
}

// Config ...
type Config struct {
	Common           commonConfig                `toml:"common"`
	Data             dataConfig                  `toml:"data"`
	Upload           map[string]*uploader.Config `toml:"upload"`
	Udp              udpConfig                   `toml:"udp"`
	Tcp              tcpConfig                   `toml:"tcp"`
	Pickle           pickleConfig                `toml:"pickle"`
	Grpc             grpcConfig                  `toml:"grpc"`
	Prometheus       promConfig                  `toml:"prometheus"`
	TelegrafHttpJson telegrafHttpJsonConfig      `toml:"telegraf_http_json"`
	Pprof            pprofConfig                 `toml:"pprof"`
	Logging          []zapwriter.Config          `toml:"logging"`
	TagDesc          tags.TagConfig              `toml:"convert_to_tagged"`
	// Insecure options found while parsing the uploader [tls] sections, each
	// prefixed with the upload it came from. They are collected instead of
	// logged because the config is parsed before zapwriter.ApplyConfig
	// installs the real logger, and -check-config never installs one: main
	// reports them once the logger is up (and prints them for -check-config).
	TLSWarnings []string `toml:"-"`
}

// NewConfig ...
func NewConfig() *Config {
	cfg := &Config{
		Common: commonConfig{
			MetricPrefix: "carbon.agents.{host}",
			MetricInterval: &config.Duration{
				Duration: time.Minute,
			},
			MetricEndpoint: MetricEndpointLocal,
			MaxCPU:         1,
			Enabled:        true,
		},
		Logging: nil,
		Data: dataConfig{
			Path: "/data/carbon-clickhouse/",
			FileInterval: &config.Duration{
				Duration: time.Second,
			},
			AutoInterval: config.NewChunkAutoInterval(),
			CompAlgo:     &config.Compression{CompAlgo: config.CompAlgoNone},
			CompLevel:    0,
			MaxSize:      0,       // 0 = unlimited spool
			MinFree:      1 << 30, // keep at least 1g free on the spool partition
		},
		Udp: udpConfig{
			Listen:         ":2003",
			Enabled:        true,
			LogIncomplete:  false,
			DropFuture:     &config.Duration{},
			DropPast:       &config.Duration{},
			DropLongerThan: 0,
		},
		Tcp: tcpConfig{
			Listen:         ":2003",
			Enabled:        true,
			DropFuture:     &config.Duration{},
			DropPast:       &config.Duration{},
			DropLongerThan: 0,
			ReadTimeout: &config.Duration{
				Duration: 120 * time.Second,
			},
			MaxConnections: 1024,
		},
		Pickle: pickleConfig{
			Listen:         ":2004",
			Enabled:        true,
			DropFuture:     &config.Duration{},
			DropPast:       &config.Duration{},
			DropLongerThan: 0,
			MaxConnections: 1024,
		},
		Grpc: grpcConfig{
			Listen:               ":2005",
			Enabled:              false,
			DropFuture:           &config.Duration{},
			DropPast:             &config.Duration{},
			DropLongerThan:       0,
			MaxConcurrentStreams: 256,
		},
		Prometheus: promConfig{
			Listen:              ":2006",
			Enabled:             false,
			DropFuture:          &config.Duration{},
			DropPast:            &config.Duration{},
			DropLongerThan:      0,
			MaxInflightRequests: receiver.DefaultMaxInflightRequests,
		},
		TelegrafHttpJson: telegrafHttpJsonConfig{
			Listen:              ":2007",
			Enabled:             false,
			DropFuture:          &config.Duration{},
			DropPast:            &config.Duration{},
			DropLongerThan:      0,
			Concat:              "_",
			MaxInflightRequests: receiver.DefaultMaxInflightRequests,
		},
		Pprof: pprofConfig{
			Listen:  "localhost:7007",
			Enabled: false,
		},
		TagDesc: tags.TagConfig{
			Enabled: false,
		},
	}

	return cfg
}

func NewLoggingConfig() zapwriter.Config {
	cfg := zapwriter.NewConfig()
	cfg.File = "/var/log/carbon-clickhouse/carbon-clickhouse.log"
	return cfg
}

// DefaultConfigTOML renders the built-in default configuration as TOML.
func DefaultConfigTOML() ([]byte, error) {
	cfg := NewConfig()
	buf := new(bytes.Buffer)

	if cfg.Logging == nil {
		cfg.Logging = make([]zapwriter.Config, 0)
	}

	if len(cfg.Logging) == 0 {
		cfg.Logging = append(cfg.Logging, NewLoggingConfig())
	}

	dedupToken := true

	cfg.Upload = map[string]*uploader.Config{
		"graphite": {
			Type: "points",
			Timeout: &config.Duration{
				Duration: time.Minute,
			},
			Threads:                  1,
			TableName:                "graphite",
			URL:                      "http://localhost:8123/",
			MaxFilesPerInsert:        100,
			MaxBytesPerInsert:        config.Size(256 << 20),
			InsertDeduplicationToken: &dedupToken,
		},
		"graphite_index": {
			Type: "index",
			Timeout: &config.Duration{
				Duration: time.Minute,
			},
			CacheTTL: &config.Duration{
				Duration: 12 * time.Hour,
			},
			Threads:                  1,
			TableName:                "graphite_index",
			URL:                      "http://localhost:8123/",
			Date:                     "",
			MaxFilesPerInsert:        100,
			MaxBytesPerInsert:        config.Size(256 << 20),
			InsertDeduplicationToken: &dedupToken,
		},
	}

	encoder := toml.NewEncoder(buf)
	encoder.Indent = ""

	if err := encoder.Encode(cfg); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// PrintConfig ...
func PrintDefaultConfig() error {
	data, err := DefaultConfigTOML()
	if err != nil {
		return err
	}

	fmt.Print(string(data))
	return nil
}

// ReadConfig ...
func ReadConfig(filename string, exactConfig bool) (*Config, error) {
	var err error

	cfg := NewConfig()
	if filename != "" {
		b, err := os.ReadFile(filename)
		if err != nil {
			return nil, err
		}

		body := string(b)

		// @TODO: fix for config starts with [logging]
		body = strings.Replace(body, "\n[logging]\n", "\n[[logging]]\n", -1)

		md, err := toml.Decode(body, cfg)

		if err != nil {
			return nil, err
		}

		if exactConfig {
			undecoded := md.Undecoded()
			if len(undecoded) > 0 {
				return nil, fmt.Errorf("Config file (%s) contains unknown keys: %q", filename, undecoded)
			}
		}
	}

	if cfg.Common.BlacklistRegex != "" {
		if _, err := regexp.Compile(cfg.Common.BlacklistRegex); err != nil {
			return nil, fmt.Errorf("invalid regex in blacklist-regex option: %s", err.Error())
		}
	}

	if cfg.Tcp.MaxConnections < 0 {
		return nil, fmt.Errorf("invalid tcp max-connections: %d (must be >= 0, 0 disables the cap)", cfg.Tcp.MaxConnections)
	}

	if cfg.Pickle.MaxConnections < 0 {
		return nil, fmt.Errorf("invalid pickle max-connections: %d (must be >= 0, 0 disables the cap)", cfg.Pickle.MaxConnections)
	}

	if cfg.Logging == nil {
		cfg.Logging = make([]zapwriter.Config, 0)
	}

	if len(cfg.Logging) == 0 {
		cfg.Logging = append(cfg.Logging, NewLoggingConfig())
	}

	if err = zapwriter.CheckConfig(cfg.Logging, nil); err != nil {
		return nil, err
	}

	for name, u := range cfg.Upload {
		if err := u.Parse(); err != nil {
			return nil, err
		}
		for _, warn := range u.TLSWarnings() {
			cfg.TLSWarnings = append(cfg.TLSWarnings, fmt.Sprintf("upload %q: %s", name, warn))
		}
	}
	sort.Strings(cfg.TLSWarnings)

	if cfg.Data.UTCDate {
		rb.SetUTCDate()
	}

	return cfg, nil
}
