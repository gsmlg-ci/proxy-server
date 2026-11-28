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

// Relay is an unauthenticated local HTTP/HTTPS proxy that forwards all requests
// and CONNECT tunnels to an authenticated upstream HTTPS/HTTP proxy.
type Relay struct {
	cfg             *Config
	transport       *http.Transport
	dialer          *net.Dialer
	upstreamTLSConf *tls.Config
}

// NewRelay constructs a proxy Relay from a validated Config.
func NewRelay(cfg *Config) (*Relay, error) {
	if cfg == nil || cfg.UpstreamURL == nil {
		return nil, errors.New("proxy config is required")
	}

	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: 30 * time.Second,
	}

	transport := &http.Transport{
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

	upstreamTLSConf := &tls.Config{
		ServerName:         cfg.UpstreamURL.Hostname(),
		InsecureSkipVerify: cfg.InsecureTLS, //nolint:gosec // user-controlled option for self-signed upstream certs
		NextProtos:         []string{"http/1.1"},
	}

	return &Relay{
		cfg:             cfg,
		transport:       transport,
		dialer:          dialer,
		upstreamTLSConf: upstreamTLSConf,
	}, nil
}

// Close closes idle upstream connections.
func (r *Relay) Close() {
	r.transport.CloseIdleConnections()
}

// ServeHTTP handles incoming proxy requests (both CONNECT tunnels and plain HTTP requests).
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodConnect {
		r.handleConnect(w, req)
		return
	}
	r.handleHTTP(w, req)
}

func (r *Relay) handleHTTP(w http.ResponseWriter, req *http.Request) {
	if !req.URL.IsAbs() {
		http.Error(w, "proxy requires an absolute URL or CONNECT request", http.StatusBadRequest)
		return
	}

	log.Printf("proxy HTTP %s %s from %s", req.Method, req.URL.Redacted(), req.RemoteAddr)

	outReq := req.Clone(req.Context())
	outReq.RequestURI = ""
	stripHopByHopHeaders(outReq.Header)

	resp, err := r.transport.RoundTrip(outReq)
	if err != nil {
		log.Printf("proxy HTTP error for %s: %v", req.URL.Redacted(), err)
		http.Error(w, fmt.Sprintf("upstream proxy error: %v", err), http.StatusBadGateway)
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

	log.Printf("proxy CONNECT %s from %s", target, req.RemoteAddr)

	upstreamConn, upstreamBuf, err := r.openUpstreamTunnel(req, target)
	if err != nil {
		log.Printf("proxy CONNECT error for %s: %v", target, err)
		http.Error(w, fmt.Sprintf("upstream proxy tunnel failed: %v", err), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstreamConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientRW, err := hijacker.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		http.Error(w, fmt.Sprintf("hijack failed: %v", err), http.StatusInternalServerError)
		return
	}

	// Clear any deadlines inherited from http.Server before starting the long-lived tunnel.
	_ = clientConn.SetDeadline(time.Time{})

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = upstreamConn.Close()
		return
	}

	var clientReader io.Reader = clientConn
	if clientRW != nil && clientRW.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(clientRW.Reader, clientConn)
	}

	var upstreamReader io.Reader = upstreamConn
	if upstreamBuf != nil && upstreamBuf.Buffered() > 0 {
		upstreamReader = io.MultiReader(upstreamBuf, upstreamConn)
	}

	relayBidirectional(clientConn, clientReader, upstreamConn, upstreamReader)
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
