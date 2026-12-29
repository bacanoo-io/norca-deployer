// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package netpath is the connection layer of the tool (platform design
// §11b): the hops a flow takes to the cluster or to a Git server. A hop is
// none (a direct connection), an HTTP CONNECT proxy, a SOCKS5 proxy, or an
// SSH bastion; TLS to the endpoint stays end to end through each of them.
package netpath

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The types of a proxy profile.
const (
	TypeHTTP   = "http"
	TypeSOCKS5 = "socks5"
	TypeSSH    = "ssh"
)

// dialTimeout bounds the connection to a proxy and its handshake.
const dialTimeout = 15 * time.Second

// Profile is a named proxy: how a flow reaches an endpoint it can't reach
// directly. Its secrets are resolved.
type Profile struct {
	Name string
	Type string

	// URL is the proxy of http and socks5: http://host:port,
	// https://host:port (TLS to the proxy) or socks5://host:port.
	URL      string
	Username string
	Password string
	// NoProxy are the hosts reached directly: a name, *.suffix or .suffix,
	// an IP or a CIDR; a port after a colon narrows an entry.
	NoProxy []string
	// CACertPEM is the CA of a TLS proxy (https://), or of one that
	// inspects TLS: it is added to the CAs the endpoint is checked with.
	CACertPEM string
	// RemoteDNS has a socks5 proxy resolve the names (default on).
	RemoteDNS *bool
	// UseEnv reads HTTPS_PROXY, HTTP_PROXY and NO_PROXY of the process
	// instead of URL and NoProxy.
	UseEnv bool
	// IdleTimeout is what the proxy is known to cut; 0 is not known.
	IdleTimeout time.Duration

	// The bastion of ssh.
	Host          string
	SSHPort       int
	SSHUser       string
	SSHKeyPath    string
	SSHPassphrase string
	// SSHAgent signs with the SSH agent of this machine.
	SSHAgent bool
	// SSHCertificatePath is the user certificate of the key.
	SSHCertificatePath string
	SSHPassword        string

	HostKeyChecking string
	KnownHostsFile  string
	TOFUFile        string
}

// Dialer opens the connections of a flow.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// Path is the dialer of a flow and what closes it (the session of a
// bastion).
type Path struct {
	Dialer
	// Profile is the profile of the hop; nil for a direct connection.
	Profile *Profile
	// Warnings are about the login of the hop: its certificate ends soon.
	Warnings []string
	closer   io.Closer
}

// Close closes what the path holds open.
func (p *Path) Close() error {
	if p == nil || p.closer == nil {
		return nil
	}
	return p.closer.Close()
}

// Name says how the path reaches an endpoint, for a log.
func (p *Path) Name() string {
	if p == nil || p.Profile == nil {
		return "direct"
	}
	return p.Profile.Type + " proxy " + p.Profile.Name
}

// Direct is a path without a hop.
func Direct() *Path {
	return &Path{Dialer: &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}}
}

// New returns the path of a profile; nil is a direct path. It connects
// nothing, but says why the login of an SSH bastion with the agent or a
// certificate cannot work.
func New(p *Profile) (*Path, error) {
	if p == nil {
		return Direct(), nil
	}

	switch p.Type {
	case TypeHTTP, TypeSOCKS5:
		d, err := newProxyDialer(p)
		if err != nil {
			return nil, fmt.Errorf("proxy %s: %w", p.Name, err)
		}
		return &Path{Dialer: d, Profile: p}, nil
	case TypeSSH:
		mode := p.HostKeyChecking
		if mode == "" {
			mode = "strict"
		}
		check, err := connector.HostKeyCallback(mode, connector.ExpandHome(p.KnownHostsFile), connector.ExpandHome(p.TOFUFile))
		if err != nil {
			return nil, fmt.Errorf("proxy %s: %w", p.Name, err)
		}
		warnings, err := p.checkLogin()
		if err != nil {
			return nil, fmt.Errorf("proxy %s: %w", p.Name, err)
		}
		t, err := connector.NewSSHTunnel(connector.TunnelOptions{
			Host: p.Host, Port: p.SSHPort, User: p.SSHUser, KeyPath: p.SSHKeyPath, KeyPassphrase: p.SSHPassphrase,
			Agent: p.SSHAgent, CertificatePath: p.SSHCertificatePath, Password: p.SSHPassword, HostKeyCallback: check,
		})
		if err != nil {
			return nil, fmt.Errorf("proxy %s: %w", p.Name, err)
		}
		return &Path{Dialer: t, Profile: p, Warnings: warnings, closer: t}, nil
	default:
		return nil, fmt.Errorf("proxy %s: type %q is not %s, %s or %s", p.Name, p.Type, TypeHTTP, TypeSOCKS5, TypeSSH)
	}
}

// checkLogin checks a login with the agent or a certificate before the first
// connection. The tunnel itself says what is wrong with a key or a password.
func (p *Profile) checkLogin() (warnings []string, err error) {
	if !p.SSHAgent && p.SSHCertificatePath == "" {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()

	found, err := connector.Login{
		User: p.SSHUser, KeyPath: p.SSHKeyPath, KeyPassphrase: p.SSHPassphrase,
		CertificatePath: p.SSHCertificatePath, Agent: p.SSHAgent, Password: p.SSHPassword, Forwards: true,
	}.Check(ctx, time.Now())
	for _, w := range found {
		warnings = append(warnings, "proxy "+p.Name+": "+w)
	}

	return warnings, err
}

// proxyDialer reaches an endpoint through an http or socks5 proxy, or
// directly when NoProxy names it.
type proxyDialer struct {
	p      *Profile
	direct *net.Dialer
	// fixed is the proxy of the profile; with UseEnv the environment names
	// one per address.
	fixed *url.URL
	env   func(*url.URL) (*url.URL, error)
	pool  *x509.CertPool
}

func newProxyDialer(p *Profile) (*proxyDialer, error) {
	d := &proxyDialer{p: p, direct: &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}}

	if p.CACertPEM != "" {
		pool, _ := x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(p.CACertPEM)) {
			return nil, errors.New("ca_cert has no certificates")
		}
		d.pool = pool
	}

	if p.UseEnv {
		d.env = httpproxy.FromEnvironment().ProxyFunc()
		return d, nil
	}

	u, err := url.Parse(p.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("url %q: a proxy URL with a host", Redact(p.URL))
	}
	switch {
	case p.Type == TypeHTTP && (u.Scheme == "http" || u.Scheme == "https"):
	case p.Type == TypeSOCKS5 && (u.Scheme == "socks5" || u.Scheme == "socks5h"):
	default:
		return nil, fmt.Errorf("url %q: the scheme does not fit the type %s", Redact(p.URL), p.Type)
	}
	if p.Username == "" && u.User != nil {
		p.Username = u.User.Username()
		p.Password, _ = u.User.Password()
	}
	u.User = nil
	d.fixed = u
	return d, nil
}

// DialContext opens a connection to addr.
func (d *proxyDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	via, err := d.proxyFor(addr)
	if err != nil {
		return nil, err
	}
	if via == nil {
		return d.direct.DialContext(ctx, network, addr)
	}

	switch via.Scheme {
	case "socks5", "socks5h":
		return d.dialSOCKS5(ctx, via, network, addr)
	default:
		return d.dialCONNECT(ctx, via, addr)
	}
}

// proxyFor is the proxy of an address; nil to dial it directly.
func (d *proxyDialer) proxyFor(addr string) (*url.URL, error) {
	if d.env != nil {
		// The scheme is what the variables are chosen by: the API and Git
		// over TLS take HTTPS_PROXY, plain HTTP takes HTTP_PROXY.
		scheme := "https"
		if _, port, _ := net.SplitHostPort(addr); port == "80" {
			scheme = "http"
		}
		return d.env(&url.URL{Scheme: scheme, Host: addr})
	}
	if Bypass(d.p.NoProxy, addr) {
		return nil, nil
	}
	return d.fixed, nil
}

// dialCONNECT opens a tunnel through an HTTP proxy.
func (d *proxyDialer) dialCONNECT(ctx context.Context, via *url.URL, addr string) (net.Conn, error) {
	host := via.Host
	if via.Port() == "" {
		port := "80"
		if via.Scheme == "https" {
			port = "443"
		}
		host = net.JoinHostPort(via.Hostname(), port)
	}

	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	conn, err := d.direct.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, fmt.Errorf("dialing the proxy %s: %w", host, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	if via.Scheme == "https" {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: via.Hostname(), RootCAs: d.pool, MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("the TLS handshake with the proxy %s: %w", host, err)
		}
		conn = tlsConn
	}

	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: addr},
		Host:   addr,
		Header: http.Header{},
	}
	user, pass := d.p.Username, d.p.Password
	if via.User != nil {
		user = via.User.Username()
		pass, _ = via.User.Password()
	}
	if user != "" {
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+pass)))
	}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("asking the proxy %s for %s: %w", host, addr, err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("the answer of the proxy %s for %s: %w", host, addr, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		hint := ""
		switch resp.StatusCode {
		case http.StatusProxyAuthRequired:
			hint = ": the proxy wants credentials (username and password; only Basic is supported)"
		case http.StatusForbidden:
			hint = ": many proxies allow CONNECT to port 443 only"
		}
		return nil, fmt.Errorf("the proxy %s refused %s: %s%s", host, addr, resp.Status, hint)
	}

	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// bufferedConn is a connection whose first bytes a reader holds.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// dialSOCKS5 opens a connection through a SOCKS5 proxy.
func (d *proxyDialer) dialSOCKS5(ctx context.Context, via *url.URL, network, addr string) (net.Conn, error) {
	var auth *proxy.Auth
	user, pass := d.p.Username, d.p.Password
	if via.User != nil {
		user = via.User.Username()
		pass, _ = via.User.Password()
	}
	if user != "" {
		auth = &proxy.Auth{User: user, Password: pass}
	}

	s, err := proxy.SOCKS5("tcp", via.Host, auth, d.direct)
	if err != nil {
		return nil, fmt.Errorf("the proxy %s: %w", via.Host, err)
	}
	cd, ok := s.(proxy.ContextDialer)
	if !ok {
		return nil, fmt.Errorf("the proxy %s: no dialer with a context", via.Host)
	}

	targets := []string{addr}
	if remote := d.p.RemoteDNS; remote != nil && !*remote && via.Scheme != "socks5h" {
		if targets, err = resolveHere(ctx, addr); err != nil {
			return nil, fmt.Errorf("resolving %s for the proxy %s: %w", addr, via.Host, err)
		}
	}

	// A name resolved here may have several addresses (IPv6 and IPv4):
	// each is asked for until one connects.
	var errs []error
	for _, target := range targets {
		conn, err := cd.DialContext(ctx, network, target)
		if err == nil {
			return conn, nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("through the proxy %s: %w", via.Host, errors.Join(errs...))
}

// lookupIPAddr resolves a name on this machine; tests replace it.
var lookupIPAddr = net.DefaultResolver.LookupIPAddr

// resolveHere resolves the host of addr on this machine: its addresses
// with the port.
func resolveHere(ctx context.Context, addr string) ([]string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := lookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("no address")
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, net.JoinHostPort(ip.IP.String(), port))
	}
	return out, nil
}

// Bypass reports whether no_proxy names the host of addr.
func Bypass(noProxy []string, addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	ip := net.ParseIP(host)

	for _, entry := range noProxy {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if h, p, err := net.SplitHostPort(entry); err == nil && !strings.Contains(entry, "/") {
			if p != port {
				continue
			}
			entry = h
		}
		switch {
		case strings.Contains(entry, "/"):
			if _, cidr, err := net.ParseCIDR(entry); err == nil && ip != nil && cidr.Contains(ip) {
				return true
			}
		case net.ParseIP(entry) != nil:
			if ip != nil && net.ParseIP(entry).Equal(ip) {
				return true
			}
		case strings.HasPrefix(entry, "*."):
			if strings.HasSuffix(host, entry[1:]) {
				return true
			}
		case strings.HasPrefix(entry, "."):
			if strings.HasSuffix(host, entry) || host == entry[1:] {
				return true
			}
		default:
			if host == entry {
				return true
			}
		}
	}
	return false
}

// Redact is a URL without its password, for a message. It is not parsed
// for that: a password with a character a URL does not take ("/", "#",
// "%") is why it may not parse, or parses with the password as its path.
// The user information runs to the last "@" before the end; its password,
// after the first ":", is replaced.
func Redact(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		scheme, rest = "", raw
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return raw
	}
	user, _, hasPassword := strings.Cut(rest[:at], ":")
	if !hasPassword {
		return raw
	}
	out := user + ":xxxxx@" + rest[at+1:]
	if ok {
		out = scheme + "://" + out
	}
	return out
}

// Transport is an HTTP transport whose connections take a path. The
// variables of the environment are not read: the path says it all.
// tlsConfig may be nil.
func Transport(p *Path, tlsConfig *tls.Config) *http.Transport {
	if p == nil {
		p = Direct()
	}
	if tlsConfig == nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if p.Profile != nil && p.Profile.CACertPEM != "" {
		// A proxy that inspects TLS presents certificates of its own CA,
		// trusted next to the CA of the cluster, if there is one.
		var pool *x509.CertPool
		if tlsConfig.RootCAs != nil {
			pool = tlsConfig.RootCAs.Clone()
		} else {
			pool, _ = x509.SystemCertPool()
		}
		if pool == nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM([]byte(p.Profile.CACertPEM))
		tlsConfig = tlsConfig.Clone()
		tlsConfig.RootCAs = pool
	}
	t := &http.Transport{
		DialContext:         p.DialContext,
		TLSClientConfig:     tlsConfig,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: dialTimeout,
	}
	if p.Profile != nil && p.Profile.IdleTimeout > 0 {
		// Never reuse a connection the proxy may have cut.
		t.IdleConnTimeout = p.Profile.IdleTimeout * 3 / 4
	}
	return t
}
