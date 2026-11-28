package main

import (
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gsmlg-ci/proxy-server/internal/config"
	"github.com/gsmlg-ci/proxy-server/internal/pacgen"
	"github.com/gsmlg-ci/proxy-server/internal/proxy"
)

var (
	configPath       string
	host             string
	proxyListen      string
	upstreamProxy    string
	upstreamInsecure bool
	pacRouting       bool
	proxyServer      string
	printHosts       bool
	gfwlistPath      string
	domainsPath      string
	noproxyPath      string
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
	UpstreamInsecure bool
	PACRouting       bool
	ProxyServer      string
	PrintHosts       bool
	GFWListPath      string
	DomainsPath      string
	NoproxyPath      string
}

func defaultRuntimeOptions() runtimeOptions {
	return runtimeOptions{
		Host:        ":1080",
		ProxyListen: ":3128",
		PACRouting:  true,
		ProxyServer: "PROXY 127.0.0.1:3128",
		GFWListPath: defaultGFWListPath,
		DomainsPath: defaultDomainsPath,
		NoproxyPath: defaultNoproxyPath,
	}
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
		if cfg.Proxy.Insecure != nil {
			opts.UpstreamInsecure = *cfg.Proxy.Insecure
		}
		if cfg.Proxy.PACRouting != nil {
			opts.PACRouting = *cfg.Proxy.PACRouting
		}
	}

	if v, ok := lookupEnv("UPSTREAM_PROXY"); ok && strings.TrimSpace(v) != "" {
		opts.UpstreamProxy = strings.TrimSpace(v)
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

	if setFlags["h"] {
		opts.Host = cli.Host
	}
	if setFlags["l"] {
		opts.ProxyListen = cli.ProxyListen
	}
	if setFlags["u"] {
		opts.UpstreamProxy = cli.UpstreamProxy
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

	return opts, loadedPath, nil
}

func init() {
	flag.StringVar(&configPath, "config", "", "Path to TOML config file (default: $XDG_CONFIG_HOME/pac-server/config.toml or ~/.config/pac-server/config.toml if present).")
	flag.StringVar(&host, "h", ":1080", "Set pac server listen address, default is ':1080'.")
	flag.StringVar(&proxyListen, "l", ":3128", "Set local proxy server listen address, default is ':3128' (active when upstream is set).")
	flag.StringVar(&upstreamProxy, "u", "", "Set upstream HTTPS/HTTP proxy URL (e.g. 'https://user:pass@host:443'). Can also be set via UPSTREAM_PROXY.")
	flag.BoolVar(&upstreamInsecure, "k", false, "Skip TLS certificate verification when connecting to upstream HTTPS proxy. Can also be set via UPSTREAM_INSECURE.")
	flag.BoolVar(&pacRouting, "r", true, "Route only PAC-matched domains through upstream proxy and send all other traffic direct. Can also be set via PROXY_PAC_ROUTING.")
	flag.StringVar(&proxyServer, "s", "PROXY 127.0.0.1:3128", "Set proxy server address, default is 'PROXY 127.0.0.1:3128'.")
	flag.BoolVar(&printHosts, "p", false, "Print parsed hosts and exit.")
	flag.StringVar(&gfwlistPath, "g", defaultGFWListPath, "Path to gfwlist.txt (base64 or plain text). If missing and default path is used, embedded gfwlist is used.")
	flag.StringVar(&domainsPath, "d", defaultDomainsPath, "Path to extra domains file (one domain per line). Skipped if file does not exist.")
	flag.StringVar(&noproxyPath, "n", defaultNoproxyPath, "Path to noproxy domains file (one domain per line). Matched domains always go DIRECT. Skipped if file does not exist.")
}

type pacService struct {
	proxy   string
	gfwlist string
	domains string
	noproxy string
	mu      sync.RWMutex
	cached  *cachedPAC
}

type cachedPAC struct {
	key     string
	body    []byte
	matcher *proxy.DomainMatcher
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

	noproxyDomains, err := s.loadDomainsFile(s.noproxy)
	if err != nil {
		return nil, err
	}
	customDomains, err := s.loadDomainsFile(s.domains)
	if err != nil {
		return nil, err
	}
	gfwDomains, err := s.loadDomains()
	if err != nil {
		return nil, err
	}

	pac := []byte(pacgen.GeneratePAC(noproxyDomains, customDomains, gfwDomains, s.proxy))
	matcher := proxy.NewDomainMatcher(noproxyDomains, customDomains, gfwDomains)

	entry := &cachedPAC{
		key:     key,
		body:    append([]byte(nil), pac...),
		matcher: matcher,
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
	entry, err := s.ensureLoaded()
	if err != nil {
		return false, err
	}
	return entry.matcher.Match(host), nil
}

func (s *pacService) loadDomains() ([]string, error) {
	return parseDomainsFromFile(s.gfwlist, true)
}

func (s *pacService) loadDomainsFile(path string) ([]string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return pacgen.ParseDomains(string(content)), nil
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
	if noproxyDomains, err := s.loadDomainsFile(s.noproxy); err != nil {
		return err
	} else if len(noproxyDomains) > 0 {
		sort.Strings(noproxyDomains)
		fmt.Println("# noproxy (DIRECT):")
		for _, h := range noproxyDomains {
			fmt.Println(h)
		}
		fmt.Println()
	}

	var domains []string

	if customDomains, err := s.loadDomainsFile(s.domains); err != nil {
		return err
	} else if len(customDomains) > 0 {
		domains = append(domains, customDomains...)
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
	for _, h := range unique {
		fmt.Println(h)
	}
	return nil
}

func (s *pacService) handler(w http.ResponseWriter, r *http.Request) {
	log.Printf("request from %s", r.RemoteAddr)

	pac, err := s.loadPAC()
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to generate PAC: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(pac)))
	_, _ = w.Write(pac)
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
					log.Printf("domains.txt changed, cache invalidated")
				}
			}

			if st, err := os.Stat(s.noproxy); err == nil {
				if mod := st.ModTime().UnixNano(); mod != prevNoproxyMod {
					prevNoproxyMod = mod
					changed = true
					log.Printf("noproxy.txt changed, cache invalidated")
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

func main() {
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
		UpstreamInsecure: upstreamInsecure,
		PACRouting:       pacRouting,
		ProxyServer:      proxyServer,
		PrintHosts:       printHosts,
		GFWListPath:      gfwlistPath,
		DomainsPath:      domainsPath,
		NoproxyPath:      noproxyPath,
	}, setFlags, defaultCfgPath, os.LookupEnv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	domainsExist := true
	if _, err := os.Stat(opts.DomainsPath); err != nil && errors.Is(err, os.ErrNotExist) {
		domainsExist = false
	}
	noproxyExist := true
	if _, err := os.Stat(opts.NoproxyPath); err != nil && errors.Is(err, os.ErrNotExist) {
		noproxyExist = false
	}

	service := &pacService{
		proxy:   opts.ProxyServer,
		gfwlist: opts.GFWListPath,
		domains: opts.DomainsPath,
		noproxy: opts.NoproxyPath,
	}

	if opts.PrintHosts {
		if err := service.showHosts(); err != nil {
			log.Fatal(err)
		}
		os.Exit(0)
	}

	s := &http.Server{
		Addr:           opts.Host,
		Handler:        http.HandlerFunc(service.handler),
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   10 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	done := make(chan struct{})
	defer close(done)

	go service.watchDomains(done)

	if loadedConfigPath != "" {
		log.Printf("loaded config: %s", loadedConfigPath)
	}

	var relayServer *http.Server
	if strings.TrimSpace(opts.UpstreamProxy) != "" {
		cfg, err := proxy.ParseUpstream(opts.UpstreamProxy, opts.UpstreamInsecure)
		if err != nil {
			log.Fatalf("invalid upstream proxy config: %v", err)
		}
		var relayOpts []proxy.Option
		routingMode := "all"
		if opts.PACRouting {
			if _, err := service.ensureLoaded(); err != nil {
				log.Fatalf("failed to load PAC rules for proxy routing: %v", err)
			}
			relayOpts = append(relayOpts, proxy.WithMatcher(service))
			routingMode = "pac"
		}
		relay, err := proxy.NewRelay(cfg, relayOpts...)
		if err != nil {
			log.Fatalf("failed to initialize proxy relay: %v", err)
		}
		defer relay.Close()

		relayServer = &http.Server{
			Addr:              opts.ProxyListen,
			Handler:           relay,
			ReadHeaderTimeout: 30 * time.Second,
			MaxHeaderBytes:    1 << 20,
		}
		log.Printf("Proxy relay server start at %s -> upstream %s (mode=%s, insecure=%v)", opts.ProxyListen, cfg.RedactedUpstream(), routingMode, cfg.InsecureTLS)
	}

	log.Printf("PAC server start at %s", opts.Host)
	log.Printf("gfwlist source: %s", opts.GFWListPath)
	if _, err := os.Stat(opts.GFWListPath); err != nil && errors.Is(err, os.ErrNotExist) && opts.GFWListPath == defaultGFWListPath {
		log.Printf("gfwlist source file not found, using embedded gfwlist")
	}
	if domainsExist {
		log.Printf("domains source: %s (auto-reload enabled)", opts.DomainsPath)
	} else {
		log.Printf("domains source: %s (file not found, skipped)", opts.DomainsPath)
	}
	if noproxyExist {
		log.Printf("noproxy source: %s (auto-reload enabled)", opts.NoproxyPath)
	} else {
		log.Printf("noproxy source: %s (file not found, skipped)", opts.NoproxyPath)
	}

	errCh := make(chan error, 2)
	go func() {
		errCh <- fmt.Errorf("PAC server error: %w", s.ListenAndServe())
	}()
	if relayServer != nil {
		go func() {
			errCh <- fmt.Errorf("proxy relay server error: %w", relayServer.ListenAndServe())
		}()
	}

	log.Fatal(<-errCh)
}
