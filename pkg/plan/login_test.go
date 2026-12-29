// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"slices"
	"strings"
	"testing"
)

func TestLogin_Formats(t *testing.T) {
	const hcl = `
metadata {
  region = "eu"
}
inventory {
  bastions "jump" {
    host                 = "192.0.2.1"
    ssh_user             = "jump"
    ssh_agent            = true
    ssh_certificate_path = "jump-cert.pub"
  }
  masters {
    host = "10.1.0.11"
    connection {
      ssh_agent            = true
      ssh_certificate_path = "deploy-cert.pub"
      bastion              = "jump"
    }
  }
}
`
	const yaml = `
metadata: {region: eu}
inventory:
  bastions: [{name: jump, host: 192.0.2.1, ssh_user: jump, ssh_agent: true, ssh_certificate_path: jump-cert.pub}]
  masters: [{host: 10.1.0.11, connection: {ssh_agent: true, ssh_certificate_path: deploy-cert.pub, bastion: jump}}]
`
	for format, src := range map[Format]string{FormatHCL: hcl, FormatYAML: yaml} {
		p, err := Parse([]byte(src), format, "")
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", format, err)
		}
		if c := p.Inventory.Masters[0].Connection; !c.SSHAgent || c.SSHCertificatePath != "deploy-cert.pub" {
			t.Errorf("%s: the node has %+v", format, c)
		}
		if b := p.Inventory.Bastions[0]; !b.SSHAgent || b.SSHCertificatePath != "jump-cert.pub" {
			t.Errorf("%s: the bastion has %+v", format, b)
		}
	}
}

// Each key of a login can come from a variable, in a node and in a bastion.
func TestLogin_Variables(t *testing.T) {
	const hcl = `
variables {
  agent = true
  cert  = "certs/deploy-cert.pub"
  key   = "keys/deploy.pub"
}
inventory {
  bastions "jump" {
    host                 = "192.0.2.1"
    ssh_user             = "jump"
    ssh_agent            = "${var.agent}"
    ssh_certificate_path = "${var.cert}"
    ssh_key_path         = "${var.key}"
  }
  masters {
    host = "10.1.0.11"
    connection {
      ssh_agent            = "${var.agent}"
      ssh_certificate_path = "${var.cert}"
      ssh_key_path         = "/etc/${var.key}"
      bastion              = "jump"
    }
  }
}
`
	const yaml = `
variables: {agent: true, cert: certs/deploy-cert.pub, key: keys/deploy.pub}
inventory:
  bastions: [{name: jump, host: 192.0.2.1, ssh_user: jump, ssh_agent: "${var.agent}", ssh_certificate_path: "${var.cert}", ssh_key_path: "${var.key}"}]
  masters: [{host: 10.1.0.11, connection: {ssh_agent: "${var.agent}", ssh_certificate_path: "${var.cert}", ssh_key_path: "/etc/${var.key}", bastion: jump}}]
`
	const json = `{"variables": {"agent": true, "cert": "certs/deploy-cert.pub", "key": "keys/deploy.pub"}, "inventory": {
  "bastions": [{"name": "jump", "host": "192.0.2.1", "ssh_user": "jump", "ssh_agent": "${var.agent}", "ssh_certificate_path": "${var.cert}", "ssh_key_path": "${var.key}"}],
  "masters": [{"host": "10.1.0.11", "connection": {"ssh_agent": "${var.agent}", "ssh_certificate_path": "${var.cert}", "ssh_key_path": "/etc/${var.key}", "bastion": "jump"}}]}}`
	for format, src := range map[Format]string{FormatHCL: hcl, FormatYAML: yaml, FormatJSON: json} {
		p := mustParse(t, format, src)
		if c := p.Inventory.Masters[0].Connection; !c.SSHAgent || c.SSHCertificatePath != "certs/deploy-cert.pub" || c.SSHKeyPath != "/etc/keys/deploy.pub" {
			t.Errorf("%s: the node has %+v", format, c)
		}
		if b := p.Inventory.Bastions[0]; !b.SSHAgent || b.SSHCertificatePath != "certs/deploy-cert.pub" || b.SSHKeyPath != "keys/deploy.pub" {
			t.Errorf("%s: the bastion has %+v", format, b)
		}
		if w := p.Warnings(); len(w) != 0 {
			t.Errorf("%s: warnings %q", format, w)
		}
	}
}

// The rules of a login count for the values of the variables, and an error shows none of them.
func TestLogin_VariablesErrors(t *testing.T) {
	const vars = "variables: {no: false, text: Zq7, empty: '', cert: Zq7}\n"
	node := func(login string) string {
		return "inventory: {masters: [{host: 10.1.0.11, connection: {" + login + "}}]}\n"
	}
	bastion := func(login string) string {
		return "inventory: {bastions: [{name: jump, host: 192.0.2.1, ssh_user: u, " + login + "}], masters: [{host: 10.1.0.11, connection: {bastion: jump}}]}\n"
	}
	for _, tt := range []struct{ name, plan, want string }{
		{"node: a text for ssh_agent", node(`ssh_agent: "${var.text}"`), `inventory.masters[0].connection.ssh_agent`},
		{"bastion: a text for ssh_agent", bastion(`ssh_agent: "${var.text}"`), `inventory.bastions[0].ssh_agent`},
		{"node: the agent is off", node(`ssh_agent: "${var.no}", ssh_certificate_path: "${var.cert}"`), "connection.ssh_certificate_path needs the key"},
		{"bastion: the key is empty", bastion(`ssh_key_path: "${var.empty}", ssh_certificate_path: "${var.cert}"`), "ssh_certificate_path needs the key"},
		{"node: no such variable", node(`ssh_agent: true, ssh_certificate_path: "${var.certs}"`), `no variable "certs"`},
	} {
		if _, err := Parse([]byte(vars+tt.plan), FormatYAML, ""); err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), secretMark) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

// Without the line of ssh_private_key, YAML reads its text as a part of the value before it.
// Errors and warnings of a connection name these values, so the plan does not load.
func TestLogin_KeyInAnotherValue(t *testing.T) {
	const text = "\n          -----BEGIN OPENSSH PRIVATE KEY-----\n          Zq7\n          -----END OPENSSH PRIVATE KEY-----\n"
	node := func(key string) string {
		return "inventory:\n  masters:\n    - host: 10.1.0.11\n      connection:\n        ssh_agent: true\n        " + key + ": u" + text
	}
	bastion := func(key string) string {
		all := "    - ssh_agent: true\n"
		for _, k := range []string{"name", "host", "ssh_user"} {
			if k != key {
				all += "      " + k + ": \"192.0.2.1\"\n"
			}
		}
		return "inventory:\n  masters: [{host: 10.1.0.11, connection: {bastion: \"192.0.2.1\"}}]\n  bastions:\n" + all + "      " + key + ": u" + text
	}
	leaving := func(key string) string {
		return "inventory:\n  masters: [{host: 10.1.0.11}]\n  decommission:\n    - hostname: w9\n      connection:\n        " + key + ": u" + text
	}
	paths := []string{"ssh_user", "ssh_key_path", "ssh_certificate_path", "known_hosts_file"}
	for _, tt := range []struct {
		name string
		plan func(string) string
		keys []string
		want string
	}{
		{"node", node, paths, "master[0] (10.1.0.11): connection."},
		{"node that leaves", leaving, paths, "connection."},
		{"bastion", bastion, append([]string{"host"}, paths...), "bastions[0]"},
	} {
		for _, key := range tt.keys {
			_, err := Parse([]byte(tt.plan(key)), FormatYAML, "")
			if err == nil || !strings.Contains(err.Error(), key+" has the text of a key in it") || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), secretMark) {
				t.Errorf("%s: %s: %v", tt.name, key, err)
			}
		}
	}
	// A file can have any other name.
	if _, err := Parse([]byte(node("ssh_key_path")[:strings.Index(node("ssh_key_path"), "\n          ")]+" my key.pem\n"), FormatYAML, ""); err != nil {
		t.Error(err)
	}
}

// A certificate is of no use without its key. The files are not opened, as a CI job has none
// of them.
func TestLogin_CertificateNeedsAKey(t *testing.T) {
	node := func(login string) string {
		return "inventory:\n  masters: [{host: 10.1.0.11, connection: {" + login + "}}]\n"
	}
	bastion := func(login string) string {
		return "inventory:\n  bastions: [{name: jump, host: 192.0.2.1, ssh_user: u, " + login + "}]\n  masters: [{host: 10.1.0.11, connection: {bastion: jump}}]\n"
	}
	for _, tt := range []struct {
		name, plan string
		want       []string // none: valid
	}{
		{"node: a key file", node("ssh_certificate_path: none, ssh_key_path: none"), nil},
		{"node: a key in the plan", node("ssh_certificate_path: none, ssh_private_key: x"), nil},
		{"node: the agent", node("ssh_certificate_path: none, ssh_agent: true"), nil},
		{"node: nothing", node("ssh_certificate_path: none"), []string{"master[0] (10.1.0.11): connection.ssh_certificate_path needs the key", "ssh_key_path", "ssh_private_key", "ssh_agent"}},
		{"node: a password", node("ssh_certificate_path: none, ssh_password: s3cret"), []string{"connection.ssh_certificate_path needs the key"}},
		{"node: this machine", node("mode: local, ssh_certificate_path: none"), nil},
		{"client", node("") + "  clients: [{host: 10.1.0.12, connection: {ssh_certificate_path: none}}]\n", []string{"client[0] (10.1.0.12): connection.ssh_certificate_path needs the key"}},
		{"bastion: a key file", bastion("ssh_certificate_path: none, ssh_key_path: none"), nil},
		{"bastion: the agent alone", bastion("ssh_agent: true"), nil},
		{"bastion: nothing", bastion("ssh_certificate_path: none"), []string{"bastions[0] (jump): ssh_certificate_path needs the key", "ssh_agent"}},
		{"bastion: a password", bastion("ssh_certificate_path: none, ssh_password: s3cret"), []string{"bastions[0] (jump): ssh_certificate_path needs the key"}},
		{"bastion: no login", bastion("ssh_port: 22"), []string{"bastion jump", "ssh_key_path", "ssh_private_key", "ssh_agent", "ssh_password"}},
		// The key can come from the list of installed nodes, which the engine reads.
		{"decommission: only a certificate", node("") + "  decommission: [{hostname: w9, connection: {ssh_certificate_path: none}}]\n", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Parse([]byte("metadata: {region: eu}\n"+tt.plan), FormatYAML, "")
			if err == nil {
				err = p.Validate()
			}
			if len(tt.want) == 0 && err != nil || len(tt.want) > 0 && err == nil {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q is not in %v", want, err)
				}
			}
			if err != nil && strings.Contains(err.Error(), "s3cret") {
				t.Errorf("a password in %v", err)
			}
		})
	}
}

func TestConnectionConfig_HasLogin(t *testing.T) {
	for _, tt := range []struct {
		name             string
		c                ConnectionConfig
		login, connected bool // HasLogin, HasConnection
	}{
		{"nothing", ConnectionConfig{}, false, false},
		{"a user", ConnectionConfig{SSHUser: "u"}, false, true},
		{"a key file", ConnectionConfig{SSHKeyPath: "k"}, true, true},
		{"a key", ConnectionConfig{SSHPrivateKey: "k"}, true, true},
		{"a password", ConnectionConfig{SSHPassword: "p"}, true, true},
		{"the agent", ConnectionConfig{SSHAgent: true}, true, true},
		{"a certificate", ConnectionConfig{SSHCertificatePath: "c"}, false, true},
		{"a passphrase", ConnectionConfig{SSHKeyPassphrase: "p"}, false, false},
		{"local", ConnectionConfig{Mode: "local"}, false, true},
	} {
		if got := tt.c.HasLogin(); got != tt.login {
			t.Errorf("%s: HasLogin %t", tt.name, got)
		}
		if got := tt.c.HasConnection(); got != tt.connected {
			t.Errorf("%s: HasConnection %t", tt.name, got)
		}
	}
}

// The path of a certificate is relative to the file of the inventory that has it, as that of a
// key.
func TestInventoryDir_CertificatePaths(t *testing.T) {
	p := mustLoadDir(t, map[string]string{
		"inventory/defaults.yaml":         "node: {connection: {ssh_agent: true, ssh_certificate_path: certs/all}}\n",
		"inventory/us-east/defaults.yaml": "clients: {connection: {ssh_certificate_path: ../region}}\n",
		"inventory/us-east/a.hcl":         serverFile,
		"inventory/us-east/b.yaml": "bastions: [{name: jump, host: 192.0.2.1, ssh_user: u, ssh_key_path: jump, ssh_certificate_path: jump-cert.pub}]\n" +
			"clients:\n  - host: 10.0.0.2\n  - {host: 10.0.0.3, connection: {ssh_certificate_path: certs/web}}\n  - {host: 10.0.0.4, connection: {ssh_certificate_path: ~/.ssh/own, ssh_agent: false, ssh_key_path: k}}\n" +
			"decommission: [{hostname: w9, connection: {ssh_certificate_path: certs/old}}]\n",
	})
	var got []string
	for _, n := range slices.Concat(p.Inventory.Masters, p.Inventory.Clients) {
		got = append(got, n.Connection.SSHCertificatePath)
	}
	got = append(got, p.Inventory.Decommission[0].Connection.SSHCertificatePath, p.Inventory.Bastions[0].SSHCertificatePath)
	want := []string{"../inventory/certs/all", "../inventory/region", "../inventory/us-east/certs/web", "~/.ssh/own", "../inventory/us-east/certs/old", "../inventory/us-east/jump-cert.pub"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if c := p.Inventory.Clients; !c[1].Connection.SSHAgent || c[2].Connection.SSHAgent {
		t.Errorf("ssh_agent of the defaults: %t, and of a node that says no: %t", c[1].Connection.SSHAgent, c[2].Connection.SSHAgent)
	}
}

// A binding has a login for its Git repository, and no key of a connection.
func TestGitOpsBinding_NoAgentAndNoCertificate(t *testing.T) {
	const plan = "metadata: {region: eu}\ninventory: {masters: [{host: 10.1.0.11}]}\ngitops: {bindings: [{name: web, github: {url: 'ssh://git@github.com/o/web.git'"
	if _, err := Parse([]byte(plan+"}}]}\n"), FormatYAML, ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ssh_agent: true", "ssh_certificate_path: c"} {
		name, _, _ := strings.Cut(key, ":")
		for place, src := range map[string]string{"github": plan + ", " + key + "}}]}\n", "binding": plan + "}, " + key + "}]}\n"} {
			if _, err := Parse([]byte(src), FormatYAML, ""); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s in the %s: %v", name, place, err)
			}
		}
	}
}
