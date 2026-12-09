package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go/http3"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const defaultDialTimeout = 30 * time.Second

// Option configures optional Relay behavior.
type Option func(*Relay)

// WithMatcher enables PAC-based split routing: matched hosts go through the
// upstream proxy, and unmatched hosts are connected directly from the local proxy.
func WithMatcher(m Matcher) Option {
	return func(r *Relay) {
		r.matcher = m
	}
}

// WithLogger configures the zap logger used by Relay for proxy access and error logs.
func WithLogger(logger *zap.Logger) Option {
	return func(r *Relay) {
		if logger != nil {
			r.logger = logger
		}
	}
}

// Relay is an unauthenticated local HTTP/HTTPS proxy that routes traffic to an
// authenticated upstream HTTPS/HTTP/H2/H3 proxy (for all requests or only PAC-matched hosts).
type Relay struct {
	cfg               *Config
	matcher           Matcher
	logger            *zap.Logger
	upstreamTransport *http.Transport
	directTransport   *http.Transport
	dialer            *net.Dialer
	upstreamTLSConf   *tls.Config
	h2                *h2Pool
	h3                *h3Pool

	autoMu   sync.Mutex
	autoIsH1 bool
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

	proxyURL := cfg.TransportURL
	if proxyURL == nil {
		proxyURL = cfg.UpstreamURL
	}

	upstreamTransport := &http.Transport{
		Proxy:                 http.ProxyURL(proxyURL),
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

	nextProtos := []string{"http/1.1"}
	if cfg.Protocol == ProtocolAuto {
		nextProtos = []string{"h2", "http/1.1"}
	}

	upstreamTLSConf := &tls.Config{
		ServerName:         cfg.UpstreamURL.Hostname(),
		InsecureSkipVerify: cfg.InsecureTLS, //nolint:gosec // user-controlled option for self-signed upstream certs
		NextProtos:         nextProtos,
	}

	r := &Relay{
		cfg:               cfg,
		logger:            zap.NewNop(),
		upstreamTransport: upstreamTransport,
		directTransport:   directTransport,
		dialer:            dialer,
		upstreamTLSConf:   upstreamTLSConf,
		h2:                newH2Pool(cfg, dialer),
		h3:                newH3Pool(cfg),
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
	r.h2.close()
	r.h3.close()
}

// ServeHTTP handles incoming proxy requests (both CONNECT tunnels and plain HTTP requests).
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodConnect {
		r.handleConnect(w, req)
		return
	}
	r.handleHTTP(w, req)
}

func (r *Relay) resolveRoute(host string) (bool, string, error) {
	if r.matcher == nil {
		return true, RuleAll, nil
	}
	if dm, ok := r.matcher.(DetailedMatcher); ok {
		return dm.MatchRoute(host)
	}
	ok, err := r.matcher.ShouldProxy(host)
	if err != nil {
		return false, "", err
	}
	if ok {
		return true, "matched", nil
	}
	return false, RuleDefault, nil
}

type countingReadCloser struct {
	io.ReadCloser
	n atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

func (r *Relay) handleHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	target := req.URL.Redacted()

	if !req.URL.IsAbs() {
		http.Error(w, "proxy requires an absolute URL or CONNECT request", http.StatusBadRequest)
		r.logger.Warn("proxy request",
			zap.String("method", req.Method),
			zap.String("target", target),
			zap.Int("status", http.StatusBadRequest),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.String("error", "proxy requires an absolute URL or CONNECT request"),
		)
		return
	}

	targetHost := req.URL.Hostname()
	if targetHost == "" {
		targetHost = req.Host
	}

	useUpstream, rule, err := r.resolveRoute(targetHost)
	if err != nil {
		http.Error(w, fmt.Sprintf("proxy routing error: %v", err), http.StatusBadGateway)
		r.logger.Error("proxy request",
			zap.String("method", req.Method),
			zap.String("target", target),
			zap.Int("status", http.StatusBadGateway),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.Error(err),
		)
		return
	}

	route := "direct"
	proto := "direct"
	if useUpstream {
		route = "upstream"
		proto = string(r.cfg.Protocol)
	}

	outReq := req.Clone(req.Context())
	outReq.RequestURI = ""
	stripHopByHopHeaders(outReq.Header)

	var bodyCounter *countingReadCloser
	if outReq.Body != nil && outReq.Body != http.NoBody {
		bodyCounter = &countingReadCloser{ReadCloser: outReq.Body}
		outReq.Body = bodyCounter
	}

	var resp *http.Response
	if useUpstream {
		var usedProto Protocol
		resp, usedProto, err = r.roundTripUpstream(outReq)
		if usedProto != "" {
			proto = string(usedProto)
		}
	} else {
		resp, err = r.directTransport.RoundTrip(outReq)
	}

	var tx int64
	if bodyCounter != nil {
		tx = bodyCounter.n.Load()
	}

	if err != nil {
		http.Error(w, fmt.Sprintf("%s proxy error: %v", route, err), http.StatusBadGateway)
		r.logger.Error("proxy request",
			zap.String("method", req.Method),
			zap.String("target", target),
			zap.String("route", route),
			zap.String("proto", proto),
			zap.String("rule", rule),
			zap.Int("status", http.StatusBadGateway),
			zap.Int64("tx", tx),
			zap.Int64("rx", 0),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.Error(err),
		)
		return
	}
	defer resp.Body.Close()

	copyHeader(w.Header(), resp.Header)
	stripHopByHopHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)

	rx, copyErr := io.Copy(w, resp.Body)
	if copyErr != nil {
		r.logger.Warn("proxy request",
			zap.String("method", req.Method),
			zap.String("target", target),
			zap.String("route", route),
			zap.String("proto", proto),
			zap.String("rule", rule),
			zap.Int("status", resp.StatusCode),
			zap.Int64("tx", tx),
			zap.Int64("rx", rx),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.Error(copyErr),
		)
		return
	}

	r.logger.Info("proxy request",
		zap.String("method", req.Method),
		zap.String("target", target),
		zap.String("route", route),
		zap.String("proto", proto),
		zap.String("rule", rule),
		zap.Int("status", resp.StatusCode),
		zap.Int64("tx", tx),
		zap.Int64("rx", rx),
		zap.Duration("dur", time.Since(start)),
		zap.String("client", req.RemoteAddr),
	)
}

func (r *Relay) roundTripUpstream(outReq *http.Request) (*http.Response, Protocol, error) {
	switch r.cfg.Protocol {
	case ProtocolHTTP1:
		resp, err := r.upstreamTransport.RoundTrip(outReq)
		return resp, ProtocolHTTP1, err
	case ProtocolHTTP2:
		resp, err := r.roundTripH2(outReq)
		return resp, ProtocolHTTP2, err
	case ProtocolHTTP3:
		resp, err := r.roundTripH3(outReq)
		return resp, ProtocolHTTP3, err
	case ProtocolAuto:
		if r.cfg.UpstreamURL.Scheme == "http" {
			resp, err := r.upstreamTransport.RoundTrip(outReq)
			return resp, ProtocolHTTP1, err
		}
		if cc := r.h2.cachedConn(); cc != nil {
			r.attachUpstreamAuth(outReq)
			resp, err := cc.RoundTrip(outReq)
			if err == nil {
				return resp, ProtocolHTTP2, nil
			}
			r.h2.invalidate(cc)
		}
		r.autoMu.Lock()
		isH1 := r.autoIsH1
		r.autoMu.Unlock()
		if isH1 {
			resp, err := r.upstreamTransport.RoundTrip(outReq)
			return resp, ProtocolHTTP1, err
		}

		// Probe ALPN once to discover h2 vs http/1.1.
		tlsConn, proto, err := r.dialUpstreamTLS(outReq.Context())
		if err != nil {
			return nil, ProtocolAuto, err
		}
		if proto == "h2" {
			cc, err := r.h2.setConnFromTLS(tlsConn)
			if err != nil {
				_ = tlsConn.Close()
				return nil, ProtocolHTTP2, err
			}
			r.attachUpstreamAuth(outReq)
			resp, err := cc.RoundTrip(outReq)
			return resp, ProtocolHTTP2, err
		}
		_ = tlsConn.Close()
		r.autoMu.Lock()
		r.autoIsH1 = true
		r.autoMu.Unlock()
		resp, err := r.upstreamTransport.RoundTrip(outReq)
		return resp, ProtocolHTTP1, err
	default:
		resp, err := r.upstreamTransport.RoundTrip(outReq)
		return resp, ProtocolHTTP1, err
	}
}

func (r *Relay) attachUpstreamAuth(req *http.Request) {
	if r.cfg.ProxyAuth != "" {
		req.Header.Set("Proxy-Authorization", r.cfg.ProxyAuth)
	}
}

func (r *Relay) roundTripH2(outReq *http.Request) (*http.Response, error) {
	cc, err := r.h2.getConn(outReq.Context())
	if err != nil {
		return nil, err
	}
	r.attachUpstreamAuth(outReq)
	resp, err := cc.RoundTrip(outReq)
	if err != nil {
		r.h2.invalidate(cc)
		if !cc.CanTakeNewRequest() {
			if cc2, err2 := r.h2.getConn(outReq.Context()); err2 == nil {
				return cc2.RoundTrip(outReq)
			}
		}
		return nil, err
	}
	return resp, nil
}

func (r *Relay) roundTripH3(outReq *http.Request) (*http.Response, error) {
	cc, err := r.h3.getConn(outReq.Context())
	if err != nil {
		return nil, err
	}
	r.attachUpstreamAuth(outReq)
	resp, err := cc.RoundTrip(outReq)
	if err != nil {
		r.h3.invalidate(cc)
		if cc2, err2 := r.h3.getConn(outReq.Context()); err2 == nil {
			return cc2.RoundTrip(outReq)
		}
		return nil, err
	}
	return resp, nil
}

func (r *Relay) handleConnect(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	target := req.Host
	if target == "" {
		target = req.URL.Host
	}
	if target == "" {
		http.Error(w, "CONNECT target host is required", http.StatusBadRequest)
		r.logger.Warn("proxy request",
			zap.String("method", http.MethodConnect),
			zap.String("target", ""),
			zap.Int("status", http.StatusBadRequest),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.String("error", "CONNECT target host is required"),
		)
		return
	}

	useUpstream, rule, err := r.resolveRoute(target)
	if err != nil {
		http.Error(w, fmt.Sprintf("proxy routing error: %v", err), http.StatusBadGateway)
		r.logger.Error("proxy request",
			zap.String("method", http.MethodConnect),
			zap.String("target", target),
			zap.Int("status", http.StatusBadGateway),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.Error(err),
		)
		return
	}

	route := "direct"
	proto := "direct"
	if useUpstream {
		route = "upstream"
		proto = string(r.cfg.Protocol)
	}

	var remotePeer io.ReadWriteCloser
	var remoteReader io.Reader
	if useUpstream {
		var usedProto Protocol
		remotePeer, remoteReader, usedProto, err = r.openUpstreamTunnel(req, target)
		if usedProto != "" {
			proto = string(usedProto)
		}
	} else {
		var conn net.Conn
		conn, err = r.openDirectTunnel(req, target)
		remotePeer = conn
		remoteReader = conn
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("%s proxy tunnel failed: %v", route, err), http.StatusBadGateway)
		r.logger.Error("proxy request",
			zap.String("method", http.MethodConnect),
			zap.String("target", target),
			zap.String("route", route),
			zap.String("proto", proto),
			zap.String("rule", rule),
			zap.Int("status", http.StatusBadGateway),
			zap.Int64("tx", 0),
			zap.Int64("rx", 0),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.Error(err),
		)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = remotePeer.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		r.logger.Error("proxy request",
			zap.String("method", http.MethodConnect),
			zap.String("target", target),
			zap.String("route", route),
			zap.String("proto", proto),
			zap.String("rule", rule),
			zap.Int("status", http.StatusInternalServerError),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.String("error", "hijacking not supported"),
		)
		return
	}

	clientConn, clientRW, err := hijacker.Hijack()
	if err != nil {
		_ = remotePeer.Close()
		http.Error(w, fmt.Sprintf("hijack failed: %v", err), http.StatusInternalServerError)
		r.logger.Error("proxy request",
			zap.String("method", http.MethodConnect),
			zap.String("target", target),
			zap.String("route", route),
			zap.String("proto", proto),
			zap.String("rule", rule),
			zap.Int("status", http.StatusInternalServerError),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.Error(err),
		)
		return
	}

	// Clear any deadlines inherited from http.Server before starting the long-lived tunnel.
	_ = clientConn.SetDeadline(time.Time{})

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = remotePeer.Close()
		r.logger.Warn("proxy request",
			zap.String("method", http.MethodConnect),
			zap.String("target", target),
			zap.String("route", route),
			zap.String("proto", proto),
			zap.String("rule", rule),
			zap.Int("status", http.StatusOK),
			zap.Duration("dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
			zap.Error(err),
		)
		return
	}

	if r.logger.Core().Enabled(zapcore.DebugLevel) {
		r.logger.Debug("connect open",
			zap.String("target", target),
			zap.String("route", route),
			zap.String("proto", proto),
			zap.String("rule", rule),
			zap.Duration("dial_dur", time.Since(start)),
			zap.String("client", req.RemoteAddr),
		)
	}

	var clientReader io.Reader = clientConn
	if clientRW != nil && clientRW.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(clientRW.Reader, clientConn)
	}

	tx, rx := relayBidirectional(clientConn, clientReader, remotePeer, remoteReader)
	r.logger.Info("proxy request",
		zap.String("method", http.MethodConnect),
		zap.String("target", target),
		zap.String("route", route),
		zap.String("proto", proto),
		zap.String("rule", rule),
		zap.Int("status", http.StatusOK),
		zap.Int64("tx", tx),
		zap.Int64("rx", rx),
		zap.Duration("dur", time.Since(start)),
		zap.String("client", req.RemoteAddr),
	)
}

func (r *Relay) openDirectTunnel(req *http.Request, target string) (net.Conn, error) {
	conn, err := r.dialer.DialContext(req.Context(), "tcp", target)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", target, err)
	}
	return conn, nil
}

func (r *Relay) dialUpstreamTLS(ctx context.Context) (*tls.Conn, string, error) {
	rawConn, err := r.dialer.DialContext(ctx, "tcp", r.cfg.UpstreamAddr)
	if err != nil {
		return nil, "", fmt.Errorf("dial %s: %w", r.cfg.UpstreamAddr, err)
	}
	tlsConn := tls.Client(rawConn, r.upstreamTLSConf.Clone())
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, "", fmt.Errorf("TLS handshake with %s: %w", r.cfg.UpstreamAddr, err)
	}
	return tlsConn, tlsConn.ConnectionState().NegotiatedProtocol, nil
}

func (r *Relay) openUpstreamTunnel(req *http.Request, target string) (io.ReadWriteCloser, io.Reader, Protocol, error) {
	switch r.cfg.Protocol {
	case ProtocolHTTP1:
		rwc, rd, err := r.openHTTP1UpstreamTunnel(req, target)
		return rwc, rd, ProtocolHTTP1, err
	case ProtocolHTTP2:
		t, err := r.openH2UpstreamTunnel(req, target)
		return t, t, ProtocolHTTP2, err
	case ProtocolHTTP3:
		t, err := r.openH3UpstreamTunnel(req, target)
		return t, t, ProtocolHTTP3, err
	case ProtocolAuto:
		if r.cfg.UpstreamURL.Scheme == "http" {
			rwc, rd, err := r.openHTTP1UpstreamTunnel(req, target)
			return rwc, rd, ProtocolHTTP1, err
		}
		if cc := r.h2.cachedConn(); cc != nil {
			t, err := r.openH2TunnelOnConn(req, cc, target)
			if err == nil {
				return t, t, ProtocolHTTP2, nil
			}
			r.h2.invalidate(cc)
		}
		r.autoMu.Lock()
		isH1 := r.autoIsH1
		r.autoMu.Unlock()
		if isH1 {
			rwc, rd, err := r.openHTTP1UpstreamTunnel(req, target)
			return rwc, rd, ProtocolHTTP1, err
		}

		tlsConn, proto, err := r.dialUpstreamTLS(req.Context())
		if err != nil {
			return nil, nil, ProtocolAuto, err
		}
		if proto == "h2" {
			cc, err := r.h2.setConnFromTLS(tlsConn)
			if err != nil {
				_ = tlsConn.Close()
				return nil, nil, ProtocolHTTP2, err
			}
			t, err := r.openH2TunnelOnConn(req, cc, target)
			return t, t, ProtocolHTTP2, err
		}
		r.autoMu.Lock()
		r.autoIsH1 = true
		r.autoMu.Unlock()
		rwc, rd, err := r.sendHTTP1Connect(tlsConn, target)
		return rwc, rd, ProtocolHTTP1, err
	default:
		rwc, rd, err := r.openHTTP1UpstreamTunnel(req, target)
		return rwc, rd, ProtocolHTTP1, err
	}
}

func (r *Relay) openHTTP1UpstreamTunnel(req *http.Request, target string) (io.ReadWriteCloser, io.Reader, error) {
	rawConn, err := r.dialer.DialContext(req.Context(), "tcp", r.cfg.UpstreamAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("dial %s: %w", r.cfg.UpstreamAddr, err)
	}

	upstreamConn := rawConn
	if r.cfg.TransportURL.Scheme == "https" {
		tlsConn := tls.Client(rawConn, r.upstreamTLSConf.Clone())
		if err := tlsConn.HandshakeContext(req.Context()); err != nil {
			_ = rawConn.Close()
			return nil, nil, fmt.Errorf("TLS handshake with %s: %w", r.cfg.UpstreamAddr, err)
		}
		upstreamConn = tlsConn
	}
	return r.sendHTTP1Connect(upstreamConn, target)
}

func (r *Relay) sendHTTP1Connect(upstreamConn net.Conn, target string) (io.ReadWriteCloser, io.Reader, error) {
	_ = upstreamConn.SetDeadline(time.Now().Add(defaultDialTimeout))

	connectReq := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	r.attachUpstreamAuth(connectReq)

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

	var reader io.Reader = upstreamConn
	if br.Buffered() > 0 {
		reader = io.MultiReader(br, upstreamConn)
	}
	return upstreamConn, reader, nil
}

func (r *Relay) openH2UpstreamTunnel(req *http.Request, target string) (*h2Tunnel, error) {
	cc, err := r.h2.getConn(req.Context())
	if err != nil {
		return nil, err
	}
	t, err := r.openH2TunnelOnConn(req, cc, target)
	if err != nil {
		r.h2.invalidate(cc)
		if !cc.CanTakeNewRequest() {
			if cc2, err2 := r.h2.getConn(req.Context()); err2 == nil {
				return r.openH2TunnelOnConn(req, cc2, target)
			}
		}
		return nil, err
	}
	return t, nil
}

func (r *Relay) openH2TunnelOnConn(req *http.Request, cc interface {
	RoundTrip(*http.Request) (*http.Response, error)
}, target string) (*h2Tunnel, error) {
	pr, pw := io.Pipe()
	tunnelCtx, cancel := context.WithCancel(context.Background())

	connectReq := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: target},
		Host:   target,
		Header: make(http.Header),
		Body:   pr,
	}
	r.attachUpstreamAuth(connectReq)

	timer := time.AfterFunc(defaultDialTimeout, cancel)
	stopWatcher := context.AfterFunc(req.Context(), cancel)
	resp, err := cc.RoundTrip(connectReq.WithContext(tunnelCtx))
	stopWatcher()
	timer.Stop()

	if err != nil {
		_ = pw.Close()
		_ = pr.Close()
		cancel()
		return nil, fmt.Errorf("HTTP/2 CONNECT: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = pw.Close()
		_ = resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("upstream returned status %s", resp.Status)
	}

	return &h2Tunnel{
		r:      resp.Body,
		w:      pw,
		cancel: cancel,
	}, nil
}

func (r *Relay) openH3UpstreamTunnel(req *http.Request, target string) (*h3Tunnel, error) {
	cc, err := r.h3.getConn(req.Context())
	if err != nil {
		return nil, err
	}
	t, err := r.openH3TunnelOnConn(req, cc, target)
	if err != nil {
		r.h3.invalidate(cc)
		if cc2, err2 := r.h3.getConn(req.Context()); err2 == nil {
			return r.openH3TunnelOnConn(req, cc2, target)
		}
		return nil, err
	}
	return t, nil
}

func (r *Relay) openH3TunnelOnConn(req *http.Request, cc interface {
	OpenRequestStream(context.Context) (*http3.RequestStream, error)
}, target string) (*h3Tunnel, error) {
	tunnelCtx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(defaultDialTimeout, cancel)
	stopWatcher := context.AfterFunc(req.Context(), cancel)

	cleanup := func() {
		stopWatcher()
		timer.Stop()
	}

	str, err := cc.OpenRequestStream(tunnelCtx)
	if err != nil {
		cleanup()
		cancel()
		return nil, fmt.Errorf("HTTP/3 open stream: %w", err)
	}

	connectReq := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: target},
		Host:   target,
		Header: make(http.Header),
	}
	r.attachUpstreamAuth(connectReq)

	if err := str.SendRequestHeader(connectReq); err != nil {
		cleanup()
		_ = str.Close()
		cancel()
		return nil, fmt.Errorf("HTTP/3 write CONNECT: %w", err)
	}

	resp, err := str.ReadResponse()
	cleanup()
	if err != nil {
		_ = str.Close()
		cancel()
		return nil, fmt.Errorf("HTTP/3 read CONNECT response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		_ = str.Close()
		cancel()
		return nil, fmt.Errorf("upstream returned status %s", resp.Status)
	}

	return &h3Tunnel{
		str:    str,
		resp:   resp,
		cancel: cancel,
	}, nil
}

type writeCloser interface {
	CloseWrite() error
}

func relayBidirectional(clientPeer io.ReadWriteCloser, clientReader io.Reader, remotePeer io.ReadWriteCloser, remoteReader io.Reader) (tx, rx int64) {
	var wg sync.WaitGroup
	wg.Add(2)

	copySide := func(dst io.ReadWriteCloser, src io.Reader, peer io.ReadWriteCloser, counter *int64) {
		defer wg.Done()
		n, err := io.Copy(dst, src)
		*counter = n
		if err == nil {
			if wc, ok := dst.(writeCloser); ok {
				_ = wc.CloseWrite()
				return
			}
		}
		_ = dst.Close()
		_ = peer.Close()
	}

	go copySide(remotePeer, clientReader, clientPeer, &tx)
	go copySide(clientPeer, remoteReader, remotePeer, &rx)

	wg.Wait()
	_ = clientPeer.Close()
	_ = remotePeer.Close()
	return tx, rx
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
