package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultPath(t *testing.T) {
	// Uses XDG_CONFIG_HOME when set.
	got, err := defaultPath(
		func(k string) (string, bool) {
			if k == "XDG_CONFIG_HOME" {
				return "/tmp/xdg-cfg", true
			}
			return "", false
		},
		func() (string, error) { return "/home/alice", nil },
		func() (string, error) { return "/home/alice/Library/Application Support", nil },
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := filepath.Join("/tmp/xdg-cfg", "pac-server", "config.toml")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Falls back to ~/.config when XDG_CONFIG_HOME is unset.
	got, err = defaultPath(
		func(string) (string, bool) { return "", false },
		func() (string, error) { return "/home/alice", nil },
		func() (string, error) { return "/home/alice/Library/Application Support", nil },
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want = filepath.Join("/home/alice", ".config", "pac-server", "config.toml")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestParse_FullConfig(t *testing.T) {
	raw := `
[pac]
listen = ":8080"
proxy = "PROXY 192.168.1.10:3128"
gfwlist = "/etc/pac/gfwlist.txt"
domains = "/etc/pac/domains.txt"
noproxy = "/etc/pac/noproxy.txt"

[proxy]
listen = ":3128"
upstream = "https://upstream.example.com:443"
protocol = "h3"
username = "alice"
password = "p@ss:word/123"
insecure = true
pac_routing = false
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if cfg.PAC.Listen != ":8080" || cfg.PAC.Proxy != "PROXY 192.168.1.10:3128" {
		t.Fatalf("unexpected PAC config: %+v", cfg.PAC)
	}
	if cfg.PAC.GFWList != "/etc/pac/gfwlist.txt" || cfg.PAC.Domains != "/etc/pac/domains.txt" || cfg.PAC.Noproxy != "/etc/pac/noproxy.txt" {
		t.Fatalf("unexpected PAC file paths: %+v", cfg.PAC)
	}
	if cfg.Proxy.Listen != ":3128" || cfg.Proxy.Protocol != "h3" {
		t.Fatalf("unexpected Proxy.Listen/Protocol: %+v", cfg.Proxy)
	}
	if cfg.Proxy.Insecure == nil || !*cfg.Proxy.Insecure {
		t.Fatalf("expected Proxy.Insecure = true, got %v", cfg.Proxy.Insecure)
	}
	if cfg.Proxy.PACRouting == nil || *cfg.Proxy.PACRouting {
		t.Fatalf("expected Proxy.PACRouting = false, got %v", cfg.Proxy.PACRouting)
	}

	upstream, err := cfg.Proxy.EffectiveUpstream()
	if err != nil {
		t.Fatalf("EffectiveUpstream failed: %v", err)
	}
	want := "https://alice:p%40ss%3Aword%2F123@upstream.example.com:443"
	if upstream != want {
		t.Fatalf("EffectiveUpstream = %q, want %q", upstream, want)
	}
}

func TestParse_UnknownFieldRejected(t *testing.T) {
	raw := `
[proxy]
upstrem = "https://example.com:443"
`
	if _, err := Parse([]byte(raw)); err == nil {
		t.Fatal("expected error for unknown field")
	}
}

func TestProxyConfig_EffectiveUpstreamErrors(t *testing.T) {
	p := ProxyConfig{Username: "alice"}
	if _, err := p.EffectiveUpstream(); err == nil {
		t.Fatal("expected error when username set without upstream")
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	content := `[proxy]
listen = ":8888"
upstream = "https://user:pass@proxy.example.com:443"
insecure = false
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if cfg.Proxy.Listen != ":8888" {
		t.Fatalf("Listen = %q, want :8888", cfg.Proxy.Listen)
	}
	if cfg.Proxy.Insecure == nil || *cfg.Proxy.Insecure {
		t.Fatalf("expected Insecure=false, got %v", cfg.Proxy.Insecure)
	}
}
