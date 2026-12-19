package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gsmlg-ci/proxy-server/internal/config"
	"github.com/gsmlg-ci/proxy-server/internal/logging"
	"github.com/gsmlg-ci/proxy-server/internal/pacgen"
	"github.com/gsmlg-ci/proxy-server/internal/proxy"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var (
	configPath       string
	host             string
	proxyListen      string
	upstreamProxy    string
	upstreamProtocol string
	upstreamInsecure bool
	pacRouting       bool
	proxyServer      string
	printHosts       bool
	gfwlistPath      string
	domainsPath      string
	noproxyPath      string
	logOutput        string
	logFormat        string
	logLevel         string
	proxyLogOutput   string
	proxyLogFormat   string
	proxyLogLevel    string
)

const defaultGFWListPath = "gfwlist.txt"
const defaultDomainsPath = "domains.txt"
const defaultNoproxyPath = "noproxy.txt"

//go:embed gfwlist.txt
var embeddedGFWList []byte

type runtimeOptions struct {
	ConfigPath       string
	Host             string
	ProxyListen      string
	UpstreamProxy    string
	UpstreamProtocol string
	UpstreamInsecure bool
	PACRouting       bool
	ProxyServer      string
	PrintHosts       bool
	GFWListPath      string
	DomainsPath      string
	NoproxyPath      string
	Log              logging.Options
	ProxyLog         logging.Options
}

func defaultRuntimeOptions() runtimeOptions {
	logDefaults := logging.DefaultOptions()
	return runtimeOptions{
		Host:             ":1080",
		ProxyListen:      ":3128",
		UpstreamProtocol: "auto",
		PACRouting:       true,
		ProxyServer:      "PROXY 127.0.0.1:3128",
		GFWListPath:      defaultGFWListPath,
		DomainsPath:      defaultDomainsPath,
		NoproxyPath:      defaultNoproxyPath,
		Log:              logDefaults,
		ProxyLog:         logDefaults,
	}
}

func applyLogConfig(dst *logging.Options, src config.LogConfig) {
	if strings.TrimSpace(src.Output) != "" {
		dst.Output = strings.TrimSpace(src.Output)
	}
	if strings.TrimSpace(src.Format) != "" {
		dst.Format = strings.TrimSpace(src.Format)
	}
	if strings.TrimSpace(src.Level) != "" {
		dst.Level = strings.TrimSpace(src.Level)
	}
	if src.MaxSizeMB != nil {
		dst.MaxSizeMB = *src.MaxSizeMB
	}
	if src.MaxBackups != nil {
		dst.MaxBackups = *src.MaxBackups
	}
	if src.MaxAgeDays != nil {
		dst.MaxAgeDays = *src.MaxAgeDays
	}
	if src.Compress != nil {
		dst.Compress = *src.Compress
	}
}

func applyLogEnv(dst *logging.Options, prefix string, lookupEnv func(string) (string, bool)) error {
	if v, ok := lookupEnv(prefix + "OUTPUT"); ok && strings.TrimSpace(v) != "" {
		dst.Output = strings.TrimSpace(v)
	}
	if v, ok := lookupEnv(prefix + "FORMAT"); ok && strings.TrimSpace(v) != "" {
		dst.Format = strings.TrimSpace(v)
	}
	if v, ok := lookupEnv(prefix + "LEVEL"); ok && strings.TrimSpace(v) != "" {
		dst.Level = strings.TrimSpace(v)
	}
	if v, ok := lookupEnv(prefix + "MAX_SIZE_MB"); ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid %sMAX_SIZE_MB %q: %w", prefix, v, err)
		}
		dst.MaxSizeMB = n
	}
	if v, ok := lookupEnv(prefix + "MAX_BACKUPS"); ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid %sMAX_BACKUPS %q: %w", prefix, v, err)
		}
		dst.MaxBackups = n
	}
	if v, ok := lookupEnv(prefix + "MAX_AGE_DAYS"); ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid %sMAX_AGE_DAYS %q: %w", prefix, v, err)
		}
		dst.MaxAgeDays = n
	}
	if v, ok := lookupEnv(prefix + "COMPRESS"); ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid %sCOMPRESS %q: %w", prefix, v, err)
		}
		dst.Compress = b
	}
	return nil
}

func resolveOptions(
	cli runtimeOptions,
	setFlags map[string]bool,
	defaultCfgPath string,
	lookupEnv func(string) (string, bool),
) (runtimeOptions, string, error) {
	opts := defaultRuntimeOptions()

	var cfg *config.Config
	var loadedPath string
	if setFlags["config"] {
		if strings.TrimSpace(cli.ConfigPath) != "" {
			var err error
			cfg, err = config.LoadFile(cli.ConfigPath)
			if err != nil {
				return opts, "", err
			}
			loadedPath = cli.ConfigPath
		}
	} else if defaultCfgPath != "" {
		loaded, err := config.LoadFile(defaultCfgPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return opts, "", err
			}
		} else {
			cfg = loaded
			loadedPath = defaultCfgPath
		}
	}

	if cfg != nil {
		if cfg.PAC.Listen != "" {
			opts.Host = cfg.PAC.Listen
		}
		if cfg.PAC.Proxy != "" {
			opts.ProxyServer = cfg.PAC.Proxy
		}
		if cfg.PAC.GFWList != "" {
			opts.GFWListPath = cfg.PAC.GFWList
		}
		if cfg.PAC.Domains != "" {
			opts.DomainsPath = cfg.PAC.Domains
		}
		if cfg.PAC.Noproxy != "" {
			opts.NoproxyPath = cfg.PAC.Noproxy
		}
		if cfg.Proxy.Listen != "" {
			opts.ProxyListen = cfg.Proxy.Listen
		}
		upstream, err := cfg.Proxy.EffectiveUpstream()
		if err != nil {
			return opts, "", err
		}
		if upstream != "" {
			opts.UpstreamProxy = upstream
		}
		if cfg.Proxy.Protocol != "" {
			opts.UpstreamProtocol = cfg.Proxy.Protocol
		}
		if cfg.Proxy.Insecure != nil {
			opts.UpstreamInsecure = *cfg.Proxy.Insecure
		}
		if cfg.Proxy.PACRouting != nil {
			opts.PACRouting = *cfg.Proxy.PACRouting
		}
		applyLogConfig(&opts.Log, cfg.Log)
	}

	if v, ok := lookupEnv("UPSTREAM_PROXY"); ok && strings.TrimSpace(v) != "" {
		opts.UpstreamProxy = strings.TrimSpace(v)
	}
	if v, ok := lookupEnv("UPSTREAM_PROTOCOL"); ok && strings.TrimSpace(v) != "" {
		opts.UpstreamProtocol = strings.TrimSpace(v)
	}
	if v, ok := lookupEnv("UPSTREAM_INSECURE"); ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return opts, "", fmt.Errorf("invalid UPSTREAM_INSECURE %q: %w", v, err)
		}
		opts.UpstreamInsecure = b
	}
	if v, ok := lookupEnv("PROXY_PAC_ROUTING"); ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return opts, "", fmt.Errorf("invalid PROXY_PAC_ROUTING %q: %w", v, err)
		}
		opts.PACRouting = b
	}
	if err := applyLogEnv(&opts.Log, "LOG_", lookupEnv); err != nil {
		return opts, "", err
	}

	if setFlags["h"] {
		opts.Host = cli.Host
	}
	if setFlags["l"] {
		opts.ProxyListen = cli.ProxyListen
	}
	if setFlags["u"] {
		opts.UpstreamProxy = cli.UpstreamProxy
	}
	if setFlags["proto"] {
		opts.UpstreamProtocol = cli.UpstreamProtocol
	}
	if setFlags["k"] {
		opts.UpstreamInsecure = cli.UpstreamInsecure
	}
	if setFlags["r"] {
		opts.PACRouting = cli.PACRouting
	}
	if setFlags["s"] {
		opts.ProxyServer = cli.ProxyServer
	}
	if setFlags["p"] {
		opts.PrintHosts = cli.PrintHosts
	}
	if setFlags["g"] {
		opts.GFWListPath = cli.GFWListPath
	}
	if setFlags["d"] {
		opts.DomainsPath = cli.DomainsPath
	}
	if setFlags["n"] {
		opts.NoproxyPath = cli.NoproxyPath
	}
	if setFlags["log"] {
		opts.Log.Output = cli.Log.Output
	}
	if setFlags["log-format"] {
		opts.Log.Format = cli.Log.Format
	}
	if setFlags["log-level"] {
		opts.Log.Level = cli.Log.Level
	}

	// Proxy log inherits resolved global [log] settings, then applies optional [proxy.log] overrides.
	opts.ProxyLog = opts.Log
	if cfg != nil {
		applyLogConfig(&opts.ProxyLog, cfg.Proxy.Log)
	}
	if err := applyLogEnv(&opts.ProxyLog, "PROXY_LOG_", lookupEnv); err != nil {
		return opts, "", err
	}
	if setFlags["proxy-log"] {
		opts.ProxyLog.Output = cli.ProxyLog.Output
	}
	if setFlags["proxy-log-format"] {
		opts.ProxyLog.Format = cli.ProxyLog.Format
	}
	if setFlags["proxy-log-level"] {
		opts.ProxyLog.Level = cli.ProxyLog.Level
	}

	return opts, loadedPath, nil
}

func init() {
	flag.StringVar(&configPath, "config", "", "Path to TOML config file (default: $XDG_CONFIG_HOME/proxy-server/config.toml or ~/.config/proxy-server/config.toml if present).")
	flag.StringVar(&host, "h", ":1080", "Set pac server listen address, default is ':1080'.")
	flag.StringVar(&proxyListen, "l", ":3128", "Set local proxy server listen address, default is ':3128' (active when upstream is set).")
	flag.StringVar(&upstreamProxy, "u", "", "Set upstream HTTPS/HTTP/H2/H3 proxy URL (e.g. 'https://user:pass@host:443' or 'h3://user:pass@host:443'). Can also be set via UPSTREAM_PROXY.")
	flag.StringVar(&upstreamProtocol, "proto", "auto", "Set upstream proxy protocol: auto, h1, h2, or h3. Can also be set via UPSTREAM_PROTOCOL.")
	flag.BoolVar(&upstreamInsecure, "k", false, "Skip TLS certificate verification when connecting to upstream HTTPS proxy. Can also be set via UPSTREAM_INSECURE.")
	flag.BoolVar(&pacRouting, "r", true, "Route only PAC-matched domains through upstream proxy and send all other traffic direct. Can also be set via PROXY_PAC_ROUTING.")
	flag.StringVar(&proxyServer, "s", "PROXY 127.0.0.1:3128", "Set proxy server address, default is 'PROXY 127.0.0.1:3128'.")
	flag.BoolVar(&printHosts, "p", false, "Print parsed hosts and exit.")
	flag.StringVar(&gfwlistPath, "g", defaultGFWListPath, "Path to gfwlist.txt (base64 or plain text). If missing and default path is used, embedded gfwlist is used.")
	flag.StringVar(&domainsPath, "d", defaultDomainsPath, "Path to extra domains file (one domain per line). Skipped if file does not exist.")
	flag.StringVar(&noproxyPath, "n", defaultNoproxyPath, "Path to noproxy domains file (one domain per line). Matched domains always go DIRECT. Skipped if file does not exist.")
	flag.StringVar(&logOutput, "log", logging.DefaultOutput, "Global log output: stdio (info->stdout, warn/error->stderr), stderr, stdout/-, off, file path, or comma-separated targets. Can also be set via LOG_OUTPUT.")
	flag.StringVar(&logFormat, "log-format", logging.DefaultFormat, "Global log format: console (Squid-style) or json (default: console for stdio, json for files). Can also be set via LOG_FORMAT.")
	flag.StringVar(&logLevel, "log-level", logging.DefaultLevel, "Global log level: debug, info, warn, or error. Can also be set via LOG_LEVEL.")
	flag.StringVar(&proxyLogOutput, "proxy-log", "", "Override proxy access log output (defaults to global -log). Can also be set via PROXY_LOG_OUTPUT.")
	flag.StringVar(&proxyLogFormat, "proxy-log-format", "", "Override proxy access log format: console or json (defaults to global -log-format). Can also be set via PROXY_LOG_FORMAT.")
	flag.StringVar(&proxyLogLevel, "proxy-log-level", "", "Override proxy access log level (defaults to global -log-level). Can also be set via PROXY_LOG_LEVEL.")
}

type pacService struct {
	proxy   string
	gfwlist string
	domains string
	noproxy string
	logger  *zap.Logger
	mu      sync.RWMutex
	cached  *cachedPAC
}

type cachedPAC struct {
	key         string
	body        []byte
	autoProxy   []byte
	yellowDogxy []byte
	matcher     *proxy.DomainMatcher
}

func (s *pacService) log() *zap.Logger {
	if s.logger != nil {
		return s.logger
	}
	return zap.NewNop()
}

func (s *pacService) ensureLoaded() (*cachedPAC, error) {
	key, err := s.cacheKey()
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	if s.cached != nil && s.cached.key == key {
		cached := s.cached
		s.mu.RUnlock()
		return cached, nil
	}
	s.mu.RUnlock()

	noproxyRules, err := s.loadRulesFile(s.noproxy)
	if err != nil {
		return nil, err
	}
	customRules, err := s.loadRulesFile(s.domains)
	if err != nil {
		return nil, err
	}
	gfwDomains, err := s.loadDomains()
	if err != nil {
		return nil, err
	}

	gfwRules := pacgen.RuleSet{Domains: gfwDomains}
	pac := []byte(pacgen.GeneratePACWithRules(noproxyRules, customRules, gfwRules, s.proxy))
	autoProxy := []byte(pacgen.GenerateAutoProxyWithRules(noproxyRules, customRules, gfwRules))
	yellowDogxy := []byte(pacgen.GenerateYellowDogxyWithRules(noproxyRules, customRules, gfwRules))
	matcher := proxy.NewRuleMatcher(
		noproxyRules.Domains,
		customRules.Domains,
		gfwRules.Domains,
		noproxyRules.CIDRs,
		customRules.CIDRs,
		gfwRules.CIDRs,
	)

	entry := &cachedPAC{
		key:         key,
		body:        append([]byte(nil), pac...),
		autoProxy:   append([]byte(nil), autoProxy...),
		yellowDogxy: append([]byte(nil), yellowDogxy...),
		matcher:     matcher,
	}

	s.mu.Lock()
	s.cached = entry
	s.mu.Unlock()

	return entry, nil
}

func (s *pacService) loadPAC() ([]byte, error) {
	entry, err := s.ensureLoaded()
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), entry.body...), nil
}

func (s *pacService) ShouldProxy(host string) (bool, error) {
	useUpstream, _, err := s.MatchRoute(host)
	return useUpstream, err
}

func (s *pacService) MatchRoute(host string) (bool, string, error) {
	entry, err := s.ensureLoaded()
	if err != nil {
		return false, "", err
	}
	useUpstream, rule := entry.matcher.MatchWithRule(host)
	return useUpstream, rule, nil
}

func (s *pacService) loadDomains() ([]string, error) {
	return parseDomainsFromFile(s.gfwlist, true)
}

func (s *pacService) loadRulesFile(path string) (pacgen.RuleSet, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return pacgen.RuleSet{}, nil
		}
		return pacgen.RuleSet{}, fmt.Errorf("read %s: %w", path, err)
	}
	return pacgen.ParseRules(string(content)), nil
}

func (s *pacService) loadDomainsFile(path string) ([]string, error) {
	rules, err := s.loadRulesFile(path)
	if err != nil {
		return nil, err
	}
	return rules.Domains, nil
}

func (s *pacService) cacheKey() (string, error) {
	gfwKey, err := sourceCacheKey(s.gfwlist, true)
	if err != nil {
		return "", err
	}

	domainsKey, err := sourceCacheKey(s.domains, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			domainsKey = ""
		} else {
			return "", err
		}
	}

	noproxyKey, err := sourceCacheKey(s.noproxy, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			noproxyKey = ""
		} else {
			return "", err
		}
	}

	return fmt.Sprintf("%s|%s|%s", gfwKey, domainsKey, noproxyKey), nil
}

func sourceCacheKey(path string, allowEmbeddedFallback bool) (string, error) {
	stat, err := os.Stat(path)
	if err != nil {
		if allowEmbeddedFallback && errors.Is(err, os.ErrNotExist) && path == defaultGFWListPath {
			return fmt.Sprintf("g:embedded:%d", len(embeddedGFWList)), nil
		}
		return "", err
	}

	return fmt.Sprintf("f:%s:%d:%d", path, stat.ModTime().UnixNano(), stat.Size()), nil
}

func parseDomainsFromFile(path string, allowEmbeddedFallback bool) ([]string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if allowEmbeddedFallback && errors.Is(err, os.ErrNotExist) && path == defaultGFWListPath {
			content = embeddedGFWList
		} else {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
	}

	raw, err := pacgen.DecodeMaybeBase64(content)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}

	return pacgen.ParseDomains(string(raw)), nil
}

func (s *pacService) showHosts() error {
	if noproxyRules, err := s.loadRulesFile(s.noproxy); err != nil {
		return err
	} else if len(noproxyRules.Domains) > 0 || len(noproxyRules.CIDRs) > 0 {
		sort.Strings(noproxyRules.Domains)
		fmt.Println("# noproxy (DIRECT):")
		for _, c := range noproxyRules.CIDRs {
			fmt.Println(c.String())
		}
		for _, h := range noproxyRules.Domains {
			fmt.Println(h)
		}
		fmt.Println()
	}

	var domains []string
	var customCIDRs []string

	if customRules, err := s.loadRulesFile(s.domains); err != nil {
		return err
	} else {
		for _, c := range customRules.CIDRs {
			customCIDRs = append(customCIDRs, c.String())
		}
		if len(customRules.Domains) > 0 {
			domains = append(domains, customRules.Domains...)
		}
	}

	if gfwDomains, err := s.loadDomains(); err != nil {
		return err
	} else {
		domains = append(domains, gfwDomains...)
	}

	seen := make(map[string]bool)
	var unique []string
	for _, d := range domains {
		if !seen[d] {
			seen[d] = true
			unique = append(unique, d)
		}
	}

	sort.Strings(unique)
	fmt.Println("# proxy:")
	for _, c := range customCIDRs {
		fmt.Println(c)
	}
	for _, h := range unique {
		fmt.Println(h)
	}
	return nil
}

func (s *pacService) handler(w http.ResponseWriter, r *http.Request) {
	s.log().Info("pac request",
		zap.String("client", r.RemoteAddr),
		zap.String("method", r.Method),
		zap.String("path", r.URL.Path),
	)

	entry, err := s.ensureLoaded()
	if err != nil {
		s.log().Error("failed to generate PAC",
			zap.String("client", r.RemoteAddr),
			zap.Error(err),
		)
		http.Error(w, fmt.Sprintf("failed to generate PAC: %v", err), http.StatusInternalServerError)
		return
	}

	var body []byte
	contentType := "application/x-ns-proxy-autoconfig"
	switch r.URL.Path {
	case "/auto-proxy":
		body = entry.autoProxy
		contentType = "text/plain; charset=utf-8"
	case "/yellow-dogxy":
		body = entry.yellowDogxy
		contentType = "text/plain; charset=utf-8"
	default:
		body = entry.body
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	_, _ = w.Write(body)
}

func (s *pacService) watchDomains(done <-chan struct{}) {
	prevDomainsMod := int64(-1)
	if st, err := os.Stat(s.domains); err == nil {
		prevDomainsMod = st.ModTime().UnixNano()
	}
	prevNoproxyMod := int64(-1)
	if st, err := os.Stat(s.noproxy); err == nil {
		prevNoproxyMod = st.ModTime().UnixNano()
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			changed := false

			if st, err := os.Stat(s.domains); err == nil {
				if mod := st.ModTime().UnixNano(); mod != prevDomainsMod {
					prevDomainsMod = mod
					changed = true
					s.log().Info("rules file changed, cache invalidated", zap.String("file", s.domains))
				}
			}

			if st, err := os.Stat(s.noproxy); err == nil {
				if mod := st.ModTime().UnixNano(); mod != prevNoproxyMod {
					prevNoproxyMod = mod
					changed = true
					s.log().Info("rules file changed, cache invalidated", zap.String("file", s.noproxy))
				}
			}

			if changed {
				s.mu.Lock()
				s.cached = nil
				s.mu.Unlock()
			}
		}
	}
}

func run() error {
	flag.Parse()

	setFlags := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	defaultCfgPath, _ := config.DefaultPath()
	opts, loadedConfigPath, err := resolveOptions(runtimeOptions{
		ConfigPath:       configPath,
		Host:             host,
		ProxyListen:      proxyListen,
		UpstreamProxy:    upstreamProxy,
		UpstreamProtocol: upstreamProtocol,
		UpstreamInsecure: upstreamInsecure,
		PACRouting:       pacRouting,
		ProxyServer:      proxyServer,
		PrintHosts:       printHosts,
		GFWListPath:      gfwlistPath,
		DomainsPath:      domainsPath,
		NoproxyPath:      noproxyPath,
		Log: logging.Options{
			Output: logOutput,
			Format: logFormat,
			Level:  logLevel,
		},
		ProxyLog: logging.Options{
			Output: proxyLogOutput,
			Format: proxyLogFormat,
			Level:  proxyLogLevel,
		},
	}, setFlags, defaultCfgPath, os.LookupEnv)
	if err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}

	service := &pacService{
		proxy:   opts.ProxyServer,
		gfwlist: opts.GFWListPath,
		domains: opts.DomainsPath,
		noproxy: opts.NoproxyPath,
	}

	if opts.PrintHosts {
		return service.showHosts()
	}

	logMgr := logging.NewManager()
	defer func() { _ = logMgr.Close() }()

	rootLogger, err := logMgr.Build(opts.Log)
	if err != nil {
		return fmt.Errorf("initialize logger: %w", err)
	}
	undoStdLog := zap.RedirectStdLog(rootLogger.Named("std"))
	defer undoStdLog()

	pacLogger := rootLogger.Named("pac")
	service.logger = pacLogger

	domainsExist := true
	if _, err := os.Stat(opts.DomainsPath); err != nil && errors.Is(err, os.ErrNotExist) {
		domainsExist = false
	}
	noproxyExist := true
	if _, err := os.Stat(opts.NoproxyPath); err != nil && errors.Is(err, os.ErrNotExist) {
		noproxyExist = false
	}

	pacErrLog, _ := zap.NewStdLogAt(pacLogger, zapcore.WarnLevel)
	s := &http.Server{
		Addr:           opts.Host,
		Handler:        http.HandlerFunc(service.handler),
		ErrorLog:       pacErrLog,
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   10 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	done := make(chan struct{})
	defer close(done)

	go service.watchDomains(done)

	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	defer signal.Stop(hupCh)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-hupCh:
				if err := logMgr.Rotate(); err != nil {
					rootLogger.Error("log rotation failed", zap.Error(err))
				} else {
					rootLogger.Info("rotated log files on SIGHUP")
				}
			}
		}
	}()

	if loadedConfigPath != "" {
		rootLogger.Info("loaded config", zap.String("path", loadedConfigPath))
	}
	rootLogger.Info("logging initialized",
		zap.String("output", opts.Log.Output),
		zap.String("format", logging.DescribeFormat(opts.Log.Output, opts.Log.Format)),
		zap.String("level", opts.Log.Level),
	)

	var relayServer *http.Server
	if strings.TrimSpace(opts.UpstreamProxy) != "" {
		cfg, err := proxy.ParseUpstreamWithProtocol(opts.UpstreamProxy, opts.UpstreamProtocol, opts.UpstreamInsecure)
		if err != nil {
			rootLogger.Error("invalid upstream proxy config", zap.Error(err))
			return fmt.Errorf("invalid upstream proxy config: %w", err)
		}

		var proxyLogger *zap.Logger
		if opts.ProxyLog == opts.Log {
			proxyLogger = rootLogger.Named("proxy")
		} else {
			built, err := logMgr.Build(opts.ProxyLog)
			if err != nil {
				rootLogger.Error("failed to initialize proxy logger", zap.Error(err))
				return fmt.Errorf("initialize proxy logger: %w", err)
			}
			proxyLogger = built.Named("proxy")
		}

		relayOpts := []proxy.Option{proxy.WithLogger(proxyLogger)}
		routingMode := "all"
		if opts.PACRouting {
			if _, err := service.ensureLoaded(); err != nil {
				rootLogger.Error("failed to load PAC rules for proxy routing", zap.Error(err))
				return fmt.Errorf("failed to load PAC rules for proxy routing: %w", err)
			}
			relayOpts = append(relayOpts, proxy.WithMatcher(service))
			routingMode = "pac"
		}
		relay, err := proxy.NewRelay(cfg, relayOpts...)
		if err != nil {
			rootLogger.Error("failed to initialize proxy relay", zap.Error(err))
			return fmt.Errorf("failed to initialize proxy relay: %w", err)
		}
		defer relay.Close()

		proxyErrLog, _ := zap.NewStdLogAt(proxyLogger, zapcore.WarnLevel)
		relayServer = &http.Server{
			Addr:              opts.ProxyListen,
			Handler:           relay,
			ErrorLog:          proxyErrLog,
			ReadHeaderTimeout: 30 * time.Second,
			MaxHeaderBytes:    1 << 20,
		}
		rootLogger.Info("proxy relay server starting",
			zap.String("listen", opts.ProxyListen),
			zap.String("upstream", cfg.RedactedUpstream()),
			zap.String("protocol", string(cfg.Protocol)),
			zap.String("mode", routingMode),
			zap.Bool("insecure", cfg.InsecureTLS),
			zap.String("proxy_log", opts.ProxyLog.Output),
			zap.String("proxy_log_format", logging.DescribeFormat(opts.ProxyLog.Output, opts.ProxyLog.Format)),
			zap.String("proxy_log_level", opts.ProxyLog.Level),
		)
	}

	gfwSource := opts.GFWListPath
	if _, err := os.Stat(opts.GFWListPath); err != nil && errors.Is(err, os.ErrNotExist) && opts.GFWListPath == defaultGFWListPath {
		gfwSource = "embedded"
	}
	rootLogger.Info("PAC server starting",
		zap.String("listen", opts.Host),
		zap.String("gfwlist", gfwSource),
		zap.String("domains", opts.DomainsPath),
		zap.Bool("domains_loaded", domainsExist),
		zap.String("noproxy", opts.NoproxyPath),
		zap.Bool("noproxy_loaded", noproxyExist),
	)

	errCh := make(chan error, 2)
	go func() {
		if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("PAC server error: %w", err)
		}
	}()
	if relayServer != nil {
		go func() {
			if err := relayServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("proxy relay server error: %w", err)
			}
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case sig := <-sigCh:
		rootLogger.Info("received shutdown signal", zap.String("signal", sig.String()))
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(shutdownCtx); err != nil {
			rootLogger.Warn("PAC server shutdown error", zap.Error(err))
		}
		if relayServer != nil {
			if err := relayServer.Shutdown(shutdownCtx); err != nil {
				rootLogger.Warn("proxy relay server shutdown error", zap.Error(err))
			}
		}
		return nil
	case err := <-errCh:
		rootLogger.Error("server exited with error", zap.Error(err))
		return err
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}
