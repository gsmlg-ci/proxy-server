package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const (
	// AppName is the subdirectory under XDG config dir.
	AppName = "proxy-server"
	// DefaultFileName is the default config filename.
	DefaultFileName = "config.toml"
)

// Config represents the TOML configuration file structure.
type Config struct {
	PAC   PACConfig   `toml:"pac"`
	Proxy ProxyConfig `toml:"proxy"`
	Log   LogConfig   `toml:"log"`
}

// LogConfig configures structured zap logging and lumberjack file rotation.
type LogConfig struct {
	Output     string `toml:"output"`
	Format     string `toml:"format"`
	Level      string `toml:"level"`
	MaxSizeMB  *int   `toml:"max_size_mb"`
	MaxBackups *int   `toml:"max_backups"`
	MaxAgeDays *int   `toml:"max_age_days"`
	Compress   *bool  `toml:"compress"`
}

// PACConfig configures the PAC HTTP server and domain lists.
type PACConfig struct {
	Listen  string `toml:"listen"`
	Proxy   string `toml:"proxy"`
	GFWList string `toml:"gfwlist"`
	Domains string `toml:"domains"`
	Noproxy string `toml:"noproxy"`
}

// ProxyConfig configures the local proxy relay and upstream HTTPS/HTTP proxy.
type ProxyConfig struct {
	Listen     string    `toml:"listen"`
	Upstream   string    `toml:"upstream"`
	Protocol   string    `toml:"protocol"`
	Username   string    `toml:"username"`
	Password   string    `toml:"password"`
	Insecure   *bool     `toml:"insecure"`
	PACRouting *bool     `toml:"pac_routing"`
	Log        LogConfig `toml:"log"`
}

// DefaultPath returns the default XDG config path:
// $XDG_CONFIG_HOME/proxy-server/config.toml or ~/.config/proxy-server/config.toml.
func DefaultPath() (string, error) {
	return defaultPath(os.LookupEnv, os.UserHomeDir, os.UserConfigDir)
}

func defaultPath(
	lookupEnv func(string) (string, bool),
	userHomeDir func() (string, error),
	userConfigDir func() (string, error),
) (string, error) {
	if xdg, ok := lookupEnv("XDG_CONFIG_HOME"); ok && strings.TrimSpace(xdg) != "" {
		return filepath.Join(strings.TrimSpace(xdg), AppName, DefaultFileName), nil
	}
	if home, err := userHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", AppName, DefaultFileName), nil
	}
	dir, err := userConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve config directory: %w", err)
	}
	return filepath.Join(dir, AppName, DefaultFileName), nil
}

// LoadFile reads and parses a TOML configuration file from path.
func LoadFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes TOML configuration bytes, rejecting unknown fields.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// EffectiveUpstream returns the upstream URL with optional username/password merged.
func (p ProxyConfig) EffectiveUpstream() (string, error) {
	raw := strings.TrimSpace(p.Upstream)
	if raw == "" {
		if p.Username != "" || p.Password != "" {
			return "", errors.New("proxy.username or proxy.password specified without proxy.upstream")
		}
		return "", nil
	}

	if p.Username == "" && p.Password == "" {
		return raw, nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse proxy.upstream: %w", err)
	}

	user := p.Username
	pass := p.Password
	if u.User != nil {
		if user == "" {
			user = u.User.Username()
		}
		if pass == "" {
			pass, _ = u.User.Password()
		}
	}
	u.User = url.UserPassword(user, pass)
	return u.String(), nil
}
