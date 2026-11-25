package sandbox

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Tunnel joins in and out to host:port through the session proxy at proxy (HTTPS_PROXY inside):
// ssh's ProxyCommand. Nothing inside a sandbox opens a connection of its own, and the proxy lets
// through only the hosts network.allow names.
func Tunnel(proxy, host, port string, in io.Reader, out io.Writer) error {
	u, err := url.Parse(proxy)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return fmt.Errorf("tunnel: proxy %q is not http://host:port", proxy)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("tunnel: bad port %q", port)
	}
	if !hostName.MatchString(host) && net.ParseIP(host) == nil {
		return fmt.Errorf("tunnel: bad host %q", host)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 10*time.Second)
	if err != nil {
		return fmt.Errorf("tunnel: %w", err)
	}
	defer conn.Close()
	target := net.JoinHostPort(host, port)
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if u.User != nil {
		pass, _ := u.User.Password()
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pass)) + "\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		return fmt.Errorf("tunnel: %w", err)
	}
	// The answer's head only: what follows the blank line is already the tunnel.
	r := bufio.NewReader(conn)
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	status, err := r.ReadString('\n')
	for line := status; err == nil && strings.TrimRight(line, "\r\n") != ""; {
		line, err = r.ReadString('\n')
	}
	if err != nil {
		return fmt.Errorf("tunnel: %s: %w", target, err)
	}
	conn.SetReadDeadline(time.Time{})
	if f := strings.Fields(status); len(f) < 2 || !strings.HasPrefix(f[0], "HTTP/") || f[1] != "200" {
		return fmt.Errorf("tunnel: %s: the proxy answered %q (is the host in network.allow?)", target, strings.TrimSpace(status))
	}
	go func() {
		io.Copy(conn, in)
		if c, ok := conn.(*net.TCPConn); ok {
			c.CloseWrite()
		}
	}()
	_, err = io.Copy(out, r)
	return err
}
