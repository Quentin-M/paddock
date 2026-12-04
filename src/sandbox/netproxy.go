package sandbox

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
)

// gate is a Linux session's only way out: an HTTP proxy on a Unix socket outside the sandbox that
// opens a tunnel to, or forwards a request for, a host the allowlist names. Linux has no nono, so
// a host opened by method and path is refused: inspecting its TLS is nono's, not ours.
type gate struct {
	whole  map[string]bool
	ruled  map[string]bool
	dialer net.Dialer
}

func newGate(a *access) *gate {
	g := &gate{whole: a.whole, ruled: map[string]bool{}}
	for h := range a.paths {
		g.ruled[h] = true
	}
	g.dialer = net.Dialer{Timeout: 15 * time.Second, Control: publicOnly}
	return g
}

// publicOnly keeps an allowed name from leading to this machine or its cloud metadata service.
func publicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("sandbox: %s is not a public address", host)
	}
	return nil
}

func (g *gate) check(host string) error {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	// "*.example.com" covers every name under example.com, not example.com itself.
	listed := func(m map[string]bool) bool {
		if m[host] {
			return true
		}
		for h := host; ; {
			_, parent, ok := strings.Cut(h, ".")
			if !ok {
				return false
			}
			if h = parent; m["*."+h] {
				return true
			}
		}
	}
	switch {
	case listed(g.whole):
		return nil
	case listed(g.ruled):
		return fmt.Errorf("host %s is allowed by path, which the Linux sandbox cannot inspect: list it whole in network.allow", host)
	}
	return fmt.Errorf("host %s is not in the allowlist", host)
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deny := func(err error) { http.Error(w, err.Error(), http.StatusForbidden) }
	if r.Method == http.MethodConnect {
		host, port, err := net.SplitHostPort(r.Host)
		if err != nil {
			http.Error(w, "bad CONNECT target", http.StatusBadRequest)
			return
		}
		if err := g.check(host); err != nil {
			deny(err)
			return
		}
		up, err := g.dialer.DialContext(r.Context(), "tcp", net.JoinHostPort(host, port))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		down, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			up.Close()
			return
		}
		io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n")
		pipe(&buffered{down, rw.Reader}, up)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "this proxy takes CONNECT, or a request for an http:// URL", http.StatusBadRequest)
		return
	}
	if err := g.check(r.URL.Hostname()); err != nil {
		deny(err)
		return
	}
	out := r.Clone(context.Background())
	out.RequestURI = ""
	for _, h := range []string{"Proxy-Authorization", "Proxy-Connection", "Connection", "Keep-Alive", "Te", "Trailer", "Upgrade"} {
		out.Header.Del(h)
	}
	t := &http.Transport{DialContext: g.dialer.DialContext}
	defer t.CloseIdleConnections()
	resp, err := t.RoundTrip(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// buffered is a hijacked connection whose first bytes may already sit in the server's reader.
type buffered struct {
	net.Conn
	r *bufio.Reader
}

func (b *buffered) Read(p []byte) (int, error) { return b.r.Read(p) }

// pipe copies both ways until either side ends, then closes both.
func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	half := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if c, ok := dst.(interface{ CloseWrite() error }); ok {
			c.CloseWrite()
		}
		done <- struct{}{}
	}
	go half(a, b)
	go half(b, a)
	<-done
	<-done
	a.Close()
	b.Close()
}

// forward joins every connection ln accepts to a new one at network/address.
func forward(ln net.Listener, network, address string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			up, err := net.DialTimeout(network, address, 15*time.Second)
			if err != nil {
				c.Close()
				return
			}
			pipe(c, up)
		}()
	}
}

// Bridge runs inside a Linux sandbox, whose network namespace holds nothing but loopback: it joins
// each listen address to its target, e.g. tcp:127.0.0.1:3128=unix:<the launcher's proxy socket>.
// ready is created once every address listens.
func Bridge(pairs []string, ready string) error {
	split := func(s string) (string, string, error) {
		network, address, ok := strings.Cut(s, ":")
		if !ok || (network != "tcp" && network != "unix") {
			return "", "", fmt.Errorf("bridge: %q is not tcp:ADDR or unix:PATH", s)
		}
		return network, address, nil
	}
	for _, p := range pairs {
		from, to, ok := strings.Cut(p, "=")
		if !ok {
			return fmt.Errorf("bridge: %q is not LISTEN=TARGET", p)
		}
		ln, la, err := split(from)
		if err != nil {
			return err
		}
		tn, ta, err := split(to)
		if err != nil {
			return err
		}
		l, err := net.Listen(ln, la)
		if err != nil {
			return fmt.Errorf("bridge: %w", err)
		}
		go forward(l, tn, ta)
	}
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		return err
	}
	select {}
}
