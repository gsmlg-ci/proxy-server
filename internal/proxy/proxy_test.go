package proxy

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParseUpstream(t *testing.T) {
	cfg, err := ParseUpstream("https://alice:s3cr3t@proxy.example.com:8443", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.UpstreamAddr != "proxy.example.com:8443" {
		t.Fatalf("UpstreamAddr = %q, want proxy.example.com:8443", cfg.UpstreamAddr)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cr3t"))
	if cfg.ProxyAuth != wantAuth {
		t.Fatalf("ProxyAuth = %q, want %q", cfg.ProxyAuth, wantAuth)
	}
	if strings.Contains(cfg.RedactedUpstream(), "s3cr3t") {
		t.Fatalf("RedactedUpstream leaked password: %s", cfg.RedactedUpstream())
	}

	cfgDefaultPort, err := ParseUpstream("https://proxy.example.com", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfgDefaultPort.UpstreamAddr != "proxy.example.com:443" {
		t.Fatalf("UpstreamAddr = %q, want proxy.example.com:443", cfgDefaultPort.UpstreamAddr)
	}
	if cfgDefaultPort.ProxyAuth != "" {
		t.Fatalf("expected empty ProxyAuth, got %q", cfgDefaultPort.ProxyAuth)
	}

	cfgHTTP, err := ParseUpstream("http://proxy.example.com", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfgHTTP.UpstreamAddr != "proxy.example.com:80" {
		t.Fatalf("UpstreamAddr = %q, want proxy.example.com:80", cfgHTTP.UpstreamAddr)
	}

	for _, invalid := range []string{"", "socks5://127.0.0.1:1080", "https://", "://bad"} {
		if _, err := ParseUpstream(invalid, false); err == nil {
			t.Fatalf("expected error for invalid URL %q", invalid)
		}
	}
}

func startMockHTTPSUpstream(t *testing.T, expectedUser, expectedPass string) (*httptest.Server, string) {
	t.Helper()
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(expectedUser+":"+expectedPass))

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != wantAuth {
			w.Header().Set("Proxy-Authenticate", `Basic realm="upstream"`)
			http.Error(w, "proxy auth required", http.StatusProxyAuthRequired)
			return
		}

		if r.Method == http.MethodConnect {
			targetConn, err := net.Dial("tcp", r.Host)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				targetConn.Close()
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			clientConn, clientRW, err := hj.Hijack()
			if err != nil {
				targetConn.Close()
				return
			}
			_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")

			var clientReader io.Reader = clientConn
			if clientRW != nil && clientRW.Reader.Buffered() > 0 {
				clientReader = io.MultiReader(clientRW.Reader, clientConn)
			}
			relayBidirectional(clientConn, clientReader, targetConn, targetConn)
			return
		}

		// Plain HTTP proxy request forwarded to upstream.
		w.Header().Set("X-Upstream-Seen-URL", r.URL.String())
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok-from-upstream")
	}))
	t.Cleanup(upstream.Close)

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(expectedUser, expectedPass)
	return upstream, u.String()
}

func TestRelay_HTTPAndConnectOverHTTPSUpstream(t *testing.T) {
	_, upstreamURL := startMockHTTPSUpstream(t, "alice", "s3cr3t!")

	cfg, err := ParseUpstream(upstreamURL, true)
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	relay, err := NewRelay(cfg)
	if err != nil {
		t.Fatalf("NewRelay: %v", err)
	}
	defer relay.Close()

	localProxy := httptest.NewServer(relay)
	defer localProxy.Close()

	localProxyURL, err := url.Parse(localProxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	// Client uses local proxy WITHOUT any username/password.
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(localProxyURL),
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, // target in CONNECT test is httptest.NewTLSServer
			},
		},
	}

	// 1. Plain HTTP request through local passwordless proxy -> HTTPS upstream -> response.
	resp, err := client.Get("http://example.internal/hello?a=1")
	if err != nil {
		t.Fatalf("plain HTTP via proxy failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok-from-upstream" {
		t.Fatalf("unexpected plain HTTP response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if got := resp.Header.Get("X-Upstream-Seen-URL"); got != "http://example.internal/hello?a=1" {
		t.Fatalf("X-Upstream-Seen-URL = %q", got)
	}

	// 2. HTTPS request (CONNECT tunnel) through local passwordless proxy -> HTTPS upstream -> TLS target.
	targetServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello-https-tunnel")
	}))
	defer targetServer.Close()

	resp2, err := client.Get(targetServer.URL + "/secure")
	if err != nil {
		t.Fatalf("HTTPS CONNECT via proxy failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || string(body2) != "hello-https-tunnel" {
		t.Fatalf("unexpected CONNECT response: status=%d body=%q", resp2.StatusCode, string(body2))
	}
}

func TestRelay_UpstreamAuthFailureReturnsBadGateway(t *testing.T) {
	_, correctURL := startMockHTTPSUpstream(t, "alice", "correct")
	u, _ := url.Parse(correctURL)
	u.User = url.UserPassword("alice", "wrong")

	cfg, err := ParseUpstream(u.String(), true)
	if err != nil {
		t.Fatal(err)
	}
	relay, err := NewRelay(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	localProxy := httptest.NewServer(relay)
	defer localProxy.Close()

	// Send raw CONNECT to verify status code is 502 (not 407) when upstream rejects credentials.
	conn, err := net.Dial("tcp", strings.TrimPrefix(localProxy.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_, err = io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
}

func TestRelay_TLSVerificationEnforcedWhenNotInsecure(t *testing.T) {
	_, upstreamURL := startMockHTTPSUpstream(t, "alice", "secret")

	// insecureTLS = false should reject the self-signed httptest TLS certificate.
	cfg, err := ParseUpstream(upstreamURL, false)
	if err != nil {
		t.Fatal(err)
	}
	relay, err := NewRelay(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	localProxy := httptest.NewServer(relay)
	defer localProxy.Close()

	localProxyURL, _ := url.Parse(localProxy.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(localProxyURL)},
	}

	resp, err := client.Get("http://example.internal/")
	if err != nil {
		t.Fatalf("expected HTTP 502 response, got transport error: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
}

func TestRelay_NonProxyDirectRequestRejected(t *testing.T) {
	_, upstreamURL := startMockHTTPSUpstream(t, "alice", "secret")
	cfg, _ := ParseUpstream(upstreamURL, true)
	relay, _ := NewRelay(cfg)
	defer relay.Close()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	relay.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestDomainMatcher(t *testing.T) {
	m := NewDomainMatcher(
		[]string{"internal.example.com", "direct.ai"},
		[]string{"custom.org", "ai"},
		[]string{"example.com", "google.com"},
	)

	cases := []struct {
		host string
		want bool
	}{
		{"example.com:443", true},
		{"WWW.EXAMPLE.COM.", true},
		{"sub.google.com:8443", true},
		{"custom.org", true},
		{"app.ai:443", true},
		{"direct.ai:443", false},          // excluded by noproxy before TLD "ai"
		{"sub.direct.ai", false},          // subdomain of noproxy
		{"internal.example.com:80", false}, // excluded by noproxy before example.com
		{"a.internal.example.com", false},
		{"baidu.com:443", false},
		{"127.0.0.1:8080", false},
		{"[::1]:443", false},
	}

	for _, tc := range cases {
		if got := m.Match(tc.host); got != tc.want {
			t.Errorf("Match(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

type matcherFunc func(string) (bool, error)

func (f matcherFunc) ShouldProxy(host string) (bool, error) {
	return f(host)
}

func TestRelay_PACSplitRouting(t *testing.T) {
	upstreamHit := 0
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != wantAuth {
			http.Error(w, "unauthorized", http.StatusProxyAuthRequired)
			return
		}
		upstreamHit++
		if r.Method == http.MethodConnect {
			targetConn, err := net.Dial("tcp", r.Host)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj := w.(http.Hijacker)
			clientConn, clientRW, err := hj.Hijack()
			if err != nil {
				targetConn.Close()
				return
			}
			_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
			var cr io.Reader = clientConn
			if clientRW != nil && clientRW.Reader.Buffered() > 0 {
				cr = io.MultiReader(clientRW.Reader, clientConn)
			}
			relayBidirectional(clientConn, cr, targetConn, targetConn)
			return
		}
		w.Header().Set("X-Route", "upstream")
		_, _ = io.WriteString(w, "via-upstream")
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	u.User = url.UserPassword("alice", "secret")
	cfg, err := ParseUpstream(u.String(), true)
	if err != nil {
		t.Fatal(err)
	}

	// Only "proxied.internal" and "localhost" go to upstream; everything else goes direct.
	dm := NewDomainMatcher(nil, []string{"proxied.internal", "localhost"}, nil)
	relay, err := NewRelay(cfg, WithMatcher(matcherFunc(func(host string) (bool, error) {
		return dm.Match(host), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	localProxy := httptest.NewServer(relay)
	defer localProxy.Close()
	localProxyURL, _ := url.Parse(localProxy.URL)

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(localProxyURL),
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		},
	}

	// 1. Plain HTTP to unmatched local origin -> direct (must NOT hit upstream).
	directHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "via-direct")
	}))
	defer directHTTP.Close()

	resp, err := client.Get(directHTTP.URL)
	if err != nil {
		t.Fatalf("direct HTTP failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "via-direct" || upstreamHit != 0 {
		t.Fatalf("expected direct HTTP route, body=%q upstreamHit=%d", string(body), upstreamHit)
	}

	// 2. Plain HTTP to matched domain -> upstream.
	resp2, err := client.Get("http://proxied.internal/test")
	if err != nil {
		t.Fatalf("upstream HTTP failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if string(body2) != "via-upstream" || upstreamHit != 1 {
		t.Fatalf("expected upstream HTTP route, body=%q upstreamHit=%d", string(body2), upstreamHit)
	}

	// 3. HTTPS CONNECT to 127.0.0.1 (not in PAC) -> direct (must NOT hit upstream).
	directTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "tls-direct")
	}))
	defer directTLS.Close()

	resp3, err := client.Get(directTLS.URL)
	if err != nil {
		t.Fatalf("direct HTTPS CONNECT failed: %v", err)
	}
	body3, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if string(body3) != "tls-direct" || upstreamHit != 1 {
		t.Fatalf("expected direct CONNECT route, body=%q upstreamHit=%d", string(body3), upstreamHit)
	}

	// 4. HTTPS CONNECT to localhost (in PAC) -> upstream.
	localhostURL := strings.Replace(directTLS.URL, "127.0.0.1", "localhost", 1)
	resp4, err := client.Get(localhostURL)
	if err != nil {
		t.Fatalf("upstream HTTPS CONNECT failed: %v", err)
	}
	body4, _ := io.ReadAll(resp4.Body)
	resp4.Body.Close()
	if string(body4) != "tls-direct" || upstreamHit != 2 {
		t.Fatalf("expected upstream CONNECT route, body=%q upstreamHit=%d", string(body4), upstreamHit)
	}
}
