package ipc

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// proxyOn serves ServeProxy on a loopback port and returns its URL.
func proxyOn(t *testing.T) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() { _ = ServeProxy(ln) }()
	return &url.URL{Scheme: "http", Host: ln.Addr().String()}
}

// getVia fetches target through the proxy at proxy, trusting srv's cert.
func getVia(t *testing.T, proxy *url.URL, srv *httptest.Server) string {
	t.Helper()
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(proxy)
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func helloServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello from the mac")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A TLS request through the proxy is a CONNECT tunnel end to end, the path
// WebKit takes for every page.
func TestServeProxyTunnelsConnect(t *testing.T) {
	if got := getVia(t, proxyOn(t), helloServer(t)); got != "hello from the mac" {
		t.Fatalf("body = %q", got)
	}
}

func TestServeProxyForwardsHTTP(t *testing.T) {
	type received struct {
		method, uri, host, body string
		header                  http.Header
	}
	requests := make(chan received, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- received{r.Method, r.RequestURI, r.Host, string(body), r.Header}
		w.Header().Set("Connection", "close, X-Response-Hop")
		w.Header().Set("X-Response-Hop", "drop")
		w.Header().Set("Proxy-Authenticate", "drop")
		w.Header().Set("Proxy-Custom", "drop")
		w.Header().Set("X-Response-End", "keep")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "hello from the dev server")
	}))
	defer target.Close()

	u := proxyOn(t)
	u.User = url.UserPassword("proxy-user", "proxy-password")
	tr := &http.Transport{Proxy: http.ProxyURL(u)}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodPatch, target.URL+"/some%2Fpath?q=a%2Bb", strings.NewReader("update"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Add("Connection", "Keep-Alive, x-request-hop")
	req.Header.Add("Connection", "X-Other-Hop")
	req.Header.Set("Keep-Alive", "timeout=10")
	req.Header.Set("X-Request-Hop", "drop")
	req.Header.Set("X-Other-Hop", "drop")
	req.Header.Set("Proxy-Custom", "drop")
	req.Header.Set("Authorization", "Bearer origin-token")
	req.Header.Set("Expect", "100-continue")
	var hints textproto.MIMEHeader
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
			if code == http.StatusEarlyHints {
				hints = header
			}
			return nil
		},
	}))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusCreated || string(body) != "hello from the dev server" {
		t.Fatalf("response = %d %q, err = %v", resp.StatusCode, body, err)
	}
	for _, key := range []string{"X-Response-Hop", "Proxy-Authenticate", "Proxy-Custom"} {
		if value := resp.Header.Get(key); value != "" {
			t.Errorf("forwarded response header %s: %q", key, value)
		}
		if value := hints.Get(key); value != "" {
			t.Errorf("forwarded early hints header %s: %q", key, value)
		}
	}
	if value := resp.Header.Get("X-Response-End"); value != "keep" {
		t.Errorf("end-to-end response header = %q", value)
	}
	if value := hints.Get("X-Response-End"); value != "keep" {
		t.Errorf("end-to-end early hints header = %q", value)
	}

	select {
	case got := <-requests:
		if got.method != http.MethodPatch || got.uri != "/some%2Fpath?q=a%2Bb" ||
			got.host != req.URL.Host || got.body != "update" {
			t.Errorf("target received %s %s with Host %s and body %q", got.method, got.uri, got.host, got.body)
		}
		for _, key := range []string{"Keep-Alive", "X-Request-Hop", "X-Other-Hop", "Proxy-Authorization", "Proxy-Custom"} {
			if value := got.header.Get(key); value != "" {
				t.Errorf("forwarded request header %s: %q", key, value)
			}
		}
		if value := got.header.Get("Authorization"); value != "Bearer origin-token" {
			t.Errorf("end-to-end request header = %q", value)
		}
	default:
		t.Fatal("target never received the request")
	}
}

func TestServeProxyRejectsUnsupportedHTTPForms(t *testing.T) {
	u := proxyOn(t)
	for _, uri := range []string{"https://" + u.Host + "/path", "/path"} {
		if code := requestVia(t, u.Host, "OPTIONS", uri); code != http.StatusMethodNotAllowed {
			t.Errorf("OPTIONS %s: status %d, want 405", uri, code)
		}
	}
}

func TestServeProxyStreamsHTTP(t *testing.T) {
	finish := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-finish:
			_, _ = io.WriteString(w, "last\n")
		}
	}))
	defer target.Close()
	tr := &http.Transport{Proxy: http.ProxyURL(proxyOn(t))}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := bufio.NewReader(resp.Body)
	if line, err := body.ReadString('\n'); err != nil || line != "first\n" {
		t.Fatalf("first chunk = %q, err = %v", line, err)
	}
	close(finish)
	if rest, err := io.ReadAll(body); err != nil || string(rest) != "last\n" {
		t.Fatalf("last chunk = %q, err = %v", rest, err)
	}
}

func TestServeProxyClosesIdleHTTP(t *testing.T) {
	proxyServer := httptest.NewServer(&proxy{slots: make(chan struct{}, 1), idle: 100 * time.Millisecond})
	defer proxyServer.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer target.Close()
	tr := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: proxyServer.Listener.Addr().String()})}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); string(body) != "first\n" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("idle response = %q, err = %v; want first chunk and unexpected EOF", body, err)
	}
}

func requestVia(t *testing.T, proxyAddr, method, uri string) int {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	// The dial target must come from the absolute URL, even if Host differs.
	_, _ = fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: example.test\r\nConnection: close\r\n\r\n", method, uri)
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// A dev server that isn't running is a 502 naming the dial error, which is
// what the phone's browser shows. Port 0 can never be dialled, so nothing
// can be listening there by the time the proxy tries.
func TestServeProxyTargetDown(t *testing.T) {
	tr := &http.Transport{Proxy: http.ProxyURL(proxyOn(t))}
	defer tr.CloseIdleConnections()
	_, err := (&http.Client{Transport: tr}).Get("https://127.0.0.1:0")
	if err == nil || !strings.Contains(err.Error(), "Bad Gateway") {
		t.Fatalf("err = %v, want a 502 from the proxy", err)
	}
}

// A client that half-closes after its request still gets the answer: the
// tunnel stays open in the direction that hasn't finished.
func TestServeProxyKeepsTheReplyAfterAHalfClose(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		c, err := target.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		got, _ := io.ReadAll(c) // answers only once the client is done
		_, _ = c.Write(append([]byte("echo "), got...))
	}()

	c, err := net.Dial("tcp", proxyOn(t).Host)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, "CONNECT "+target.Addr().String()+" HTTP/1.1\r\nHost: x\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	_, _ = io.WriteString(c, "ping")
	_ = c.(*net.TCPConn).CloseWrite()
	if got, _ := io.ReadAll(br); string(got) != "echo ping" {
		t.Fatalf("reply = %q, want %q", got, "echo ping")
	}
}

// Start brings the proxy up beside the listener, behind the same check and
// the same cache: a phone that uses both ports costs one whois, not two.
func TestTailnetServesTheProxyBesideTheListener(t *testing.T) {
	var whois atomic.Int32
	restore := tailscaleLoginFn
	tailscaleLoginFn = func(string) (string, error) { whois.Add(1); return "me@example.com", nil }
	defer func() { tailscaleLoginFn = restore }()

	// A freed port can be retaken before the proxy binds it: vanishingly
	// rare, and it fails loudly rather than passing wrongly.
	spare, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := spare.Addr().(*net.TCPAddr).Port
	spare.Close()

	tn := &Tailnet{Srv: &Server{}, ProxyPort: port, listen: boundOn(t, "127.0.0.1", "me@example.com")}
	tn.Start()
	<-tn.bound

	if _, err := (&Client{Socket: tn.ln.Addr().String()}).Themes(); err != nil {
		t.Fatalf("IPC call: %v", err)
	}
	proxy := &url.URL{Scheme: "http", Host: spare.Addr().String()}
	if got := getVia(t, proxy, helloServer(t)); got != "hello from the mac" {
		t.Fatalf("body = %q", got)
	}
	if n := whois.Load(); n != 1 {
		t.Fatalf("whois ran %d times, want 1 shared by both ports", n)
	}
}

// connectVia sends a CONNECT for target to the proxy at proxyAddr and
// returns the open conn and the proxy's status.
func connectVia(t *testing.T, proxyAddr, target string) (net.Conn, int) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: x\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return c, resp.StatusCode
}

// Only a name nobody can register may resolve inward: anything else doing
// so is DNS rebinding, unless the admin's own hosts file says so. And
// moomux's own ports are never a target.
func TestProxyAllowTarget(t *testing.T) {
	hosts := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hosts, []byte("# 127.0.0.1 old.example.local\n127.0.0.1\tlocalhost App.example.local portal.internal. # vhosts\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := &proxy{self: "100.71.5.0:45877", hosts: hosts}
	for _, tc := range []struct {
		name, addr string
		ok         bool
	}{
		{"127.0.0.1", "127.0.0.1:9000", true},
		{"::1", "[::1]:9000", true},
		{"localhost", "127.0.0.1:3000", true},
		{"LocalHost.", "[::1]:3000", true},
		{"shop.dev.localhost", "127.0.0.1:9000", true},
		{"shop.dev.invalid", "127.0.0.1:9000", true},
		{"192.168.1.1", "192.168.1.1:80", true},
		{"example.com", "93.184.216.34:443", true},
		{"rebind.example", "127.0.0.1:9000", false},
		{"rebind.example", "[::ffff:127.0.0.1]:9000", false},
		{"rebind.example", "10.0.0.5:80", false},
		{"rebind.example", "169.254.169.254:80", false},
		{"rebind.example", "100.100.1.1:22", false},
		{"localhost.example", "127.0.0.1:9000", false},
		{"app.example.local", "127.0.0.1:443", true}, // listed in hosts
		{"PORTAL.internal.", "127.0.0.1:443", true},
		{"shop.example.local", "127.0.0.1:443", false}, // same suffix, unlisted
		{"other.portal.internal", "127.0.0.1:443", false},
		{"old.example.local", "127.0.0.1:443", false},
		{"127.0.0.1", "127.0.0.1:443", true},
		{"100.71.5.0", "100.71.5.0:45877", false}, // the proxy itself
		{"100.71.5.0", "100.71.5.0:45876", false}, // the IPC listener
		{"100.71.5.0", "100.71.5.0:22", true},
	} {
		err := p.allowTarget(tc.name, tc.addr)
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, errRefusedTarget)) {
			t.Errorf("allowTarget(%q, %q) = %v, want ok %v", tc.name, tc.addr, err, tc.ok)
		}
	}
}

// A refusal is a 403, distinct from a server that isn't up.
func TestServeProxyRefusesItself(t *testing.T) {
	u := proxyOn(t)
	if _, code := connectVia(t, u.Host, u.Host); code != http.StatusForbidden {
		t.Fatalf("CONNECT to the proxy itself: %d, want 403", code)
	}
	if code := requestVia(t, u.Host, "GET", u.String()); code != http.StatusForbidden {
		t.Fatalf("GET through the proxy to itself: %d, want 403", code)
	}
}

func TestServeProxyCapsTunnels(t *testing.T) {
	srv := httptest.NewServer(&proxy{slots: make(chan struct{})}) // no free slot
	defer srv.Close()
	if _, code := connectVia(t, srv.Listener.Addr().String(), "127.0.0.1:1"); code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", code)
	}
	if code := requestVia(t, srv.Listener.Addr().String(), "GET", "http://127.0.0.1:1"); code != http.StatusServiceUnavailable {
		t.Fatalf("GET status %d, want 503", code)
	}
}

// A tunnel nothing crosses is closed, freeing its slot and descriptors.
func TestServeProxyClosesIdleTunnels(t *testing.T) {
	srv := httptest.NewServer(&proxy{slots: make(chan struct{}, 1), idle: 50 * time.Millisecond})
	defer srv.Close()
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		c, err := target.Accept()
		if err == nil {
			defer c.Close()
			_, _ = io.Copy(io.Discard, c) // silent, and never hangs up
		}
	}()
	c, code := connectVia(t, srv.Listener.Addr().String(), target.Addr().String())
	if code != http.StatusOK {
		t.Fatalf("CONNECT: %d", code)
	}
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read on an idle tunnel: %v, want EOF from the proxy closing it", err)
	}
}
