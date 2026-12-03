package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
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

	"github.com/quic-go/quic-go/http3"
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

// Relay is an unauthenticated local HTTP/HTTPS proxy that routes traffic to an
// authenticated upstream HTTPS/HTTP/H2/H3 proxy (for all requests or only PAC-matched hosts).
type Relay struct {
	cfg               *Config
	matcher           Matcher
	upstreamTransport *http.Transport
	directTransport   *http.Transport
	dialer            *net.Dialer
	upstreamTLSConf   *tls.Config
	h2                *h2Pool
	h3                *h3Pool

	autoMu     sync.Mutex
	autoIsH1   bool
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
	if useUpstream {
		route = "upstream"
	}
	log.Printf("proxy HTTP %s %s (%s) from %s", req.Method, req.URL.Redacted(), route, req.RemoteAddr)

	outReq := req.Clone(req.Context())
	outReq.RequestURI = ""
	stripHopByHopHeaders(outReq.Header)

	var resp *http.Response
	if useUpstream {
		resp, err = r.roundTripUpstream(outReq)
	} else {
		resp, err = r.directTransport.RoundTrip(outReq)
	}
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

func (r *Relay) roundTripUpstream(outReq *http.Request) (*http.Response, error) {
	switch r.cfg.Protocol {
	case ProtocolHTTP1:
		return r.upstreamTransport.RoundTrip(outReq)
	case ProtocolHTTP2:
		return r.roundTripH2(outReq)
	case ProtocolHTTP3:
		return r.roundTripH3(outReq)
	case ProtocolAuto:
		if r.cfg.UpstreamURL.Scheme == "http" {
			return r.upstreamTransport.RoundTrip(outReq)
		}
		if cc := r.h2.cachedConn(); cc != nil {
			r.attachUpstreamAuth(outReq)
			resp, err := cc.RoundTrip(outReq)
			if err == nil {
				return resp, nil
			}
			r.h2.invalidate(cc)
		}
		r.autoMu.Lock()
		isH1 := r.autoIsH1
		r.autoMu.Unlock()
		if isH1 {
			return r.upstreamTransport.RoundTrip(outReq)
		}

		// Probe ALPN once to discover h2 vs http/1.1.
		tlsConn, proto, err := r.dialUpstreamTLS(outReq.Context())
		if err != nil {
			return nil, err
		}
		if proto == "h2" {
			cc, err := r.h2.setConnFromTLS(tlsConn)
			if err != nil {
				_ = tlsConn.Close()
				return nil, err
			}
			r.attachUpstreamAuth(outReq)
			return cc.RoundTrip(outReq)
		}
		_ = tlsConn.Close()
		r.autoMu.Lock()
		r.autoIsH1 = true
		r.autoMu.Unlock()
		return r.upstreamTransport.RoundTrip(outReq)
	default:
		return r.upstreamTransport.RoundTrip(outReq)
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

	var remotePeer io.ReadWriteCloser
	var remoteReader io.Reader
	if useUpstream {
		remotePeer, remoteReader, err = r.openUpstreamTunnel(req, target)
	} else {
		var conn net.Conn
		conn, err = r.openDirectTunnel(req, target)
		remotePeer = conn
		remoteReader = conn
	}
	if err != nil {
		log.Printf("proxy CONNECT error (%s) for %s: %v", route, target, err)
		http.Error(w, fmt.Sprintf("%s proxy tunnel failed: %v", route, err), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = remotePeer.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientRW, err := hijacker.Hijack()
	if err != nil {
		_ = remotePeer.Close()
		http.Error(w, fmt.Sprintf("hijack failed: %v", err), http.StatusInternalServerError)
		return
	}

	// Clear any deadlines inherited from http.Server before starting the long-lived tunnel.
	_ = clientConn.SetDeadline(time.Time{})

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = remotePeer.Close()
		return
	}

	var clientReader io.Reader = clientConn
	if clientRW != nil && clientRW.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(clientRW.Reader, clientConn)
	}

	relayBidirectional(clientConn, clientReader, remotePeer, remoteReader)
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

func (r *Relay) openUpstreamTunnel(req *http.Request, target string) (io.ReadWriteCloser, io.Reader, error) {
	switch r.cfg.Protocol {
	case ProtocolHTTP1:
		return r.openHTTP1UpstreamTunnel(req, target)
	case ProtocolHTTP2:
		t, err := r.openH2UpstreamTunnel(req, target)
		return t, t, err
	case ProtocolHTTP3:
		t, err := r.openH3UpstreamTunnel(req, target)
		return t, t, err
	case ProtocolAuto:
		if r.cfg.UpstreamURL.Scheme == "http" {
			return r.openHTTP1UpstreamTunnel(req, target)
		}
		if cc := r.h2.cachedConn(); cc != nil {
			t, err := r.openH2TunnelOnConn(req, cc, target)
			if err == nil {
				return t, t, nil
			}
			r.h2.invalidate(cc)
		}
		r.autoMu.Lock()
		isH1 := r.autoIsH1
		r.autoMu.Unlock()
		if isH1 {
			return r.openHTTP1UpstreamTunnel(req, target)
		}

		tlsConn, proto, err := r.dialUpstreamTLS(req.Context())
		if err != nil {
			return nil, nil, err
		}
		if proto == "h2" {
			cc, err := r.h2.setConnFromTLS(tlsConn)
			if err != nil {
				_ = tlsConn.Close()
				return nil, nil, err
			}
			t, err := r.openH2TunnelOnConn(req, cc, target)
			return t, t, err
		}
		r.autoMu.Lock()
		r.autoIsH1 = true
		r.autoMu.Unlock()
		return r.sendHTTP1Connect(tlsConn, target)
	default:
		return r.openHTTP1UpstreamTunnel(req, target)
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

func relayBidirectional(clientPeer io.ReadWriteCloser, clientReader io.Reader, remotePeer io.ReadWriteCloser, remoteReader io.Reader) {
	var wg sync.WaitGroup
	wg.Add(2)

	copySide := func(dst io.ReadWriteCloser, src io.Reader, peer io.ReadWriteCloser) {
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

	go copySide(remotePeer, clientReader, clientPeer)
	go copySide(clientPeer, remoteReader, remotePeer)

	wg.Wait()
	_ = clientPeer.Close()
	_ = remotePeer.Close()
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
