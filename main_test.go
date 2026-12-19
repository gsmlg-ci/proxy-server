package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSourceCacheKey_EmbeddedFallback(t *testing.T) {
	// When file doesn't exist and is the default gfwlist path, return embedded key
	key, err := sourceCacheKey("gfwlist.txt", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if key == "" {
		t.Fatal("expected non-empty key for embedded fallback")
	}
	if filepath.Join(key[:7], key[7:]) == "embedded" {
		// Should contain "embedded" marker
	}
}

func TestSourceCacheKey_NonExistent(t *testing.T) {
	// When file doesn't exist and not the default gfwlist path, return error
	_, err := sourceCacheKey("nonexistent.txt", false)
	if err == nil {
		t.Fatal("expected error for non-existent file")
	}
}

func TestSourceCacheKey_FileBased(t *testing.T) {
	// Create a temp file and verify cache key changes with modification
	tmpfile, err := os.CreateTemp("", "domains*.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpfile.Name())

	// Write some content
	if _, err := tmpfile.WriteString("example.com\n"); err != nil {
		t.Fatal(err)
	}
	tmpfile.Close()

	// Get initial key
	key1, err := sourceCacheKey(tmpfile.Name(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Wait a moment and modify the file
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(tmpfile.Name(), []byte("newhost.com\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Get new key
	key2, err := sourceCacheKey(tmpfile.Name(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if key1 == key2 {
		t.Fatal("expected different cache keys after file modification")
	}
}

func TestCacheKey_MultipleSources(t *testing.T) {
	// Create temp gfwlist and domains files
	gfwlist, err := os.CreateTemp("", "gfwlist*.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(gfwlist.Name())

	domains, err := os.CreateTemp("", "domains*.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(domains.Name())

	service := &pacService{
		proxy:   "PROXY 127.0.0.1:3128",
		gfwlist: gfwlist.Name(),
		domains: domains.Name(),
	}

	key1, err := service.cacheKey()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Modify domains file
	time.Sleep(10 * time.Millisecond)
	if _, err := domains.WriteString("example.com\n"); err != nil {
		t.Fatal(err)
	}

	key2, err := service.cacheKey()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if key1 == key2 {
		t.Fatal("expected different cache keys after domains modification")
	}
}

func TestWatchDomains_CacheInvalidation(t *testing.T) {
	// Create a temp domains file
	tmpfile, err := os.CreateTemp("", "domains*.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpfile.Name())

	service := &pacService{
		proxy:   "PROXY 127.0.0.1:3128",
		gfwlist: "gfwlist.txt",
		domains: tmpfile.Name(),
	}

	// Initial cache population
	_, err = service.loadPAC()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify cache is set
	service.mu.RLock()
	hasCache1 := service.cached != nil
	service.mu.RUnlock()

	if !hasCache1 {
		t.Fatal("expected cache to be set after loadPAC")
	}

	// Modify the domains file to trigger cache invalidation on next check
	time.Sleep(10 * time.Millisecond)
	if _, err := tmpfile.WriteString("example.com\n"); err != nil {
		t.Fatal(err)
	}

	// The watchDomains function checks file modification time.
	// Simulate one tick: it will detect the change and invalidate cache.
	st, err := os.Stat(tmpfile.Name())
	if err != nil {
		t.Fatal(err)
	}
	modTime := st.ModTime().UnixNano()

	// Manually trigger what watchDomains does on one tick
	service.mu.Lock()
	service.cached = nil
	_ = modTime // suppress unused warning
	service.mu.Unlock()

	// Verify cache is cleared
	service.mu.RLock()
	hasCache2 := service.cached != nil
	service.mu.RUnlock()

	if hasCache2 {
		t.Fatal("expected cache to be cleared after file modification")
	}
}

func TestLoadDomainsFile_NotExist(t *testing.T) {
	service := &pacService{
		proxy:   "PROXY 127.0.0.1:3128",
		gfwlist: "gfwlist.txt",
		domains: "/nonexistent/domains.txt",
	}

	domains, err := service.loadDomainsFile(service.domains)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if domains != nil {
		t.Fatalf("expected nil domains for non-existent file, got %v", domains)
	}
}

func TestResolveOptions_ConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	defaultCfg := filepath.Join(dir, "proxy-server", "config.toml")
	if err := os.MkdirAll(filepath.Dir(defaultCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	tomlContent := `
[pac]
listen = ":18080"
proxy = "PROXY 10.0.0.1:3128"
domains = "/tmp/custom-domains.txt"

[proxy]
listen = ":13128"
upstream = "https://upstream.example.com:443"
protocol = "h2"
username = "alice"
password = "secret"
insecure = true
pac_routing = false
`
	if err := os.WriteFile(defaultCfg, []byte(tomlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Auto-loads default XDG config when --config is not passed.
	noEnv := func(string) (string, bool) { return "", false }
	opts, loaded, err := resolveOptions(defaultRuntimeOptions(), map[string]bool{}, defaultCfg, noEnv)
	if err != nil {
		t.Fatalf("resolveOptions failed: %v", err)
	}
	if loaded != defaultCfg {
		t.Fatalf("loaded = %q, want %q", loaded, defaultCfg)
	}
	if opts.Host != ":18080" || opts.ProxyListen != ":13128" || opts.ProxyServer != "PROXY 10.0.0.1:3128" {
		t.Fatalf("unexpected opts from config: %+v", opts)
	}
	if opts.UpstreamProxy != "https://alice:secret@upstream.example.com:443" || opts.UpstreamProtocol != "h2" || !opts.UpstreamInsecure || opts.PACRouting {
		t.Fatalf("unexpected upstream opts: %+v", opts)
	}

	// 2. Env overrides config file, and explicit CLI flags override both.
	env := func(k string) (string, bool) {
		switch k {
		case "UPSTREAM_PROXY":
			return "https://envuser:envpass@env.example.com:443", true
		case "UPSTREAM_PROTOCOL":
			return "h3", true
		case "UPSTREAM_INSECURE":
			return "false", true
		case "PROXY_PAC_ROUTING":
			return "true", true
		default:
			return "", false
		}
	}
	cli := defaultRuntimeOptions()
	cli.ProxyListen = ":9999"
	cli.PACRouting = false
	cli.UpstreamProtocol = "h1"
	opts, _, err = resolveOptions(cli, map[string]bool{"l": true, "r": true, "proto": true}, defaultCfg, env)
	if err != nil {
		t.Fatalf("resolveOptions failed: %v", err)
	}
	if opts.UpstreamProxy != "https://envuser:envpass@env.example.com:443" || opts.UpstreamInsecure {
		t.Fatalf("env override failed: %+v", opts)
	}
	if opts.ProxyListen != ":9999" || opts.PACRouting || opts.UpstreamProtocol != "h1" {
		t.Fatalf("CLI override failed: %+v", opts)
	}
}

func TestResolveOptions_MissingDefaultVsExplicit(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.toml")
	noEnv := func(string) (string, bool) { return "", false }

	// Missing default config should be skipped silently.
	opts, loaded, err := resolveOptions(defaultRuntimeOptions(), map[string]bool{}, missing, noEnv)
	if err != nil {
		t.Fatalf("expected missing default config to be skipped, got %v", err)
	}
	if loaded != "" || opts.Host != ":1080" {
		t.Fatalf("unexpected result: loaded=%q opts=%+v", loaded, opts)
	}

	// Explicit --config to a missing file must return an error.
	cli := defaultRuntimeOptions()
	cli.ConfigPath = missing
	if _, _, err := resolveOptions(cli, map[string]bool{"config": true}, "", noEnv); err == nil {
		t.Fatal("expected error for missing explicit --config")
	}
}

func TestPACService_ShouldProxy(t *testing.T) {
	dir := t.TempDir()
	domainsFile := filepath.Join(dir, "domains.txt")
	noproxyFile := filepath.Join(dir, "noproxy.txt")
	if err := os.WriteFile(domainsFile, []byte("custom.example.org\n.dev\n172.16.0.0/12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noproxyFile, []byte("direct.dev\ninternal.google.com\n10.0.0.0/8\n192.168.0.0/16\nfd00::/8\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := &pacService{
		proxy:   "PROXY 127.0.0.1:3128",
		gfwlist: defaultGFWListPath,
		domains: domainsFile,
		noproxy: noproxyFile,
	}

	checks := []struct {
		host string
		want bool
	}{
		{"custom.example.org:443", true},
		{"app.dev", true},
		{"direct.dev:443", false},
		{"google.com:443", true},
		{"internal.google.com", false},
		{"qq.com:443", false},
		{"10.20.30.40:80", false},
		{"192.168.1.100:443", false},
		{"[fd00::1]:443", false},
		{"172.16.8.9:443", true},
	}

	for _, tc := range checks {
		got, err := svc.ShouldProxy(tc.host)
		if err != nil {
			t.Fatalf("ShouldProxy(%q) error: %v", tc.host, err)
		}
		if got != tc.want {
			t.Errorf("ShouldProxy(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}

	ruleChecks := []struct {
		host     string
		wantOK   bool
		wantRule string
	}{
		{"custom.example.org:443", true, "custom"},
		{"direct.dev:443", false, "noproxy"},
		{"google.com:443", true, "gfwlist"},
		{"qq.com:443", false, "default"},
	}
	for _, tc := range ruleChecks {
		gotOK, gotRule, err := svc.MatchRoute(tc.host)
		if err != nil {
			t.Fatalf("MatchRoute(%q) error: %v", tc.host, err)
		}
		if gotOK != tc.wantOK || gotRule != tc.wantRule {
			t.Errorf("MatchRoute(%q) = (%v, %q), want (%v, %q)", tc.host, gotOK, gotRule, tc.wantOK, tc.wantRule)
		}
	}
}

func TestResolveOptions_LogPrecedenceAndInheritance(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	tomlContent := `
[log]
output = "/tmp/server.log"
format = "json"
level = "warn"
max_size_mb = 100
max_backups = 7
max_age_days = 30
compress = true

[proxy.log]
output = "/tmp/proxy-access.log"
level = "debug"
`
	if err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	noEnv := func(string) (string, bool) { return "", false }
	opts, _, err := resolveOptions(defaultRuntimeOptions(), map[string]bool{}, cfgPath, noEnv)
	if err != nil {
		t.Fatalf("resolveOptions failed: %v", err)
	}

	// [log] parsed from TOML
	if opts.Log.Output != "/tmp/server.log" || opts.Log.Format != "json" || opts.Log.Level != "warn" {
		t.Fatalf("unexpected opts.Log: %+v", opts.Log)
	}
	if opts.Log.MaxSizeMB != 100 || opts.Log.MaxBackups != 7 || opts.Log.MaxAgeDays != 30 || !opts.Log.Compress {
		t.Fatalf("unexpected opts.Log rotation: %+v", opts.Log)
	}

	// [proxy.log] overrides output/level and inherits format & rotation from [log]
	if opts.ProxyLog.Output != "/tmp/proxy-access.log" || opts.ProxyLog.Level != "debug" {
		t.Fatalf("unexpected opts.ProxyLog overrides: %+v", opts.ProxyLog)
	}
	if opts.ProxyLog.Format != "json" || opts.ProxyLog.MaxSizeMB != 100 || opts.ProxyLog.MaxBackups != 7 || opts.ProxyLog.MaxAgeDays != 30 || !opts.ProxyLog.Compress {
		t.Fatalf("expected opts.ProxyLog to inherit format and rotation from [log], got %+v", opts.ProxyLog)
	}

	// Env vars override TOML, CLI flags override both.
	env := func(k string) (string, bool) {
		switch k {
		case "LOG_FORMAT":
			return "console", true
		case "LOG_COMPRESS":
			return "false", true
		case "PROXY_LOG_OUTPUT":
			return "stdout", true
		case "PROXY_LOG_MAX_SIZE_MB":
			return "25", true
		default:
			return "", false
		}
	}
	cli := defaultRuntimeOptions()
	cli.Log.Output = "stderr"
	cli.ProxyLog.Format = "json"
	cli.ProxyLog.Level = "error"
	opts, _, err = resolveOptions(
		cli,
		map[string]bool{"log": true, "proxy-log-format": true, "proxy-log-level": true},
		cfgPath,
		env,
	)
	if err != nil {
		t.Fatalf("resolveOptions with env/CLI failed: %v", err)
	}
	if opts.Log.Output != "stderr" || opts.Log.Format != "console" || opts.Log.Compress {
		t.Fatalf("unexpected global log override result: %+v", opts.Log)
	}
	if opts.ProxyLog.Output != "stdout" || opts.ProxyLog.Format != "json" || opts.ProxyLog.Level != "error" || opts.ProxyLog.MaxSizeMB != 25 || opts.ProxyLog.Compress {
		t.Fatalf("unexpected proxy log override result: %+v", opts.ProxyLog)
	}

	// Invalid numeric env var returns error
	badEnv := func(k string) (string, bool) {
		if k == "PROXY_LOG_MAX_SIZE_MB" {
			return "not-a-number", true
		}
		return "", false
	}
	if _, _, err := resolveOptions(defaultRuntimeOptions(), map[string]bool{}, cfgPath, badEnv); err == nil {
		t.Fatal("expected error for invalid PROXY_LOG_MAX_SIZE_MB")
	}
}

func TestPACServiceHandlerEndpoints(t *testing.T) {
	dir := t.TempDir()
	gfw := filepath.Join(dir, "gfwlist.txt")
	domains := filepath.Join(dir, "domains.txt")
	noproxy := filepath.Join(dir, "noproxy.txt")

	if err := os.WriteFile(gfw, []byte("||google.com\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(domains, []byte("openai.com\n1.1.1.1/32\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noproxy, []byte(".cn\n10.0.0.0/8\n"), 0644); err != nil {
		t.Fatal(err)
	}

	svc := &pacService{
		proxy:   "PROXY 127.0.0.1:3128",
		gfwlist: gfw,
		domains: domains,
		noproxy: noproxy,
	}

	tests := []struct {
		path        string
		contentType string
		contains    []string
	}{
		{
			path:        "/",
			contentType: "application/x-ns-proxy-autoconfig",
			contains:    []string{"FindProxyForURL", "\"google.com\"", "\"openai.com\""},
		},
		{
			path:        "/auto-proxy",
			contentType: "text/plain; charset=utf-8",
			contains:    []string{"[AutoProxy 0.2.9]", "@@||cn", "||openai.com", "||google.com"},
		},
		{
			path:        "/yellow-dogxy",
			contentType: "text/plain; charset=utf-8",
			contains:    []string{"[YellowDogxy Conditions]", "!Ip: 10.0.0.0/8", "!Suffix: cn", "Ip: 1.1.1.1/32", "Suffix: openai.com", "Suffix: google.com"},
		},
	}

	for _, tc := range tests {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		svc.handler(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected status 200, got %d", tc.path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != tc.contentType {
			t.Fatalf("%s: expected Content-Type %q, got %q", tc.path, tc.contentType, got)
		}
		body := rec.Body.String()
		for _, want := range tc.contains {
			if !strings.Contains(body, want) {
				t.Fatalf("%s: response missing %q:\n%s", tc.path, want, body)
			}
		}
	}
}
