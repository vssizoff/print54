package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Telegram  TelegramConfig  `yaml:"telegram"`
	Storage   StorageConfig   `yaml:"storage"`
	Jobs      JobsConfig      `yaml:"jobs"`
	Devices   DevicesConfig   `yaml:"devices"`
	Database  DatabaseConfig  `yaml:"database"`
	Converter ConverterConfig `yaml:"converter"`

	// Resolved secrets / parsed durations (not in YAML).
	BotToken         string        `yaml:"-"`
	DatabaseURL      string        `yaml:"-"`
	SessionSecret    string        `yaml:"-"`
	PollingTimeout   time.Duration `yaml:"-"`
	RequestTimeout   time.Duration `yaml:"-"`
	ConverterTimeout time.Duration `yaml:"-"`
	MediaGroupQuiet  time.Duration `yaml:"-"`
	Heartbeat        time.Duration `yaml:"-"`
	ConnectionLease  time.Duration `yaml:"-"`
	ReconnectMin     time.Duration `yaml:"-"`
	ReconnectMax     time.Duration `yaml:"-"`
}

type ServerConfig struct {
	ListenAddress     string `yaml:"listen_address"`
	PublicBaseURL     string `yaml:"public_base_url"`
	AllowPlainHTTP    bool   `yaml:"allow_plain_http"`
	RequestTimeout    string `yaml:"request_timeout"`
	SessionSecretEnv  string `yaml:"session_secret_env"`
	MiniAppDir        string `yaml:"miniapp_dir"`
	SessionTTLMinutes int    `yaml:"session_ttl_minutes"`
	InitDataMaxAgeSec int    `yaml:"init_data_max_age_seconds"`
}

type TelegramConfig struct {
	BotTokenEnv    string  `yaml:"bot_token_env"`
	APIBaseURL     string  `yaml:"api_base_url"`
	FileBaseURL    string  `yaml:"file_base_url"`
	AdminIDs       []int64 `yaml:"admin_ids"`
	MiniAppPath    string  `yaml:"mini_app_path"`
	PollingTimeout string  `yaml:"polling_timeout"`
}

type StorageConfig struct {
	Type               string `yaml:"type"`
	Root               string `yaml:"root"`
	MaxSourceFileBytes int64  `yaml:"max_source_file_bytes"`
}

type JobsConfig struct {
	ExpirationDays         int    `yaml:"expiration_days"`
	ExpirationWarningHours int    `yaml:"expiration_warning_hours"`
	HistoryDays            int    `yaml:"history_days"`
	MediaGroupQuietPeriod  string `yaml:"media_group_quiet_period"`
}

type DevicesConfig struct {
	HeartbeatInterval  string `yaml:"heartbeat_interval"`
	ConnectionLease    string `yaml:"connection_lease"`
	ReconnectMin       string `yaml:"reconnect_min"`
	ReconnectMax       string `yaml:"reconnect_max"`
	EnrollmentTTLHours int    `yaml:"enrollment_ttl_hours"`
}

type DatabaseConfig struct {
	URLEnv string `yaml:"url_env"`
}

type ConverterConfig struct {
	Endpoint        string `yaml:"endpoint"`
	Timeout         string `yaml:"timeout"`
	MaxParallelJobs int    `yaml:"max_parallel_jobs"`
}

// Default returns production-ish defaults matching DEPLOYMENT.md.
func Default() Config {
	return Config{
		Server: ServerConfig{
			ListenAddress:     "0.0.0.0:8080",
			PublicBaseURL:     "http://localhost:8080",
			AllowPlainHTTP:    true,
			RequestTimeout:    "60s",
			SessionSecretEnv:  "SESSION_SECRET",
			SessionTTLMinutes: 10,
			InitDataMaxAgeSec: 300,
		},
		Telegram: TelegramConfig{
			BotTokenEnv:    "TELEGRAM_BOT_TOKEN",
			APIBaseURL:     "https://api.telegram.org",
			AdminIDs:       nil,
			MiniAppPath:    "/miniapp/",
			PollingTimeout: "50s",
		},
		Storage: StorageConfig{Type: "filesystem", Root: "/var/lib/print-server/files", MaxSourceFileBytes: 20_000_000},
		Jobs: JobsConfig{
			ExpirationDays:         7,
			ExpirationWarningHours: 24,
			HistoryDays:            90,
			MediaGroupQuietPeriod:  "2s",
		},
		Devices: DevicesConfig{
			HeartbeatInterval:  "15s",
			ConnectionLease:    "45s",
			ReconnectMin:       "1s",
			ReconnectMax:       "60s",
			EnrollmentTTLHours: 24,
		},
		Database:  DatabaseConfig{URLEnv: "DATABASE_URL"},
		Converter: ConverterConfig{Endpoint: "http://converter:8090", Timeout: "120s", MaxParallelJobs: 2},
	}
}

// Load reads YAML config (with ${ENV} expansion), applies defaults, resolves
// env secrets and validates.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read config: %w", err)
		}
		expanded := os.ExpandEnv(string(b))
		if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
			return cfg, fmt.Errorf("parse config: %w", err)
		}
	}
	return cfg.Finalize()
}

// Finalize resolves env vars and parses durations; also use after editing test configs.
func (c Config) Finalize() (Config, error) {
	if c.Telegram.BotTokenEnv != "" {
		c.BotToken = os.Getenv(c.Telegram.BotTokenEnv)
	}
	if c.Database.URLEnv != "" {
		c.DatabaseURL = os.Getenv(c.Database.URLEnv)
	}
	if c.Server.SessionSecretEnv != "" {
		c.SessionSecret = os.Getenv(c.Server.SessionSecretEnv)
	}
	if c.SessionSecret == "" {
		if c.BotToken != "" {
			c.SessionSecret = "derived:" + c.BotToken
		} else {
			c.SessionSecret = "dev-insecure-session-secret"
		}
	}
	var err error
	parse := func(name, val string, def time.Duration) (time.Duration, error) {
		if val == "" {
			return def, nil
		}
		d, e := time.ParseDuration(val)
		if e != nil {
			return 0, fmt.Errorf("%s: %w", name, e)
		}
		return d, nil
	}
	if c.RequestTimeout, err = parse("server.request_timeout", c.Server.RequestTimeout, 60*time.Second); err != nil {
		return c, err
	}
	if c.PollingTimeout, err = parse("telegram.polling_timeout", c.Telegram.PollingTimeout, 50*time.Second); err != nil {
		return c, err
	}
	if c.ConverterTimeout, err = parse("converter.timeout", c.Converter.Timeout, 120*time.Second); err != nil {
		return c, err
	}
	if c.MediaGroupQuiet, err = parse("jobs.media_group_quiet_period", c.Jobs.MediaGroupQuietPeriod, 2*time.Second); err != nil {
		return c, err
	}
	if c.Heartbeat, err = parse("devices.heartbeat_interval", c.Devices.HeartbeatInterval, 15*time.Second); err != nil {
		return c, err
	}
	if c.ConnectionLease, err = parse("devices.connection_lease", c.Devices.ConnectionLease, 45*time.Second); err != nil {
		return c, err
	}
	if c.ReconnectMin, err = parse("devices.reconnect_min", c.Devices.ReconnectMin, time.Second); err != nil {
		return c, err
	}
	if c.ReconnectMax, err = parse("devices.reconnect_max", c.Devices.ReconnectMax, 60*time.Second); err != nil {
		return c, err
	}
	if c.Server.PublicBaseURL != "" {
		u, uerr := url.Parse(c.Server.PublicBaseURL)
		if uerr != nil || u.Scheme == "" || u.Host == "" {
			return c, errors.New("server.public_base_url is invalid")
		}
		if u.Scheme == "http" && !c.Server.AllowPlainHTTP {
			return c, errors.New("server.public_base_url uses http but allow_plain_http is false")
		}
	}
	if c.Storage.Type != "filesystem" {
		return c, fmt.Errorf("unsupported storage.type %q", c.Storage.Type)
	}
	if c.Storage.Root == "" {
		return c, errors.New("storage.root is required")
	}
	if c.Storage.MaxSourceFileBytes <= 0 || c.Storage.MaxSourceFileBytes > 20_000_000 {
		return c, errors.New("storage.max_source_file_bytes must be 1..20000000")
	}
	if c.Telegram.APIBaseURL == "" {
		c.Telegram.APIBaseURL = "https://api.telegram.org"
	}
	c.Telegram.APIBaseURL = strings.TrimRight(c.Telegram.APIBaseURL, "/")
	if c.Telegram.FileBaseURL == "" {
		c.Telegram.FileBaseURL = c.Telegram.APIBaseURL
	}
	c.Telegram.FileBaseURL = strings.TrimRight(c.Telegram.FileBaseURL, "/")
	if c.Telegram.MiniAppPath == "" {
		c.Telegram.MiniAppPath = "/miniapp/"
	}
	if c.Server.SessionTTLMinutes <= 0 {
		c.Server.SessionTTLMinutes = 10
	}
	if c.Server.InitDataMaxAgeSec <= 0 {
		c.Server.InitDataMaxAgeSec = 300
	}
	if c.Jobs.ExpirationDays <= 0 {
		c.Jobs.ExpirationDays = 7
	}
	if c.Jobs.HistoryDays <= 0 {
		c.Jobs.HistoryDays = 90
	}
	return c, nil
}

func (c Config) IsAdmin(id int64) bool {
	for _, a := range c.Telegram.AdminIDs {
		if a == id {
			return true
		}
	}
	return false
}
