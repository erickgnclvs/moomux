package ipc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/textproto"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// TailnetProxyPort is where ServeProxy listens, beside TailnetPort on the
// same address and behind the same whois check.
const TailnetProxyPort = 45877

// maxTunnels bounds active CONNECT tunnels and HTTP forwards. They hold two
// descriptors each in the core's process, so a page opening hundreds would starve
// tmux, git and the IPC listener of descriptors along with it.
const maxTunnels = 256

// tunnelIdle closes a tunnel or HTTP forward after this long without traffic
// in either direction.
const tunnelIdle = 10 * time.Minute

// cgnat is Tailscale's address range: a name rebound into it would reach
// other tailnet nodes as this machine.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

var errRefusedTarget = errors.New("refused")

// ServeProxy serves CONNECT tunnels and forwards absolute-form plain HTTP
// requests on ln. WebKit tunnels both HTTP and HTTPS; Android WebView
// tunnels HTTPS and forwards HTTP. Both can open dev servers that bind
// 127.0.0.1 or use names only this machine resolves.
//
// The proxy reaches whatever this machine can, which is no more than the
// IPC port beside it already allows the same peer (CreateSession runs
// commands). Both modes guard against the pages the browser loads: see
// allowTarget.
func ServeProxy(ln net.Listener) error {
	p := &proxy{self: ln.Addr().String(), hosts: "/etc/hosts", slots: make(chan struct{}, maxTunnels), idle: tunnelIdle}
	return (&http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}).Serve(ln)
}

type proxy struct {
	self  string // this listener's address, never a target
	hosts string // the hosts file whose names may resolve inward
	slots chan struct{}
	idle  time.Duration
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	connect := r.Method == http.MethodConnect
	name := r.URL.Hostname()
	if connect {
		var err error
		name, _, err = net.SplitHostPort(r.Host)
		if err != nil {
			http.Error(w, "moomux proxy: "+err.Error(), http.StatusBadRequest)
			return
		}
	} else if r.URL.Scheme != "http" || name == "" {
		http.Error(w, "moomux proxy: use CONNECT or an absolute http URL", http.StatusMethodNotAllowed)
		return
	}
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		http.Error(w, "moomux proxy: too many open tunnels", http.StatusServiceUnavailable)
		return
	}
	// Checked in Control, on the address actually being connected to, so a
	// name can't resolve one way for the check and another for the dial.
	d := net.Dialer{Timeout: 10 * time.Second, Control: func(_, addr string, _ syscall.RawConn) error {
		return p.allowTarget(name, addr)
	}}
	if !connect {
		p.forwardHTTP(w, r, &d)
		return
	}
	dst, err := d.Dial("tcp", r.Host)
	if err != nil {
		proxyError(w, err)
		return
	}
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		_ = dst.Close()
		return
	}
	_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	// Idle means idle both ways: a quiet request side under a streaming
	// response is a live tunnel.
	idle := time.AfterFunc(p.idle, func() { _ = c.Close(); _ = dst.Close() })
	defer idle.Stop()
	// A side that finishes sending half-closes the other, which still gets
	// to answer: a client that shuts its write side after the request must
	// not lose the response. The tunnel ends when both directions have.
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(dst, activity{rw, idle, p.idle}); closeWrite(dst); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, activity{dst, idle, p.idle}); closeWrite(c); done <- struct{}{} }()
	<-done
	<-done
	_ = c.Close()
	_ = dst.Close()
}

func (p *proxy) forwardHTTP(w http.ResponseWriter, r *http.Request, dialer *net.Dialer) {
	controller := http.NewResponseController(w)
	ctx, cancel := context.WithCancel(r.Context())
	idle := time.NewTimer(p.idle)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-idle.C:
			now := time.Now()
			_ = controller.SetReadDeadline(now)
			_ = controller.SetWriteDeadline(now)
			cancel()
		case <-ctx.Done():
		}
	}()
	defer func() {
		cancel()
		<-done
		idle.Stop()
		// Don't drain an unfinished upload after responding, including when
		// the origin sends a final response before reading the request body.
		_ = controller.SetReadDeadline(time.Now())
	}()

	// One direct connection per request: no environment proxy, retries on a
	// reused connection, automatic decompression or redirect following.
	const maxResponseHeaderBytes = 1 << 20
	received := &responseHeaders{limit: maxResponseHeaderBytes}
	tr := &http.Transport{
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &forwardConn{Conn: c, idle: idle, timeout: p.idle, received: received}, nil
		},
	}
	defer tr.CloseIdleConnections()

	req := r.Clone(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
			if err := received.restoreConnection(http.Header(header), false); err != nil {
				return err
			}
			if code != http.StatusContinue { // the server handles 100 Continue
				forwardHeaders(w, http.Header(header))
				w.WriteHeader(code)
				clear(w.Header())
			}
			return nil
		},
	}))
	req.RequestURI = "" // Transport writes origin form for a direct connection.
	req.Host = req.URL.Host
	req.Trailer = nil
	req.TransferEncoding = nil // Transport frames the body for the new connection.
	if req.Body != nil && req.Body != http.NoBody {
		// The server owns the incoming body; the transport must not drain
		// it when it closes the outgoing request.
		req.Body = io.NopCloser(req.Body)
		// Send Continue here so the server won't write it from the upload
		// goroutine while the transport relays an informational response.
		for token := range strings.SplitSeq(r.Header.Get("Expect"), ",") {
			if strings.EqualFold(strings.TrimSpace(token), "100-continue") && r.ProtoAtLeast(1, 1) {
				w.WriteHeader(http.StatusContinue)
				break
			}
		}
	}
	stripProxyHeaders(req.Header)

	resp, err := tr.RoundTrip(req)
	w.Header().Set("Connection", "close")
	if err != nil {
		proxyError(w, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		proxyError(w, errors.New("HTTP upgrades require a CONNECT tunnel"))
		return
	}
	if err := received.restoreConnection(resp.Header, true); err != nil {
		proxyError(w, err)
		return
	}
	forwardHeaders(w, resp.Header)
	w.WriteHeader(resp.StatusCode)
	if err := controller.Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
	if _, err := io.Copy(flushWriter{w, controller}, resp.Body); err != nil {
		panic(http.ErrAbortHandler) // never finish a truncated chunked response
	}
}

func proxyError(w http.ResponseWriter, err error) {
	code := http.StatusBadGateway
	if errors.Is(err, errRefusedTarget) {
		code = http.StatusForbidden
	}
	// The browser shows this, so it says which server isn't up.
	http.Error(w, "moomux proxy: "+err.Error(), code)
}

func forwardHeaders(w http.ResponseWriter, header http.Header) {
	stripProxyHeaders(header)
	for key, values := range header {
		w.Header()[key] = values
	}
}

func stripProxyHeaders(header http.Header) {
	for _, value := range header.Values("Connection") {
		for name := range strings.SplitSeq(value, ",") {
			header.Del(strings.TrimSpace(name))
		}
	}
	for _, key := range []string{"Connection", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		header.Del(key)
	}
	for key := range header {
		if strings.HasPrefix(strings.ToLower(key), "proxy-") {
			delete(header, key)
		}
	}
}

type forwardConn struct {
	net.Conn
	idle     *time.Timer
	timeout  time.Duration
	received *responseHeaders
}

func (c *forwardConn) Read(b []byte) (int, error) {
	n, err := (activity{c.Conn, c.idle, c.timeout}).Read(b)
	c.received.record(b[:n])
	return n, err
}

func (c *forwardConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.idle.Reset(c.timeout)
	}
	return n, err
}

// net/http consumes the whole Connection header if any token is "close".
// Keep the original header block until we can remove the other named fields.
// Transport still parses the response and owns all message framing.
type responseHeaders struct {
	mu    sync.Mutex
	raw   bytes.Buffer
	limit int
}

func (h *responseHeaders) record(b []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := min(len(b), h.limit-h.raw.Len()); n > 0 {
		_, _ = h.raw.Write(b[:n])
	}
}

func (h *responseHeaders) restoreConnection(header http.Header, final bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	data := bytes.NewReader(h.raw.Bytes())
	buffered := bufio.NewReader(data)
	reader := textproto.NewReader(buffered)
	if _, err := reader.ReadLine(); err != nil {
		return err
	}
	fields, err := reader.ReadMIMEHeader()
	if err != nil {
		return err
	}
	header["Connection"] = fields["Connection"]
	if final {
		h.limit = 0
		h.raw = bytes.Buffer{}
	} else {
		h.raw.Next(h.raw.Len() - data.Len() - buffered.Buffered())
	}
	return nil
}

type flushWriter struct {
	io.Writer
	controller *http.ResponseController
}

func (w flushWriter) Write(b []byte) (int, error) {
	n, err := w.Writer.Write(b)
	if err == nil {
		err = w.controller.Flush()
	}
	return n, err
}

// allowTarget refuses two kinds of dial, given the name asked for and the
// address it resolved to.
//
// The moomux ports: a dial from here arrives from this machine's own
// tailnet address, which whois admits, so nothing should be laundered
// through it.
//
// A public name that resolves to a loopback, private or tailnet address:
// DNS rebinding. The browser never resolves through a CONNECT proxy, so it
// can't pin an answer, and a page on a name its attacker controls could
// flip that name to 127.0.0.1 between two requests and read local services
// as its own origin. Only names that can't be registered may point inward:
// IP literals, localhost and *.localhost (RFC 6761, which macOS resolves to
// loopback by itself), and *.invalid. And names /etc/hosts lists: only this
// machine's admin can write that file, so its answer is not an attacker's
// (that is how local vhosts like app.example.local reach nginx). A
// whole suffix like .local is not enough: a resolver can still answer for it.
func (p *proxy) allowTarget(name, addr string) error {
	if addr == p.self || addr == net.JoinHostPort(hostOf(p.self), fmt.Sprint(TailnetPort)) {
		return fmt.Errorf("%w: %s is moomux itself", errRefusedTarget, addr)
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return err
	}
	ip := ap.Addr().Unmap()
	inward := ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || cgnat.Contains(ip)
	if !inward {
		return nil
	}
	n := strings.ToLower(strings.TrimSuffix(name, "."))
	if _, err := netip.ParseAddr(n); err == nil || n == "localhost" || strings.HasSuffix(n, ".localhost") || strings.HasSuffix(n, ".invalid") {
		return nil
	}
	// Read on the refusal path only, so an edit takes effect without a
	// restart and the common case never touches the file.
	if hostsLists(p.hosts, n) {
		return nil
	}
	return fmt.Errorf("%w: %s resolves to %s, and only a local name may", errRefusedTarget, name, ip)
}

// hostsLists reports whether the hosts file at path names n, which is
// lower-case without a trailing dot. A file that can't be read lists nothing.
func hostsLists(path, n string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		line, _, _ = strings.Cut(line, "#")
		f := strings.Fields(line)
		for i := 1; i < len(f); i++ {
			if strings.ToLower(strings.TrimSuffix(f[i], ".")) == n {
				return true
			}
		}
	}
	return false
}

func hostOf(addr string) string {
	h, _, _ := net.SplitHostPort(addr)
	return h
}

// activity is a Reader that pushes the tunnel's idle deadline back on
// every read that carries data.
type activity struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (a activity) Read(b []byte) (int, error) {
	n, err := a.r.Read(b)
	if n > 0 {
		a.timer.Reset(a.idle)
	}
	return n, err
}

// closeWrite half-closes c, or fully closes a conn that can't half-close.
func closeWrite(c net.Conn) {
	if hc, ok := c.(interface{ CloseWrite() error }); ok {
		_ = hc.CloseWrite()
		return
	}
	_ = c.Close()
}
