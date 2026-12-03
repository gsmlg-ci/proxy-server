package proxy

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"golang.org/x/net/http2"
)

// Protocol selects the HTTP transport protocol used to talk to the upstream proxy.
type Protocol string

const (
	ProtocolAuto  Protocol = "auto"
	ProtocolHTTP1 Protocol = "h1"
	ProtocolHTTP2 Protocol = "h2"
	ProtocolHTTP3 Protocol = "h3"
)

// NormalizeProtocol validates and normalizes an upstream protocol name.
func NormalizeProtocol(raw string) (Protocol, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return ProtocolAuto, nil
	case "h1", "http1", "http/1.1", "http1.1":
		return ProtocolHTTP1, nil
	case "h2", "http2", "http/2":
		return ProtocolHTTP2, nil
	case "h3", "http3", "http/3", "quic":
		return ProtocolHTTP3, nil
	default:
		return "", fmt.Errorf("unsupported upstream protocol %q (expected auto, h1, h2, or h3)", raw)
	}
}

// Config holds the parsed upstream proxy configuration.
type Config struct {
	UpstreamURL  *url.URL
	TransportURL *url.URL
	UpstreamAddr string
	ProxyAuth    string
	InsecureTLS  bool
	Protocol     Protocol
}

// ParseUpstream parses and validates an upstream proxy URL (https://, http://, h2://, or h3://).
func ParseUpstream(rawURL string, insecureTLS bool) (*Config, error) {
	return ParseUpstreamWithProtocol(rawURL, "", insecureTLS)
}

// ParseUpstreamWithProtocol parses an upstream proxy URL with an optional protocol override.
func ParseUpstreamWithProtocol(rawURL, rawProtocol string, insecureTLS bool) (*Config, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("upstream proxy URL is empty")
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("parse upstream proxy URL: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "h2", "h3":
	default:
		return nil, fmt.Errorf("unsupported upstream proxy scheme %q (expected https, http, h2, or h3)", u.Scheme)
	}
	u.Scheme = scheme

	host := u.Hostname()
	if host == "" {
		return nil, errors.New("upstream proxy URL missing hostname")
	}

	proto, err := NormalizeProtocol(rawProtocol)
	if err != nil {
		return nil, err
	}

	switch scheme {
	case "http":
		if proto == ProtocolHTTP2 || proto == ProtocolHTTP3 {
			return nil, fmt.Errorf("upstream protocol %s requires an https://, h2://, or h3:// URL", proto)
		}
		proto = ProtocolHTTP1
	case "h2":
		if proto != ProtocolAuto && proto != ProtocolHTTP2 {
			return nil, fmt.Errorf("h2:// upstream URL conflicts with protocol %s", proto)
		}
		proto = ProtocolHTTP2
	case "h3":
		if proto != ProtocolAuto && proto != ProtocolHTTP3 {
			return nil, fmt.Errorf("h3:// upstream URL conflicts with protocol %s", proto)
		}
		proto = ProtocolHTTP3
	}

	port := u.Port()
	if port == "" {
		if scheme == "http" {
			port = "80"
		} else {
			port = "443"
		}
	}

	var proxyAuth string
	if u.User != nil {
		username := u.User.Username()
		password, _ := u.User.Password()
		creds := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		proxyAuth = "Basic " + creds
	}

	transportURL := *u
	if scheme == "h2" || scheme == "h3" {
		transportURL.Scheme = "https"
	}

	return &Config{
		UpstreamURL:  u,
		TransportURL: &transportURL,
		UpstreamAddr: net.JoinHostPort(host, port),
		ProxyAuth:    proxyAuth,
		InsecureTLS:  insecureTLS,
		Protocol:     proto,
	}, nil
}

// RedactedUpstream returns the upstream URL with any password masked for logging.
func (c *Config) RedactedUpstream() string {
	if c == nil || c.UpstreamURL == nil {
		return ""
	}
	return c.UpstreamURL.Redacted()
}

type h2Pool struct {
	cfg       *Config
	dialer    *net.Dialer
	tlsConf   *tls.Config
	transport *http2.Transport

	mu sync.Mutex
	cc *http2.ClientConn
}

func newH2Pool(cfg *Config, dialer *net.Dialer) *h2Pool {
	return &h2Pool{
		cfg:    cfg,
		dialer: dialer,
		tlsConf: &tls.Config{
			ServerName:         cfg.UpstreamURL.Hostname(),
			InsecureSkipVerify: cfg.InsecureTLS, //nolint:gosec // user-controlled option for self-signed upstream certs
			NextProtos:         []string{"h2"},
		},
		transport: &http2.Transport{
			AllowHTTP: true,
		},
	}
}

func (p *h2Pool) getConn(ctx context.Context) (*http2.ClientConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.cc != nil && p.cc.CanTakeNewRequest() {
		return p.cc, nil
	}

	rawConn, err := p.dialer.DialContext(ctx, "tcp", p.cfg.UpstreamAddr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", p.cfg.UpstreamAddr, err)
	}

	tlsConn := tls.Client(rawConn, p.tlsConf.Clone())
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("TLS handshake with %s: %w", p.cfg.UpstreamAddr, err)
	}
	if proto := tlsConn.ConnectionState().NegotiatedProtocol; proto != "h2" {
		_ = tlsConn.Close()
		return nil, fmt.Errorf("upstream %s negotiated %q instead of h2", p.cfg.UpstreamAddr, proto)
	}

	cc, err := p.transport.NewClientConn(tlsConn)
	if err != nil {
		_ = tlsConn.Close()
		return nil, fmt.Errorf("init HTTP/2 client conn: %w", err)
	}
	p.cc = cc
	return cc, nil
}

func (p *h2Pool) setConnFromTLS(tlsConn *tls.Conn) (*http2.ClientConn, error) {
	cc, err := p.transport.NewClientConn(tlsConn)
	if err != nil {
		return nil, fmt.Errorf("init HTTP/2 client conn: %w", err)
	}
	p.mu.Lock()
	if p.cc != nil && p.cc != cc {
		_ = p.cc.Close()
	}
	p.cc = cc
	p.mu.Unlock()
	return cc, nil
}

func (p *h2Pool) cachedConn() *http2.ClientConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cc != nil && p.cc.CanTakeNewRequest() {
		return p.cc
	}
	return nil
}

func (p *h2Pool) invalidate(cc *http2.ClientConn) {
	p.mu.Lock()
	if p.cc == cc {
		p.cc = nil
	}
	p.mu.Unlock()
	if cc != nil {
		_ = cc.Close()
	}
}

func (p *h2Pool) close() {
	p.mu.Lock()
	cc := p.cc
	p.cc = nil
	p.mu.Unlock()
	if cc != nil {
		_ = cc.Close()
	}
}

type h3Pool struct {
	cfg       *Config
	tlsConf   *tls.Config
	quicConf  *quic.Config
	transport *http3.Transport

	mu sync.Mutex
	cc *http3.ClientConn
}

func newH3Pool(cfg *Config) *h3Pool {
	tlsConf := &tls.Config{
		ServerName:         cfg.UpstreamURL.Hostname(),
		InsecureSkipVerify: cfg.InsecureTLS, //nolint:gosec // user-controlled option for self-signed upstream certs
		NextProtos:         []string{http3.NextProtoH3},
	}
	quicConf := &quic.Config{
		KeepAlivePeriod: 15 * time.Second,
		MaxIdleTimeout:  60 * time.Second,
	}
	return &h3Pool{
		cfg:      cfg,
		tlsConf:  tlsConf,
		quicConf: quicConf,
		transport: &http3.Transport{
			TLSClientConfig: tlsConf,
			QUICConfig:      quicConf,
		},
	}
}

func (p *h3Pool) getConn(ctx context.Context) (*http3.ClientConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.cc != nil && p.cc.Context().Err() == nil {
		return p.cc, nil
	}

	dialCtx, cancel := context.WithTimeout(ctx, defaultDialTimeout)
	defer cancel()

	qconn, err := quic.DialAddr(dialCtx, p.cfg.UpstreamAddr, p.tlsConf.Clone(), p.quicConf)
	if err != nil {
		return nil, fmt.Errorf("QUIC dial %s: %w", p.cfg.UpstreamAddr, err)
	}

	cc := p.transport.NewClientConn(qconn)
	p.cc = cc
	return cc, nil
}

func (p *h3Pool) invalidate(cc *http3.ClientConn) {
	p.mu.Lock()
	if p.cc == cc {
		p.cc = nil
	}
	p.mu.Unlock()
	if cc != nil {
		_ = cc.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
	}
}

func (p *h3Pool) close() {
	p.mu.Lock()
	cc := p.cc
	p.cc = nil
	p.mu.Unlock()
	if cc != nil {
		_ = cc.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
	}
	_ = p.transport.Close()
}

type h2Tunnel struct {
	r      io.ReadCloser
	w      *io.PipeWriter
	cancel context.CancelFunc
	once   sync.Once
}

func (t *h2Tunnel) Read(b []byte) (int, error)  { return t.r.Read(b) }
func (t *h2Tunnel) Write(b []byte) (int, error) { return t.w.Write(b) }
func (t *h2Tunnel) CloseWrite() error           { return t.w.Close() }

func (t *h2Tunnel) Close() error {
	t.once.Do(func() {
		_ = t.w.Close()
		_ = t.r.Close()
		t.cancel()
	})
	return nil
}

type h3Tunnel struct {
	str    *http3.RequestStream
	resp   *http.Response
	cancel context.CancelFunc
	once   sync.Once
}

func (t *h3Tunnel) Read(b []byte) (int, error)  { return t.str.Read(b) }
func (t *h3Tunnel) Write(b []byte) (int, error) { return t.str.Write(b) }
func (t *h3Tunnel) CloseWrite() error           { return t.str.Close() }

func (t *h3Tunnel) Close() error {
	t.once.Do(func() {
		_ = t.str.Close()
		if t.resp != nil && t.resp.Body != nil {
			_ = t.resp.Body.Close()
		}
		t.str.CancelRead(quic.StreamErrorCode(http3.ErrCodeNoError))
		t.cancel()
	})
	return nil
}
