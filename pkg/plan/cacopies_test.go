// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const copiesHead = `
metadata: {name: prod}
inventory:
  bastions:
    - {name: jump, host: 192.0.2.1, ssh_user: j, ssh_key_path: k}
  masters:
    - {host: 10.0.0.1, hostname: s1, cluster_address: 10.8.0.1, connection: {ssh_user: deploy, ssh_key_path: ~/.ssh/k, ssh_key_passphrase: pp, become: true, become_password: bp, ssh_port: 2222}}
  clients:
    - {host: 10.0.0.2, hostname: c1, connection: {ssh_user: deploy, ssh_key_path: ~/.ssh/k, ssh_key_passphrase: pp, become: true, become_password: bp, ssh_port: 2222}}
security:
  tls_enabled: true
  pki:
    ca_copies:
`

func copiesPlan(t *testing.T, entries string) (*DeploymentPlan, error) {
	t.Helper()
	return Parse([]byte(copiesHead+entries), FormatYAML, t.TempDir())
}

func TestCACopies_Formats(t *testing.T) {
	want := []CACopyConfig{
		{Name: "monitoring", Address: "10.0.0.50", Path: "/etc/prometheus/norca-ca.pem", Restart: "prometheus"},
		{Name: "edge-7", Address: "10.0.0.77", Client: true, Connection: ConnectionConfig{SSHUser: "anna"}},
	}
	fromYAML, err := copiesPlan(t, `
      - {name: monitoring, address: 10.0.0.50, path: /etc/prometheus/norca-ca.pem, restart: prometheus}
      - {name: edge-7, address: 10.0.0.77, client: true, connection: {ssh_user: anna}}
`)
	if err != nil {
		t.Fatal(err)
	}
	fromHCL, err := Parse([]byte(`
inventory {
  masters {
    host = "10.0.0.1"
    connection {
      ssh_user  = "deploy"
      ssh_agent = true
    }
  }
}
security {
  tls_enabled = true
  pki {
    ca_copies "monitoring" {
      address = "10.0.0.50"
      path    = "/etc/prometheus/norca-ca.pem"
      restart = "prometheus"
    }
    ca_copies "edge-7" {
      address = "10.0.0.77"
      client  = true
      connection {
        ssh_user = "anna"
      }
    }
  }
}`), FormatHCL, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]*DeploymentPlan{"yaml": fromYAML, "hcl": fromHCL} {
		if got := p.CACopies(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v\nwant %+v", name, got, want)
		}
	}
	// A plan that is written again has the entries as they were given.
	file := filepath.Join(t.TempDir(), "plan.yaml")
	if err := fromYAML.SaveToFile(file); err != nil {
		t.Fatal(err)
	}
	again, err := LoadFromFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.CACopies(); !reflect.DeepEqual(got, want) {
		t.Errorf("written: got %+v\nwant %+v", got, want)
	}
}

// What an entry does not say about its connection comes from the nodes, but never their password.
func TestCACopyNode_Connection(t *testing.T) {
	p, err := copiesPlan(t, "      []\n")
	if err != nil {
		t.Fatal(err)
	}
	jump, none := "jump", ""
	base := ConnectionConfig{Mode: "ssh", SSHUser: "deploy", SSHKeyPath: "~/.ssh/k", SSHKeyPassphrase: "pp", SSHPort: 2222,
		Become: true, HostKeyChecking: HostKeyTOFU}
	with := func(change func(*ConnectionConfig)) ConnectionConfig {
		c := base
		change(&c)
		return c
	}
	for name, tt := range map[string]struct {
		give, want ConnectionConfig
		platform   string
	}{
		"nothing given": {ConnectionConfig{}, base, ""},
		"the same user": {ConnectionConfig{SSHUser: "deploy", SSHPort: 22}, with(func(c *ConnectionConfig) { c.SSHPort = 22 }), ""},
		"another user":  {ConnectionConfig{SSHUser: "anna"}, with(func(c *ConnectionConfig) { c.SSHUser, c.Become = "anna", false }), ""},
		"another key": {ConnectionConfig{SSHAgent: true}, with(func(c *ConnectionConfig) {
			c.SSHKeyPath, c.SSHKeyPassphrase, c.SSHAgent = "", "", true
		}), ""},
		"a password": {ConnectionConfig{SSHPassword: "x"}, with(func(c *ConnectionConfig) {
			c.SSHKeyPath, c.SSHKeyPassphrase, c.SSHPassword = "", "", "x"
		}), ""},
		"a bastion": {ConnectionConfig{Bastion: &jump, HostKeyChecking: HostKeyStrict}, with(func(c *ConnectionConfig) {
			c.Bastion, c.HostKeyChecking = &jump, HostKeyStrict
		}), ""},
		"no bastion": {ConnectionConfig{Bastion: &none}, with(func(c *ConnectionConfig) { c.Bastion = &none }), ""},
		"Windows":    {ConnectionConfig{}, with(func(c *ConnectionConfig) { c.Become = false }), "windows"},
		"local":      {ConnectionConfig{Mode: "local"}, ConnectionConfig{Mode: "local", SSHPort: 22, HostKeyChecking: HostKeyTOFU}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			n := p.CACopyNode(&CACopyConfig{Name: "m", Address: "10.0.0.50", Platform: tt.platform, Connection: tt.give})
			if !reflect.DeepEqual(n.Connection, tt.want) {
				t.Errorf("got %+v\nwant %+v", n.Connection, tt.want)
			}
			if n.Host != "10.0.0.50" || n.Hostname != "m" {
				t.Errorf("got the node %+v", n)
			}
		})
	}
}

// One node with another login does not give its own to a machine that is no node.
func TestCACopyNode_NodesDiffer(t *testing.T) {
	p, err := copiesPlan(t, "      []\n")
	if err != nil {
		t.Fatal(err)
	}
	p.Inventory.Clients[0].Connection = ConnectionConfig{Mode: "ssh", SSHUser: "other", SSHKeyPath: "o", SSHPort: 22, HostKeyChecking: HostKeyStrict}
	want := ConnectionConfig{Mode: "ssh", SSHPort: 22, HostKeyChecking: HostKeyTOFU}
	if got := p.CACopyNode(&CACopyConfig{Address: "10.0.0.50"}).Connection; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	// A local node has no login that counts.
	p.Inventory.Clients[0].Connection = ConnectionConfig{Mode: "local"}
	if got := p.CACopyNode(&CACopyConfig{Address: "10.0.0.50"}).Connection; got.SSHUser != "deploy" {
		t.Errorf("got %+v", got)
	}
}

// With inventory.dir the defaults of its nodes count, also when a node has others.
func TestCACopyNode_InventoryDir(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("inv/defaults.yaml", "node: {connection: {ssh_user: deploy, ssh_key_path: key}}\n")
	write("inv/eu/nodes.yaml", "masters: [{host: 10.0.0.1}, {host: 10.0.0.2, connection: {ssh_user: other}}, {host: 10.0.0.3}]\n")
	write("plan.yaml", `
metadata: {region: eu}
inventory: {dir: inv}
security: {tls_enabled: true, pki: {ca_copies: [{name: m, address: 10.0.0.50, path: /ca.pem}]}}
`)
	p, err := LoadFromFile(filepath.Join(dir, "plan.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	c := p.CACopyNode(&p.CACopies()[0]).Connection
	if c.SSHUser != "deploy" || filepath.ToSlash(c.SSHKeyPath) != "inv/key" {
		t.Errorf("got %+v", c)
	}
}

func TestValidateCACopies(t *testing.T) {
	for name, tt := range map[string]struct{ entries, want string }{
		"fine": {`
      - {name: m, address: 10.0.0.50, path: /a.pem}
      - {name: m2, address: 10.0.0.50, path: /b.pem, restart: "postgresql@16-main.service"}
      - {name: w, address: "2001:db8::7", path: 'C:\certs\a.pem', platform: windows, restart: Prometheus Server (x)}
      - {name: e, address: 10.0.0.77, client: true, path: /ca, cert_path: /c, key_path: /k}
      - {name: ci, address: 10.0.0.60, path: /home/ci/ca.pem, cli: true}
      - {name: e2, address: 10.0.0.78, client: true, cli: true}
      - {name: far, address: 10.0.0.2, path: /a.pem, connection: {bastion: jump}}
`, ""},
		"no name":          {"      - {address: 10.0.0.50, path: /a}", "'name' field is required"},
		"bad name":         {"      - {name: 'a b', address: 10.0.0.50, path: /a}", "the name must be"},
		"same name":        {"      - {name: m, address: 10.0.0.50, path: /a}\n      - {name: M, address: 10.0.0.51, path: /a}", "given twice"},
		"name of a node":   {"      - {name: C1, address: 10.0.0.50, client: true}", "the name is that of the node c1"},
		"no address":       {"      - {name: m, path: /a}", "'address' field is required"},
		"address and port": {"      - {name: m, address: '10.0.0.50:22', path: /a}", "a port is connection.ssh_port"},
		"no host":          {"      - {name: m, address: 'anna@h', path: /a}", "not the name or the IP address"},
		"a node":           {"      - {name: m, address: 10.0.0.2, path: /a}", "is the node c1 of the plan, and each apply gives it the CA"},
		"a node inside":    {"      - {name: m, address: 10.8.0.1, path: /a}", "is the node s1 of the plan"},
		"no path":          {"      - {name: m, address: 10.0.0.50}", "'path' field is required"},
		"relative path":    {"      - {name: m, address: 10.0.0.50, path: a.pem}", "must be a whole path"},
		"a directory":      {"      - {name: m, address: 10.0.0.50, path: /etc/}", "not of a directory"},
		"path of Windows":  {`      - {name: m, address: 10.0.0.50, path: 'C:\a'}`, "platform: windows"},
		"a line end":       {`      - {name: m, address: 10.0.0.50, path: "/a\nb"}`, "takes the path of a file"},
		"platform":         {"      - {name: m, address: 10.0.0.50, path: /a, platform: bsd}", "must be linux or windows"},
		"same file":        {"      - {name: m, address: H, path: /a}\n      - {name: n, address: h, path: /a}", "the same file"},
		"client twice":     {"      - {name: m, address: h, client: true}\n      - {name: n, address: h, client: true}", "the same file"},
		"client restart":   {"      - {name: m, address: h, client: true, restart: x}", "restart does not go with client"},
		"the agent":        {"      - {name: m, address: h, path: /ca, restart: norca}", "set client: true instead"},
		"the unit":         {"      - {name: m, address: h, path: /ca, restart: Norca.service}", "set client: true instead"},
		"cli twice":        {"      - {name: m, address: h, path: /d/a, cli: true}\n      - {name: n, address: h, path: /d/b, cli: true}", "the same file"},
		"cli and its CA":   {"      - {name: m, address: h, path: /d/cli.pem, cli: true}", "no other file can have one of these names"},
		"cli and a client": {"      - {name: m, address: h, client: true, cli: true, path: /d/ca, cert_path: /d/c, key_path: /d/cli-key.pem}", "no other file"},
		"half a client":    {"      - {name: m, address: h, client: true, path: /ca}", "set all three, or none"},
		"one path twice":   {"      - {name: m, address: h, client: true, path: /ca, cert_path: /c, key_path: /c}", "also the path of another"},
		"key without":      {"      - {name: m, address: h, path: /ca, key_path: /c}", "go with client: true"},
		"a pattern":        {"      - {name: m, address: h, path: /ca, restart: 'prom*'}", "the name of one service"},
		"a flag":           {"      - {name: m, address: h, path: /ca, restart: --now}", "the name of one service"},
		"mode":             {"      - {name: m, address: h, path: /ca, connection: {mode: telnet}}", "must be local or ssh"},
		"port":             {"      - {name: m, address: h, path: /ca, connection: {ssh_port: 70000}}", "ssh_port 70000"},
		"host key":         {"      - {name: m, address: h, path: /ca, connection: {host_key_checking: maybe}}", "must be tofu, strict or off"},
		"become Windows":   {`      - {name: m, address: h, path: 'C:\a', platform: windows, connection: {become: true}}`, "not supported on Windows"},
		"bastion":          {"      - {name: m, address: h, path: /ca, connection: {bastion: nobody}}", "is not in inventory.bastions"},
		"unknown key":      {"      - {name: m, address: h, path: /ca, reload: x}", "reload"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := copiesPlan(t, tt.entries)
			switch {
			case tt.want == "" && err != nil:
				t.Error(err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("got the error %v, want one with %q", err, tt.want)
			}
		})
	}
}

func TestValidateCACopies_NothingInCommon(t *testing.T) {
	p, err := copiesPlan(t, "      []\n")
	if err != nil {
		t.Fatal(err)
	}
	copies := []CACopyConfig{{Name: "m", Address: "h", Path: "/ca"}}
	p.Inventory.Clients[0].Connection.SSHUser = "other"
	if err := p.ValidateCACopies(copies); err == nil || !strings.Contains(err.Error(), "ssh_user is missing") {
		t.Error(err)
	}
	p.Inventory.Clients[0].Connection.SSHUser = "deploy"
	for _, n := range []*NodeConfig{&p.Inventory.Masters[0], &p.Inventory.Clients[0]} {
		n.Connection.SSHKeyPath, n.Connection.SSHPassword = "", "secret"
	}
	if err := p.ValidateCACopies(copies); err == nil || !strings.Contains(err.Error(), "password is not given") {
		t.Error(err)
	}
	p.Security.TLSEnabled = false
	if err := p.ValidateCACopies(copies); err == nil || !strings.Contains(err.Error(), "tls_enabled") {
		t.Error(err)
	}
}

func TestParseCACopyTarget(t *testing.T) {
	for text, want := range map[string]CACopyConfig{
		"anna@10.0.0.61:/home/anna/norca-ca.pem": {Address: "10.0.0.61", Path: "/home/anna/norca-ca.pem", Connection: ConnectionConfig{SSHUser: "anna"}},
		"ci.example.com:/ca.pem":                 {Address: "ci.example.com", Path: "/ca.pem"},
		"h:2222:/a:b@c.pem":                      {Address: "h", Path: "/a:b@c.pem", Connection: ConnectionConfig{SSHPort: 2222}},
		"[2001:db8::7]:/ca.pem":                  {Address: "2001:db8::7", Path: "/ca.pem"},
		"a@[2001:db8::7]:22:/ca.pem":             {Address: "2001:db8::7", Path: "/ca.pem", Connection: ConnectionConfig{SSHUser: "a", SSHPort: 22}},
		`win:C:\certs\ca.pem`:                    {Address: "win", Path: `C:\certs\ca.pem`, Platform: "windows"},
		`CORP\bob@win:22:c:/certs/ca.pem`:        {Address: "win", Path: "c:/certs/ca.pem", Platform: "windows", Connection: ConnectionConfig{SSHUser: `CORP\bob`, SSHPort: 22}},
		"bob@corp.example@h:/ca.pem":             {Address: "h", Path: "/ca.pem", Connection: ConnectionConfig{SSHUser: "bob@corp.example"}},
	} {
		want.Target = text
		if want.Platform == "" {
			want.Platform = "linux"
		}
		got, err := ParseCACopyTarget(text)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v\nwant %+v", text, got, err, want)
		}
	}
	for text, want := range map[string]string{
		"":                     "is not of the form",
		"h":                    "is not of the form",
		"h:ca.pem":             "is not of the form",
		"/ca.pem":              "is not of the form",
		"@h:/ca.pem":           "is not of the form",
		"2001:db8::7:/ca.pem":  "needs brackets",
		"[h]:/ca.pem":          "is not an IPv6 address",
		"h:0:/ca.pem":          "is not a port",
		"h:99999999999:/a.pem": "is not a port",
	} {
		if _, err := ParseCACopyTarget(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got the error %v, want one with %q", text, err, want)
		}
	}
}

func TestCACopies_CLI(t *testing.T) {
	entries := "      - {name: ci, address: h, path: /home/ci/ca.pem, cli: true}\n      - {name: m, address: h, path: /m.pem}\n"
	p, err := copiesPlan(t, entries)
	if err != nil {
		t.Fatal(err)
	}
	found := func() string {
		for _, w := range p.Warnings() {
			if strings.Contains(w, "cli: true") {
				return w
			}
		}
		return ""
	}
	if w := found(); !strings.HasSuffix(w, "then: ci") || !strings.Contains(w, "verify_https_client") {
		t.Errorf("got the warning %q", w)
	}
	p.Security.VerifyHTTPSClient = true
	if w := found(); w != "" {
		t.Errorf("got the warning %q", w)
	}
	if c, err := ParseCACopyTarget("h:/ca.pem"); err != nil || c.CLI {
		t.Errorf("--to asks for the key of an operator: %+v, %v", c, err)
	}
	for _, tt := range []struct{ platform, path, cert, key string }{
		{"", "/a/b.pem", "/a/cli.pem", "/a/cli-key.pem"},
		{"linux", `/a\b.pem`, "/cli.pem", "/cli-key.pem"},
		{"windows", `C:\a b\ca.pem`, `C:\a b\cli.pem`, `C:\a b\cli-key.pem`},
	} {
		c := &CACopyConfig{Platform: tt.platform}
		if cert, key := c.CLIPaths(tt.path); cert != tt.cert || key != tt.key {
			t.Errorf("%s: got %s and %s", tt.path, cert, key)
		}
	}
}
