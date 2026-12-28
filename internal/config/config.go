package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
)

type Config struct {
	Server     ServerConfig     `toml:"server"`
	DB         DBConfig         `toml:"db"`
	Discord    DiscordConfig    `toml:"discord"`
	LLM        LLMConfig        `toml:"llm"`
	ControlLLM *LLMConfig       `toml:"control_llm"`
	Decypharr  DecypharrConfig  `toml:"decypharr"`
	Jellyfin   JellyfinConfig   `toml:"jellyfin"`
	Sonarr     ArrConfig        `toml:"sonarr"`
	Radarr     ArrConfig        `toml:"radarr"`
	Loki       LokiConfig       `toml:"loki"`
	MediaAgent MediaAgentConfig `toml:"mendarr_agent"`
	Seerr      SeerrConfig      `toml:"seerr"`
	Bazarr     BazarrConfig     `toml:"bazarr"`
	SelfTest   SelfTestConfig   `toml:"selftest"`
}

type ServerConfig struct {
	Addr      string `toml:"addr"`
	BaseURL   string `toml:"base_url"`
	PublicURL string `toml:"public_url"`
}

type DBConfig struct {
	Path string `toml:"path"`
}

type DiscordConfig struct {
	Token   string `toml:"token"`
	GuildID string `toml:"guild_id"`
	OwnerID string `toml:"owner_id"`
}

type LLMConfig struct {
	BaseURL string `toml:"base_url"`
	APIKey  string `toml:"api_key"`
	Model   string `toml:"model"`
}

type DecypharrConfig struct {
	URL      string `toml:"url"`
	APIToken string `toml:"api_token"`
}

type JellyfinConfig struct {
	URL    string `toml:"url"`
	APIKey string `toml:"api_key"`
}

type ArrConfig struct {
	URL           string `toml:"url"`
	APIKey        string `toml:"api_key"`
	WebhookSecret string `toml:"webhook_secret"`
}

type LokiConfig struct {
	URL     string `toml:"url"`
	TLSCert string `toml:"tls_cert"` // path to PEM client cert
	TLSKey  string `toml:"tls_key"`  // path to PEM client key
}

// MediaAgentConfig holds connection details for the mendarr-agent sidecar on minz-media-0.
type MediaAgentConfig struct {
	URL    string `toml:"url"`
	APIKey string `toml:"api_key"`
}

type BazarrConfig struct {
	URL           string `toml:"url"`
	APIKey        string `toml:"api_key"`
	WebhookSecret string `toml:"webhook_secret"`
	ResyncMaxGB   int    `toml:"resync_max_gb"`
}

const (
	defaultResyncMaxGB = 20
	BytesPerGB         = 1 << 30
)

func (c BazarrConfig) ResyncMaxBytes() int64 {
	gb := c.ResyncMaxGB
	if gb <= 0 {
		gb = defaultResyncMaxGB
	}
	return int64(gb) * BytesPerGB
}

type SeerrConfig struct {
	URL           string `toml:"url"`
	APIKey        string `toml:"api_key"`
	WebhookSecret string `toml:"webhook_secret"`
}

// SelfTestConfig optionally seeds or overrides the live-check suite's
// auto-discovered fixtures (see internal/livecheck). Every field is
// optional; discovery fills in whatever is left blank.
type SelfTestConfig struct {
	JellyfinItemID string `toml:"jellyfin_item_id"`
	SeriesTitle    string `toml:"series_title"`
	MovieTitle     string `toml:"movie_title"`
	TorrentName    string `toml:"torrent_name"`
	SamplePath     string `toml:"sample_path"`
}

func Load(path string) (*Config, error) {
	cfg := &Config{
		Server: ServerConfig{
			Addr:    ":8080",
			BaseURL: "/media",
		},
		DB: DBConfig{
			Path: "/var/lib/mendarr/mendarr.db",
		},
	}

	if _, err := toml.DecodeFile(path, cfg); err != nil {
		return nil, fmt.Errorf("decode config %s: %w", path, err)
	}

	if err := validatePublicURL(cfg.Server.PublicURL); err != nil {
		return nil, err
	}

	applyEnvOverrides(cfg)
	applyControlLLMDefaults(cfg)

	return cfg, nil
}

func validatePublicURL(raw string) error {
	if raw == "" {
		return nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("public_url %q: %w", raw, err)
	}

	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("public_url %q: %w", raw, errors.New("must be an absolute http or https URL"))
	}

	if strings.HasSuffix(raw, "/") {
		return fmt.Errorf("public_url %q: %w", raw, errors.New("must not end with a slash"))
	}

	return nil
}

// applyEnvOverrides overlays secrets from environment variables so that
// systemd EnvironmentFile (sops-nix) can inject them without them
// appearing in the world-readable TOML file.
func applyEnvOverrides(cfg *Config) {
	envOverride("MENDARR_DISCORD_TOKEN", &cfg.Discord.Token)
	envOverride("MENDARR_LLM_API_KEY", &cfg.LLM.APIKey)
	envOverride("MENDARR_DECYPHARR_API_TOKEN", &cfg.Decypharr.APIToken)
	envOverride("MENDARR_JELLYFIN_API_KEY", &cfg.Jellyfin.APIKey)
	envOverride("MENDARR_SONARR_API_KEY", &cfg.Sonarr.APIKey)
	envOverride("MENDARR_RADARR_API_KEY", &cfg.Radarr.APIKey)
	envOverride("MENDARR_AGENT_API_KEY", &cfg.MediaAgent.APIKey)
	envOverride("MENDARR_LOKI_TLS_CERT", &cfg.Loki.TLSCert)
	envOverride("MENDARR_LOKI_TLS_KEY", &cfg.Loki.TLSKey)
	envOverride("MENDARR_SEERR_API_KEY", &cfg.Seerr.APIKey)
	envOverride("MENDARR_SEERR_WEBHOOK_SECRET", &cfg.Seerr.WebhookSecret)
	envOverride("MENDARR_SONARR_WEBHOOK_SECRET", &cfg.Sonarr.WebhookSecret)
	envOverride("MENDARR_RADARR_WEBHOOK_SECRET", &cfg.Radarr.WebhookSecret)
	envOverride("MENDARR_BAZARR_API_KEY", &cfg.Bazarr.APIKey)
	envOverride("MENDARR_BAZARR_WEBHOOK_SECRET", &cfg.Bazarr.WebhookSecret)

	if v := os.Getenv("MENDARR_CONTROL_LLM_API_KEY"); v != "" {
		if cfg.ControlLLM == nil {
			cfg.ControlLLM = &LLMConfig{}
		}
		cfg.ControlLLM.APIKey = v
	}
}

// applyControlLLMDefaults fills unset control_llm fields from the main [llm] block.
func applyControlLLMDefaults(cfg *Config) {
	if cfg.ControlLLM == nil {
		return
	}
	if cfg.ControlLLM.BaseURL == "" {
		cfg.ControlLLM.BaseURL = cfg.LLM.BaseURL
	}
	if cfg.ControlLLM.APIKey == "" {
		cfg.ControlLLM.APIKey = cfg.LLM.APIKey
	}
	if cfg.ControlLLM.Model == "" {
		cfg.ControlLLM.Model = cfg.LLM.Model
	}
}

func envOverride(key string, target *string) {
	if v := os.Getenv(key); v != "" {
		*target = v
	}
}
