// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
)

// The placements of the tool (design §11b).
const (
	PlacementAuto  = "auto"
	PlacementLocal = "local"
	PlacementProxy = "proxy"
	PlacementNode  = "node"

	// ProxyNone names a direct connection where a proxy would be
	// inherited.
	ProxyNone = "none"

	InboundDirect = "direct"
	InboundNone   = "none"
)

// PlacementConfig is where the tool runs and how it reaches an endpoint:
// the default of the process, or of one region.
type PlacementConfig struct {
	// Type is auto (default), local, proxy or node.
	Type string `yaml:"type"`
	// Proxy names a proxy profile, or none for a direct connection.
	Proxy string `yaml:"proxy"`
	// Inbound says whether a webhook can reach the watcher: direct or
	// none (polling only).
	Inbound string `yaml:"inbound"`
	// TLSServerName is the name the certificate of the endpoint is checked
	// against, when the address is a load balancer or a tunnel end.
	TLSServerName string `yaml:"tls_server_name"`
}

// ProxyConfig is a named proxy profile (design §11b): written once,
// referenced by name.
type ProxyConfig struct {
	Name string `yaml:"name"`
	Type string `yaml:"type"`

	URL      string   `yaml:"url"`
	Username string   `yaml:"username"`
	Password string   `yaml:"password"`
	NoProxy  []string `yaml:"no_proxy"`
	CACert   string   `yaml:"ca_cert"`
	// RemoteDNS has a socks5 proxy resolve the names (default true).
	RemoteDNS   *bool  `yaml:"remote_dns"`
	UseEnv      bool   `yaml:"use_env"`
	IdleTimeout string `yaml:"idle_timeout"`

	Host       string `yaml:"host"`
	SSHPort    int    `yaml:"ssh_port"`
	SSHUser    string `yaml:"ssh_user"`
	SSHKeyPath string `yaml:"ssh_key_path"`
	// SSHAgent and SSHCertificatePath are those of a connection of a
	// plan. PlacementHash has them only when they are set, so the
	// remembered placements of a configuration without them stay valid.
	SSHAgent           bool   `yaml:"ssh_agent" json:",omitempty"`
	SSHCertificatePath string `yaml:"ssh_certificate_path" json:",omitempty"`

	SSHPassword     string `yaml:"ssh_password"`
	HostKeyChecking string `yaml:"host_key_checking"`
	KnownHostsFile  string `yaml:"known_hosts_file"`
	TOFUFile        string `yaml:"tofu_file"`
}

// LabelledBlock makes proxy "corp" { ... } a profile named corp.
func (ProxyConfig) LabelledBlock() {}

// FlowConfig is the hop of a flow that is no region's: the Git server of
// the GitOps bindings.
type FlowConfig struct {
	Proxy string `yaml:"proxy"`
}

// Placement is how a region's endpoint is reached.
type Placement struct {
	// Type is local, proxy or node: auto resolved.
	Type          string
	Path          *netpath.Path
	TLSServerName string
	Inbound       string
}

// HasConnectionLayer reports whether the configuration says how the
// endpoints are reached. Without it the flows connect as before: directly,
// or through the proxy variables of the environment.
func (c *Config) HasConnectionLayer() bool {
	if c == nil {
		return false
	}
	if c.Placement != nil || len(c.Proxies) > 0 || c.Git != nil {
		return true
	}
	return slices.ContainsFunc(c.Regions, func(r RegionConfig) bool { return r.Placement != nil })
}

// checkPlacement checks the proxy profiles and the placements.
func (c *Config) checkPlacement() []error {
	var errs []error

	names := map[string]bool{}
	for _, p := range c.Proxies {
		if names[p.Name] {
			errs = append(errs, fmt.Errorf("proxy %q is given twice", p.Name))
		}
		names[p.Name] = true
		errs = append(errs, checkProxy(&p)...)
	}

	checkOne := func(where string, pl *PlacementConfig) {
		if pl == nil {
			return
		}
		switch pl.Type {
		case "", PlacementAuto, PlacementLocal, PlacementProxy, PlacementNode:
		default:
			errs = append(errs, fmt.Errorf("%splacement type %q: auto, local, proxy or node", where, pl.Type))
		}
		switch pl.Inbound {
		case "", InboundDirect, InboundNone:
		default:
			errs = append(errs, fmt.Errorf("%splacement inbound %q: direct or none", where, pl.Inbound))
		}
		if pl.Proxy != "" && pl.Proxy != ProxyNone && !names[pl.Proxy] {
			errs = append(errs, fmt.Errorf("%splacement proxy %q is no proxy block", where, pl.Proxy))
		}
		if pl.Proxy != "" && pl.Proxy != ProxyNone && (pl.Type == PlacementLocal || pl.Type == PlacementNode) {
			errs = append(errs, fmt.Errorf("%splacement %s reaches the agent on this machine: it takes no proxy", where, pl.Type))
		}
	}

	checkOne("", c.Placement)
	for i := range c.Regions {
		r := &c.Regions[i]
		checkOne("region "+r.Name+": ", r.Placement)

		typ := c.placementType(r)
		if (typ == PlacementLocal || typ == PlacementNode) && r.Address != "" && !loopback(r.Address) {
			errs = append(errs, fmt.Errorf("region %s: placement %s reaches the agent at 127.0.0.1, not %s", r.Name, typ, r.Address))
		}
	}

	if c.Git != nil && c.Git.Proxy != "" && c.Git.Proxy != ProxyNone && !names[c.Git.Proxy] {
		errs = append(errs, fmt.Errorf("git proxy %q is no proxy block", c.Git.Proxy))
	}

	return errs
}

func checkProxy(p *ProxyConfig) []error {
	var errs []error
	what := fmt.Sprintf("proxy %q", p.Name)

	if p.Name == "" || p.Name == ProxyNone {
		errs = append(errs, errors.New("a proxy block has a label other than none: proxy \"corp\" { ... }"))
	}
	if p.IdleTimeout != "" {
		if d, err := time.ParseDuration(p.IdleTimeout); err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s: idle_timeout %q is no duration", what, p.IdleTimeout))
		}
	}

	switch p.Type {
	case netpath.TypeHTTP, netpath.TypeSOCKS5:
		if p.URL == "" && !p.UseEnv {
			errs = append(errs, fmt.Errorf("%s: url is required (or use_env = true)", what))
		}
		if p.URL != "" && p.UseEnv {
			errs = append(errs, fmt.Errorf("%s: url and use_env exclude each other", what))
		}
		if p.Host != "" || p.SSHUser != "" || p.SSHKeyPath != "" || p.SSHAgent || p.SSHCertificatePath != "" {
			errs = append(errs, fmt.Errorf("%s: host, ssh_user, ssh_key_path, ssh_agent and ssh_certificate_path are keys of a proxy of type ssh", what))
		}
		if p.RemoteDNS != nil && p.Type != netpath.TypeSOCKS5 {
			errs = append(errs, fmt.Errorf("%s: remote_dns is a key of a proxy of type socks5", what))
		}
	case netpath.TypeSSH:
		if p.Host == "" || p.SSHUser == "" {
			errs = append(errs, fmt.Errorf("%s: host and ssh_user are required", what))
		}
		switch {
		case p.SSHCertificatePath != "" && p.SSHKeyPath == "" && !p.SSHAgent:
			errs = append(errs, fmt.Errorf("%s: ssh_certificate_path needs the key of the certificate: set ssh_key_path or ssh_agent", what))
		case p.SSHKeyPath == "" && !p.SSHAgent && p.SSHPassword == "":
			errs = append(errs, fmt.Errorf("%s: ssh_agent, ssh_key_path or ssh_password is required", what))
		}
		if p.URL != "" || p.UseEnv || len(p.NoProxy) > 0 {
			errs = append(errs, fmt.Errorf("%s: url, use_env and no_proxy are keys of a proxy of type http or socks5", what))
		}
		switch p.HostKeyChecking {
		case "", "strict", "tofu", "off":
		default:
			errs = append(errs, fmt.Errorf("%s: host_key_checking %q: strict, tofu or off", what, p.HostKeyChecking))
		}
		if p.HostKeyChecking == "tofu" && p.TOFUFile == "" {
			errs = append(errs, fmt.Errorf("%s: host_key_checking tofu records the key in tofu_file", what))
		}
	default:
		errs = append(errs, fmt.Errorf("%s: type %q: http, socks5 or ssh (no NTLM, Kerberos or PAC)", what, p.Type))
	}
	return errs
}

// placementType is the placement of a region as configured, auto
// resolved: inside a Norca task node, a loopback address local, anything
// else proxy.
func (c *Config) placementType(r *RegionConfig) string {
	typ := ""
	if r != nil && r.Placement != nil {
		typ = r.Placement.Type
	}
	if (typ == "" || typ == PlacementAuto) && c.Placement != nil {
		typ = c.Placement.Type
	}
	if typ != "" && typ != PlacementAuto {
		return typ
	}
	switch {
	case os.Getenv("NORCA_ALLOC_ID") != "":
		return PlacementNode
	case r != nil && r.Address != "" && loopback(r.Address):
		return PlacementLocal
	}
	return PlacementProxy
}

// loopback reports whether an address names this machine.
func loopback(address string) bool {
	host := address
	if u, err := url.Parse(address); err == nil && u.Host != "" {
		host = u.Hostname()
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// RegionPlacement is how the endpoint of a region is reached at address;
// typ and override are --placement and --proxy (none: direct), and
// resolve decrypts a secret of a profile.
func (c *Config) RegionPlacement(r *RegionConfig, address, typ, override string, resolve func(string) (string, error)) (*Placement, error) {
	pl := &Placement{Type: c.placementType(r), Inbound: InboundDirect}
	switch typ {
	case "", PlacementAuto:
	case PlacementLocal, PlacementProxy, PlacementNode:
		pl.Type = typ
	default:
		return nil, fmt.Errorf("--placement %q: auto, local, proxy or node", typ)
	}
	if (pl.Type == PlacementLocal || pl.Type == PlacementNode) && address != "" && !loopback(address) {
		return nil, fmt.Errorf("placement %s reaches the agent at 127.0.0.1, not %s", pl.Type, address)
	}
	if override != "" && override != ProxyNone && !slices.ContainsFunc(c.Proxies, func(p ProxyConfig) bool { return p.Name == override }) {
		return nil, fmt.Errorf("--proxy %q is no proxy block of the startup configuration", override)
	}

	proxyName := ""
	if c.Placement != nil {
		proxyName, pl.Inbound = c.Placement.Proxy, firstOf(c.Placement.Inbound, pl.Inbound)
		pl.TLSServerName = c.Placement.TLSServerName
	}
	if r != nil && r.Placement != nil {
		proxyName = firstOf(r.Placement.Proxy, proxyName)
		pl.Inbound = firstOf(r.Placement.Inbound, pl.Inbound)
		pl.TLSServerName = firstOf(r.Placement.TLSServerName, pl.TLSServerName)
	}
	if override != "" {
		proxyName = override
	}
	if pl.Type == PlacementLocal || pl.Type == PlacementNode {
		if override != "" && override != ProxyNone {
			return nil, fmt.Errorf("--proxy %s: placement %s reaches the agent on this machine", override, pl.Type)
		}
		proxyName = ""
	}

	path, err := c.path(proxyName, resolve)
	if err != nil {
		return nil, err
	}
	pl.Path = path
	return pl, nil
}

// GitPath is the path of the Git flow of the GitOps bindings.
func (c *Config) GitPath(resolve func(string) (string, error)) (*netpath.Path, error) {
	name := ""
	if c.Git != nil {
		name = c.Git.Proxy
	}
	return c.path(name, resolve)
}

// path is the path of a profile; empty or none is direct.
func (c *Config) path(name string, resolve func(string) (string, error)) (*netpath.Path, error) {
	if name == "" || name == ProxyNone {
		return netpath.Direct(), nil
	}
	p, err := c.Profile(name, resolve)
	if err != nil {
		return nil, err
	}
	return netpath.New(p)
}

// Profile is the proxy profile of name with its secrets resolved and its
// files read.
func (c *Config) Profile(name string, resolve func(string) (string, error)) (*netpath.Profile, error) {
	i := slices.IndexFunc(c.Proxies, func(p ProxyConfig) bool { return p.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("proxy %q is not in the startup configuration", name)
	}
	pc := c.Proxies[i]

	secret := func(v string) (string, error) {
		if v == "" || resolve == nil {
			return v, nil
		}
		return resolve(v)
	}
	password, err := secret(pc.Password)
	if err != nil {
		return nil, fmt.Errorf("proxy %s: password: %w", name, err)
	}
	sshPassword, err := secret(pc.SSHPassword)
	if err != nil {
		return nil, fmt.Errorf("proxy %s: ssh_password: %w", name, err)
	}

	p := &netpath.Profile{
		Name: pc.Name, Type: pc.Type, URL: pc.URL, Username: pc.Username, Password: password,
		NoProxy: pc.NoProxy, RemoteDNS: pc.RemoteDNS, UseEnv: pc.UseEnv,
		Host: pc.Host, SSHPort: pc.SSHPort, SSHUser: pc.SSHUser, SSHKeyPath: c.Path(pc.SSHKeyPath), SSHPassword: sshPassword,
		SSHAgent: pc.SSHAgent, SSHCertificatePath: c.Path(pc.SSHCertificatePath),
		HostKeyChecking: pc.HostKeyChecking, KnownHostsFile: c.Path(pc.KnownHostsFile), TOFUFile: c.Path(pc.TOFUFile),
	}
	if pc.IdleTimeout != "" {
		p.IdleTimeout, _ = time.ParseDuration(pc.IdleTimeout)
	}
	if pc.CACert != "" {
		data, err := os.ReadFile(c.Path(pc.CACert))
		if err != nil {
			return nil, fmt.Errorf("proxy %s: ca_cert: %w", name, err)
		}
		p.CACertPEM = string(data)
	}
	return p, nil
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
