package proxy

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const defaultDialTimeout = 30 * time.Second

// Matcher decides whether a destination host should use the upstream proxy.
// Returning true routes traffic through upstream; false sends it direct.
type Matcher interface {
	ShouldProxy(host string) (bool, error)
}

// DomainMatcher evaluates hosts using the same precedence as the generated PAC:
// 1. noProxy domains always return false (DIRECT)
// 2. custom and gfwlist domains return true (upstream proxy)
// 3. all other hosts return false (DIRECT)
type DomainMatcher struct {
	noProxy map[string]struct{}
	proxy   map[string]struct{}
}

// NewDomainMatcher builds an O(labels) domain matcher from PAC domain lists.
func NewDomainMatcher(noProxyDomains, customDomains, gfwlistDomains []string) *DomainMatcher {
	noProxySet := make(map[string]struct{}, len(noProxyDomains))
	for _, d := range noProxyDomains {
		if norm := normalizeMatchDomain(d); norm != "" {
			noProxySet[norm] = struct{}{}
		}
	}

	proxySet := make(map[string]struct{}, len(customDomains)+len(gfwlistDomains))
	for _, d := range customDomains {
		if norm := normalizeMatchDomain(d); norm != "" {
			proxySet[norm] = struct{}{}
		}
	}
	for _, d := range gfwlistDomains {
		if norm := normalizeMatchDomain(d); norm != "" {
			proxySet[norm] = struct{}{}
		}
	}

	return &DomainMatcher{
		noProxy: noProxySet,
		proxy:   proxySet,
	}
}

// Match returns true if host matches the proxy rules (and is not excluded by noProxy).
func (m *DomainMatcher) Match(host string) bool {
	if m == nil {
		return false
	}
	h := extractHost(host)
	if h == "" {
		return false
	}
	if matchSuffixSet(m.noProxy, h) {
		return false
	}
	return matchSuffixSet(m.proxy, h)
}

func normalizeMatchDomain(d string) string {
	return strings.Trim(strings.ToLower(strings.TrimSpace(d)), ".")
}

func extractHost(hostport string) string {
	s := strings.TrimSpace(hostport)
	if s == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	return strings.TrimSuffix(strings.ToLower(s), ".")
}

func matchSuffixSet(set map[string]struct{}, host string) bool {
	if len(set) == 0 {
		return false
	}
	cur := host
	for {
		if _, ok := set[cur]; ok {
			return true
		}
		idx := strings.IndexByte(cur, '.')
		if idx < 0 {
			return false
		}
		cur = cur[idx+1:]
		if cur == "" {
			return false
		}
	}
}

// Config holds the parsed upstream proxy configuration.
type Config struct {
	UpstreamURL  *url.URL
	UpstreamAddr string
	ProxyAuth    string
	InsecureTLS  bool
}

// ParseUpstream parses and validates an upstream proxy URL (https:// or http://).
func ParseUpstream(rawURL string, insecureTLS bool) (*Config, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("upstream proxy URL is empty")
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("parse upstream proxy URL: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("unsupported upstream proxy scheme %q (expected https or http)", u.Scheme)
	}
	u.Scheme = scheme

	host := u.Hostname()
	if host == "" {
		return nil, errors.New("upstream proxy URL missing hostname")
	}

	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}

	var proxyAuth string
	if u.User != nil {
		username := u.User.Username()
		password, _ := u.User.Password()
		creds := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		proxyAuth = "Basic " + creds
	}

	return &Config{
		UpstreamURL:  u,
		UpstreamAddr: net.JoinHostPort(host, port),
		ProxyAuth:    proxyAuth,
		InsecureTLS:  insecureTLS,
	}, nil
}

// RedactedUpstream returns the upstream URL with any password masked for logging.
func (c *Config) RedactedUpstream() string {
	if c == nil || c.UpstreamURL == nil {
		return ""
	}
	return c.UpstreamURL.Redacted()
}

// Option configures optional Relay behavior.
type Option func(*Relay)

// WithMatcher enables PAC-based split routing: matched hosts go through the
// upstream proxy, and unmatched hosts are connected directly from the local proxy.
func WithMatcher(m Matcher) Option {
	return func(r *Relay) {
		r.matcher = m
	}
}

// Relay is an unauthenticated local HTTP/HTTPS proxy that routes traffic to an
// authenticated upstream HTTPS/HTTP proxy (for all requests or only PAC-matched hosts).
type Relay struct {
	cfg               *Config
	matcher           Matcher
	upstreamTransport *http.Transport
	directTransport   *http.Transport
	dialer            *net.Dialer
	upstreamTLSConf   *tls.Config
}

// NewRelay constructs a proxy Relay from a validated Config.
func NewRelay(cfg *Config, opts ...Option) (*Relay, error) {
	if cfg == nil || cfg.UpstreamURL == nil {
		return nil, errors.New("proxy config is required")
	}

	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: 30 * time.Second,
	}

	upstreamTransport := &http.Transport{
		Proxy:                 http.ProxyURL(cfg.UpstreamURL),
		DialContext:           dialer.DialContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.InsecureTLS, //nolint:gosec // user-controlled option for self-signed upstream certs
			NextProtos:         []string{"http/1.1"},
		},
	}

	directTransport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	upstreamTLSConf := &tls.Config{
		ServerName:         cfg.UpstreamURL.Hostname(),
		InsecureSkipVerify: cfg.InsecureTLS, //nolint:gosec // user-controlled option for self-signed upstream certs
		NextProtos:         []string{"http/1.1"},
	}

	r := &Relay{
		cfg:               cfg,
		upstreamTransport: upstreamTransport,
		directTransport:   directTransport,
		dialer:            dialer,
		upstreamTLSConf:   upstreamTLSConf,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r, nil
}

// Close closes idle upstream and direct connections.
func (r *Relay) Close() {
	r.upstreamTransport.CloseIdleConnections()
	r.directTransport.CloseIdleConnections()
}

// ServeHTTP handles incoming proxy requests (both CONNECT tunnels and plain HTTP requests).
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodConnect {
		r.handleConnect(w, req)
		return
	}
	r.handleHTTP(w, req)
}

func (r *Relay) shouldUseUpstream(host string) (bool, error) {
	if r.matcher == nil {
		return true, nil
	}
	return r.matcher.ShouldProxy(host)
}

func (r *Relay) handleHTTP(w http.ResponseWriter, req *http.Request) {
	if !req.URL.IsAbs() {
		http.Error(w, "proxy requires an absolute URL or CONNECT request", http.StatusBadRequest)
		return
	}

	targetHost := req.URL.Hostname()
	if targetHost == "" {
		targetHost = req.Host
	}

	useUpstream, err := r.shouldUseUpstream(targetHost)
	if err != nil {
		log.Printf("proxy HTTP routing error for %s: %v", req.URL.Redacted(), err)
		http.Error(w, fmt.Sprintf("proxy routing error: %v", err), http.StatusBadGateway)
		return
	}

	route := "direct"
	tr := r.directTransport
	if useUpstream {
		route = "upstream"
		tr = r.upstreamTransport
	}

	log.Printf("proxy HTTP %s %s (%s) from %s", req.Method, req.URL.Redacted(), route, req.RemoteAddr)

	outReq := req.Clone(req.Context())
	outReq.RequestURI = ""
	stripHopByHopHeaders(outReq.Header)

	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		log.Printf("proxy HTTP error (%s) for %s: %v", route, req.URL.Redacted(), err)
		http.Error(w, fmt.Sprintf("%s proxy error: %v", route, err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	copyHeader(w.Header(), resp.Header)
	stripHopByHopHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)

	if _, err := io.Copy(w, resp.Body); err != nil {
		log.Printf("proxy HTTP body copy error for %s: %v", req.URL.Redacted(), err)
	}
}

func (r *Relay) handleConnect(w http.ResponseWriter, req *http.Request) {
	target := req.Host
	if target == "" {
		target = req.URL.Host
	}
	if target == "" {
		http.Error(w, "CONNECT target host is required", http.StatusBadRequest)
		return
	}

	useUpstream, err := r.shouldUseUpstream(target)
	if err != nil {
		log.Printf("proxy CONNECT routing error for %s: %v", target, err)
		http.Error(w, fmt.Sprintf("proxy routing error: %v", err), http.StatusBadGateway)
		return
	}

	route := "direct"
	if useUpstream {
		route = "upstream"
	}
	log.Printf("proxy CONNECT %s (%s) from %s", target, route, req.RemoteAddr)

	var remoteConn net.Conn
	var remoteBuf *bufio.Reader
	if useUpstream {
		remoteConn, remoteBuf, err = r.openUpstreamTunnel(req, target)
	} else {
		remoteConn, err = r.openDirectTunnel(req, target)
	}
	if err != nil {
		log.Printf("proxy CONNECT error (%s) for %s: %v", route, target, err)
		http.Error(w, fmt.Sprintf("%s proxy tunnel failed: %v", route, err), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = remoteConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientRW, err := hijacker.Hijack()
	if err != nil {
		_ = remoteConn.Close()
		http.Error(w, fmt.Sprintf("hijack failed: %v", err), http.StatusInternalServerError)
		return
	}

	// Clear any deadlines inherited from http.Server before starting the long-lived tunnel.
	_ = clientConn.SetDeadline(time.Time{})

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = remoteConn.Close()
		return
	}

	var clientReader io.Reader = clientConn
	if clientRW != nil && clientRW.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(clientRW.Reader, clientConn)
	}

	var remoteReader io.Reader = remoteConn
	if remoteBuf != nil && remoteBuf.Buffered() > 0 {
		remoteReader = io.MultiReader(remoteBuf, remoteConn)
	}

	relayBidirectional(clientConn, clientReader, remoteConn, remoteReader)
}

func (r *Relay) openDirectTunnel(req *http.Request, target string) (net.Conn, error) {
	conn, err := r.dialer.DialContext(req.Context(), "tcp", target)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", target, err)
	}
	return conn, nil
}

func (r *Relay) openUpstreamTunnel(req *http.Request, target string) (net.Conn, *bufio.Reader, error) {
	rawConn, err := r.dialer.DialContext(req.Context(), "tcp", r.cfg.UpstreamAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("dial %s: %w", r.cfg.UpstreamAddr, err)
	}

	upstreamConn := rawConn
	if r.cfg.UpstreamURL.Scheme == "https" {
		tlsConn := tls.Client(rawConn, r.upstreamTLSConf.Clone())
		if err := tlsConn.HandshakeContext(req.Context()); err != nil {
			_ = rawConn.Close()
			return nil, nil, fmt.Errorf("TLS handshake with %s: %w", r.cfg.UpstreamAddr, err)
		}
		upstreamConn = tlsConn
	}

	_ = upstreamConn.SetDeadline(time.Now().Add(defaultDialTimeout))

	connectReq := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	if r.cfg.ProxyAuth != "" {
		connectReq.Header.Set("Proxy-Authorization", r.cfg.ProxyAuth)
	}

	if err := connectReq.Write(upstreamConn); err != nil {
		_ = upstreamConn.Close()
		return nil, nil, fmt.Errorf("write CONNECT: %w", err)
	}

	br := bufio.NewReader(upstreamConn)
	resp, err := http.ReadResponse(br, connectReq)
	if err != nil {
		_ = upstreamConn.Close()
		return nil, nil, fmt.Errorf("read CONNECT response: %w", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = upstreamConn.Close()
		return nil, nil, fmt.Errorf("upstream returned status %s", resp.Status)
	}

	_ = upstreamConn.SetDeadline(time.Time{})
	return upstreamConn, br, nil
}

type writeCloser interface {
	CloseWrite() error
}

func relayBidirectional(clientConn net.Conn, clientReader io.Reader, upstreamConn net.Conn, upstreamReader io.Reader) {
	var wg sync.WaitGroup
	wg.Add(2)

	copySide := func(dst net.Conn, src io.Reader, peer net.Conn) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		if err == nil {
			if wc, ok := dst.(writeCloser); ok {
				_ = wc.CloseWrite()
				return
			}
		}
		_ = dst.Close()
		_ = peer.Close()
	}

	go copySide(upstreamConn, clientReader, clientConn)
	go copySide(clientConn, upstreamReader, upstreamConn)

	wg.Wait()
	_ = clientConn.Close()
	_ = upstreamConn.Close()
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailers",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopByHopHeaders(h http.Header) {
	if conn := h.Get("Connection"); conn != "" {
		for field := range strings.SplitSeq(conn, ",") {
			if name := strings.TrimSpace(field); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}

func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}
