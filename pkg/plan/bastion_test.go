// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const bastionHCL = `
inventory {
  bastions "us-east" {
    host               = "bastion.example.com"
    ssh_port           = 2200
    ssh_user           = "jump"
    ssh_key_path       = "keys/jump"
    ssh_key_passphrase = "p1"
    host_key_checking  = "strict"
    known_hosts_file   = "known_hosts"
  }
  bastions "eu" {
    host            = "192.0.2.2"
    ssh_user        = "jump"
    ssh_private_key = "!enc:v1:aes-gcm:b3du"
    ssh_password    = "!enc:v1:aes-gcm:c2hhcmVk"
  }
  masters {
    host = "10.1.0.11"
    connection {
      bastion = "us-east"
    }
  }
  clients {
    host = "10.1.0.21"
    connection {
      bastion      = "eu"
      forward_port = 2201
      ssh_port     = 2222
    }
  }
  clients {
    host = "10.1.0.22"
    connection {
      bastion = ""
    }
  }
}
`

const bastionYAML = `
inventory:
  bastions:
    - {name: us-east, host: bastion.example.com, ssh_port: 2200, ssh_user: jump, ssh_key_path: keys/jump,
       ssh_key_passphrase: p1, host_key_checking: strict, known_hosts_file: known_hosts}
    - {name: eu, host: 192.0.2.2, ssh_user: jump, ssh_private_key: "!enc:v1:aes-gcm:b3du", ssh_password: "!enc:v1:aes-gcm:c2hhcmVk"}
  masters:
    - {host: 10.1.0.11, connection: {bastion: us-east}}
  clients:
    - {host: 10.1.0.21, connection: {bastion: eu, forward_port: 2201, ssh_port: 2222}}
    - {host: 10.1.0.22, connection: {bastion: ""}}
`

// A bastion is a block with a label in HCL and an item of a list in YAML.
func TestBastions_Formats(t *testing.T) {
	want := []BastionConfig{
		{Name: "us-east", Host: "bastion.example.com", SSHPort: 2200, SSHUser: "jump", SSHKeyPath: "keys/jump",
			SSHKeyPassphrase: "p1", HostKeyChecking: HostKeyStrict, KnownHostsFile: "known_hosts"},
		// The defaults of a connection.
		{Name: "eu", Host: "192.0.2.2", SSHPort: 22, SSHUser: "jump", SSHPrivateKey: "!enc:v1:aes-gcm:b3du",
			SSHPassword: "!enc:v1:aes-gcm:c2hhcmVk", HostKeyChecking: HostKeyTOFU},
	}
	for format, text := range map[Format]string{FormatHCL: bastionHCL, FormatYAML: bastionYAML} {
		t.Run(string(format), func(t *testing.T) {
			p, err := Parse([]byte(text), format, "")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(p.Inventory.Bastions, want) {
				t.Errorf("got  %+v\nwant %+v", p.Inventory.Bastions, want)
			}

			through := func(c *ConnectionConfig) string {
				b, err := p.BastionOf(c)
				if err != nil {
					t.Fatal(err)
				}
				if b == nil {
					return "direct"
				}
				return b.Host
			}
			clients := p.Inventory.Clients
			if got := through(&p.Inventory.Masters[0].Connection); got != "bastion.example.com" {
				t.Errorf("the master goes through %s", got)
			}
			if got := through(&clients[0].Connection); got != "192.0.2.2" || clients[0].Connection.ForwardPort != 2201 || clients[0].Connection.SSHPort != 2222 {
				t.Errorf("the first client goes through %s, %+v", got, clients[0].Connection)
			}
			if got := through(&clients[1].Connection); got != "direct" || clients[1].Connection.Bastion == nil {
				t.Errorf("the second client goes through %s; the written \"\" is lost: %v", got, clients[1].Connection.Bastion == nil)
			}
			if got := through(&ConnectionConfig{}); got != "direct" {
				t.Errorf("a connection without a bastion goes through %s", got)
			}

			unknown := "asia"
			if b, err := p.BastionOf(&ConnectionConfig{Bastion: &unknown}); err == nil || b != nil ||
				!strings.Contains(err.Error(), `"asia"`) || !strings.Contains(err.Error(), `"us-east", "eu"`) {
				t.Errorf("an unknown bastion: %v, %v", b, err)
			}

			// Written and read again it is the same.
			saved := filepath.Join(t.TempDir(), "saved.yaml")
			if err := p.SaveToFile(saved); err != nil {
				t.Fatal(err)
			}
			again, err := LoadFromFile(saved)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(again.Inventory, p.Inventory) {
				t.Errorf("after a save\ngot  %+v\nwant %+v", again.Inventory, p.Inventory)
			}
		})
	}
}

func TestBastions_Validate(t *testing.T) {
	const jump = "{name: jump, host: 192.0.2.1, ssh_user: u, ssh_password: s3cret}"
	plan := func(bastions, masterConnection, rest string) string {
		return "inventory:\n  bastions: [" + bastions + "]\n  masters:\n    - {host: 10.1.0.11, connection: {" + masterConnection + "}}\n" + rest
	}
	clients := func(connections ...string) string {
		res := "  clients:\n"
		for i, c := range connections {
			res += "    - {host: 10.1.0.2" + string(rune('1'+i)) + ", connection: {" + c + "}}\n"
		}
		return res
	}
	// direct has a master as it is written and one client.
	direct := func(master, bastions, connection string) string {
		return "inventory:\n  bastions: [" + bastions + "]\n  masters: [{" + master + "}]\n" + clients(connection)
	}
	leaving := func(entry string) string { return "  decommission:\n    - {hostname: w9, " + entry + "}\n" }

	tests := []struct {
		name, plan string
		want       []string // none: valid
	}{
		{"only a host, all nodes have a port", plan("{name: jump, host: 192.0.2.1}", "bastion: jump, forward_port: 2201", clients("bastion: jump, forward_port: 2202")), nil},
		{"only a host, no node", plan("{name: jump, host: 192.0.2.1}", "", ""), nil},
		{"a login", plan(jump, "bastion: jump", clients("bastion: jump", `bastion: ""`)), nil},
		{"the same port of two bastions", plan("{name: a, host: 192.0.2.1}, {name: b, host: 192.0.2.2}", "bastion: a, forward_port: 2201", clients("bastion: b, forward_port: 2201")), nil},
		{"a local node without the bastion", plan(jump, `mode: local, bastion: ""`, ""), nil},

		{"an unknown name", plan(jump, "bastion: jmp", ""), []string{"master[0] (10.1.0.11): ", `connection.bastion "jmp"`, "jump"}},
		{"no bastion at all", plan("", "bastion: jump", ""), []string{`connection.bastion "jump"`, "inventory.bastions"}},
		{"a name given twice", plan(jump+", "+jump, "", ""), []string{"bastions[1] (jump)", "bastions[0]", "twice"}},
		{"no name", plan("{host: 192.0.2.1}", "", ""), []string{"bastions[0]: ", "name"}},
		{"no host", plan("{name: jump}", "", ""), []string{"bastions[0] (jump): ", "host"}},
		{"a wrong port", plan("{name: jump, host: 192.0.2.1, ssh_port: 70000}", "", ""), []string{"bastions[0] (jump): ", "ssh_port 70000"}},
		{"a wrong host key check", plan("{name: jump, host: 192.0.2.1, host_key_checking: maybe}", "", ""), []string{"bastions[0] (jump): ", `host_key_checking "maybe"`}},
		{"an unknown key", plan("{name: jump, host: 192.0.2.1, become: true}", "", ""), []string{`"become"`}},
		{"forward_port alone", plan(jump, "forward_port: 2201", ""), []string{"master[0] (10.1.0.11): ", "connection.forward_port", "bastion"}},
		{"forward_port with no bastion on purpose", plan(jump, `bastion: "", forward_port: 2201`, ""), []string{"connection.forward_port", "bastion"}},
		{"a wrong forward_port", plan(jump, "bastion: jump, forward_port: 65536", ""), []string{"connection.forward_port 65536"}},
		{"a negative forward_port", plan(jump, "bastion: jump, forward_port: -1", ""), []string{"connection.forward_port -1"}},
		{"the same port twice", plan(jump, "bastion: jump, forward_port: 2201", clients("bastion: jump, forward_port: 2201")),
			[]string{"client[0] (10.1.0.21): ", "2201", "jump", "master[0] (10.1.0.11)"}},
		{"the same port under two names", plan("{name: a, host: b.example.com}, {name: b, host: B.example.com}", "bastion: a, forward_port: 2201", clients("bastion: b, forward_port: 2201")),
			[]string{"client[0] (10.1.0.21): ", "2201", "master[0] (10.1.0.11)"}},
		// A port that is the SSH port of a machine leads to that machine.
		{"the port of a direct node", direct("host: 192.0.2.1, connection: {ssh_port: 2201}", "{name: nat, host: 192.0.2.1}", "bastion: nat, forward_port: 2201"),
			[]string{"client[0] (10.1.0.21): ", "192.0.2.1:2201", "master[0] (192.0.2.1)", "connection.forward_port"}},
		{"a direct node at the port of another", plan("{name: nat, host: 2001:DB8::1}", "bastion: nat, forward_port: 22", "  clients: [{host: 2001:db8::1}]\n"),
			[]string{"client[0] (2001:db8::1): ", "[2001:db8::1]:22", "master[0] (10.1.0.11)", "connection.forward_port"}},
		{"the port of the bastion itself", plan(jump, "bastion: jump, forward_port: 22", ""),
			[]string{"master[0] (10.1.0.11): ", "192.0.2.1:22", "SSH port of the bastion jump", "connection.forward_port"}},
		{"the port of the bastion under another name", plan("{name: door, host: 192.0.2.1}, "+jump, "bastion: door, forward_port: 22", ""),
			[]string{"master[0] (10.1.0.11): ", "SSH port of the bastion jump"}},
		{"another port of the bastion, given without a user", plan("{name: door, host: 192.0.2.1, ssh_port: 2222}", "bastion: door, forward_port: 2222", ""),
			[]string{"SSH port of the bastion door"}},
		{"a leaving node, the port of a direct node", direct("host: 192.0.2.1", "{name: nat, host: 192.0.2.1}", "bastion: \"\"") + leaving("connection: {bastion: nat, forward_port: 22}"),
			[]string{"decommission[0] (w9): ", "192.0.2.1:22", "master[0] (192.0.2.1)"}},
		{"a bastion that is a node of the plan", direct("host: 192.0.2.1", jump, "bastion: jump"), nil},
		{"a bastion that is a node of the plan, with ports", direct("host: 192.0.2.1", jump, "bastion: jump, forward_port: 2201"), nil},
		{"a door with port 22 for a node", plan("{name: door, host: 192.0.2.1}", "bastion: door, forward_port: 22", ""), nil},
		{"a local node at the host of a bastion", direct("host: 192.0.2.1, connection: {mode: local}", "{name: door, host: 192.0.2.1}", "bastion: door, forward_port: 22"), nil},
		{"a node in a tunnel has its port in another network", direct("host: 192.0.2.1, connection: {bastion: jump}", "{name: jump, host: 192.0.2.9, ssh_user: u, ssh_password: s3cret}, {name: door, host: 192.0.2.1}", "bastion: door, forward_port: 22"), nil},
		{"a leaving node, its port is not known yet", plan("{name: door, host: 192.0.2.1}", "bastion: door, forward_port: 22", leaving("host: 192.0.2.1")), nil},

		{"a local node", plan(jump, "mode: local, bastion: jump", ""), []string{"master[0] (10.1.0.11): ", "connection.bastion", "mode local"}},
		{"a login without a user", plan("{name: jump, host: 192.0.2.1, ssh_password: s3cret}", "bastion: jump", ""), []string{"master[0] (10.1.0.11): ", "bastion jump", "ssh_user"}},
		{"a login without credentials", plan("{name: jump, host: 192.0.2.1, ssh_user: u}", "bastion: jump", ""), []string{"bastion jump", "ssh_key_path", "ssh_password"}},
		{"a login of one node of two", plan("{name: jump, host: 192.0.2.1}", "bastion: jump, forward_port: 2201", clients("bastion: jump")), []string{"client[0] (10.1.0.21): ", "bastion jump"}},

		// A decommission entry may be a part: the rest comes from the
		// installed node, and the engine checks the whole.
		{"a leaving node, only the port", plan(jump, "", leaving("connection: {forward_port: 2201}")), nil},
		{"a leaving node, only the bastion", plan("{name: jump, host: 192.0.2.1}", "", leaving("connection: {bastion: jump}")), nil},
		{"a leaving node, an unknown name", plan(jump, "", leaving("connection: {bastion: jmp}")), []string{"decommission[0] (w9): ", `"jmp"`}},
		{"a leaving node, a port and no bastion on purpose", plan(jump, "", leaving(`connection: {bastion: "", forward_port: 2201}`)), []string{"decommission[0] (w9): ", "connection.forward_port"}},
		{"a leaving node, a wrong port", plan(jump, "", leaving("connection: {forward_port: 65536}")), []string{"decommission[0] (w9): ", "65536"}},
		{"a leaving node, the port of another", plan(jump, "bastion: jump, forward_port: 2201", leaving("connection: {bastion: jump, forward_port: 2201}")),
			[]string{"decommission[0] (w9): ", "2201", "master[0] (10.1.0.11)"}},
		{"a node that is gone, the port of its successor", plan(jump, "bastion: jump, forward_port: 2201", leaving("unreachable: true, connection: {bastion: jump, forward_port: 2201}")), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.plan), FormatYAML, "")
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q has no %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the error has the password: %v", err)
			}
		})
	}
}

// ValidateBastionOf checks the way to a node without the node: a
// decommission entry is completed by the engine.
func TestDeploymentPlan_ValidateBastionOf(t *testing.T) {
	p, err := Parse([]byte(bastionYAML), FormatYAML, "")
	if err != nil {
		t.Fatal(err)
	}
	name := func(s string) *string { return &s }
	for _, c := range []ConnectionConfig{{}, {Bastion: name("us-east")}, {Bastion: name(""), Mode: "local"}, {Bastion: name("eu"), ForwardPort: 1}} {
		if err := p.ValidateBastionOf(&c); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	for _, c := range []ConnectionConfig{{Bastion: name("gone")}, {ForwardPort: 1}, {Bastion: name("eu"), Mode: "local"}} {
		if err := p.ValidateBastionOf(&c); err == nil {
			t.Errorf("%+v: no error", c)
		}
	}
}

// The bastions of a directory are in the defaults of all regions, in those of
// the region, or in any of its files.
func TestInventoryDir_Bastions(t *testing.T) {
	const region = "inventory/us-east/"
	p := mustLoadDir(t, map[string]string{
		"inventory/defaults.hcl": "bastions \"common\" {\n  host             = \"192.0.2.1\"\n  ssh_user         = \"jump\"\n  ssh_key_path     = \"keys/jump\"\n  known_hosts_file = \"known_hosts\"\n}\n",
		region + "defaults.hcl": "bastions \"us-east\" {\n  host         = \"192.0.2.2\"\n  ssh_user     = \"jump\"\n  ssh_key_path = \"../region-key\"\n}\n" +
			"node {\n  connection {\n    bastion = \"us-east\"\n  }\n}\n",
		region + "a.hcl": serverFile,
		region + "b.yaml": "bastions: [{name: file, host: 192.0.2.3, ssh_user: jump, ssh_key_path: ~/.ssh/jump}]\n" +
			"clients:\n  - {host: 10.0.0.2, connection: {bastion: \"\"}}\n  - {host: 10.0.0.3, connection: {bastion: file, forward_port: 2203}}\n",
	})
	want := []BastionConfig{
		{Name: "common", Host: "192.0.2.1", SSHPort: 22, SSHUser: "jump", SSHKeyPath: "../inventory/keys/jump", KnownHostsFile: "../inventory/known_hosts",
			HostKeyChecking: HostKeyTOFU, Source: "../inventory/defaults.hcl: bastions[0]"},
		{Name: "us-east", Host: "192.0.2.2", SSHPort: 22, SSHUser: "jump", SSHKeyPath: "../inventory/region-key",
			HostKeyChecking: HostKeyTOFU, Source: "../inventory/us-east/defaults.hcl: bastions[0]"},
		{Name: "file", Host: "192.0.2.3", SSHPort: 22, SSHUser: "jump", SSHKeyPath: "~/.ssh/jump",
			HostKeyChecking: HostKeyTOFU, Source: "../inventory/us-east/b.yaml: bastions[0]"},
	}
	if !reflect.DeepEqual(p.Inventory.Bastions, want) {
		t.Errorf("got  %+v\nwant %+v", p.Inventory.Bastions, want)
	}
	through := func(n NodeConfig) string {
		b, err := p.BastionOf(&n.Connection)
		if err != nil {
			t.Fatal(err)
		}
		if b == nil {
			return ""
		}
		return b.Name
	}
	clients := p.Inventory.Clients
	if got := []string{through(p.Inventory.Masters[0]), through(clients[0]), through(clients[1])}; !reflect.DeepEqual(got, []string{"us-east", "", "file"}) {
		t.Errorf("the nodes go through %q", got)
	}

	// The save leaves the bastions in their files; one that a program added
	// has none.
	saved := filepath.Join(p.BaseDir(), "saved.yaml")
	if err := p.SaveToFile(saved); err != nil {
		t.Fatal(err)
	}
	again, err := LoadFromFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.Inventory, p.Inventory) {
		t.Errorf("after a save\ngot  %+v\nwant %+v", again.Inventory, p.Inventory)
	}
	p.Inventory.Bastions = append(p.Inventory.Bastions, BastionConfig{Name: "added", Host: "192.0.2.4"})
	if err := p.SaveToFile(saved); err == nil || !strings.Contains(err.Error(), "added") {
		t.Errorf("the added bastion: %v", err)
	}
}

// One login key for all machines is written once, in the defaults of the
// nodes. A password is not taken from there: it would go to a machine that
// it was not written for.
func TestInventoryDir_BastionTakesTheKeyOfTheNodes(t *testing.T) {
	load := func(t *testing.T, common, region, bastion string) (*DeploymentPlan, error) {
		t.Helper()
		return loadDir(t, map[string]string{
			"inventory/defaults.yaml":         "node: {connection: {" + common + "}}\n",
			"inventory/us-east/defaults.yaml": "node: {connection: {bastion: jump, ssh_user: deploy, " + region + "}}\n",
			"inventory/us-east/a.yaml":        "bastions: [{name: jump, host: 192.0.2.1, ssh_user: u" + bastion + "}]\nmasters: [{host: 10.0.0.1}]\n",
		})
	}
	tests := []struct {
		name, common, region, bastion string
		want                          BastionConfig
	}{
		{"the key of all regions", "ssh_key_path: keys/all, ssh_key_passphrase: p1", "become: true", "", BastionConfig{SSHKeyPath: "../inventory/keys/all", SSHKeyPassphrase: "p1"}},
		{"the key of the region", "ssh_key_path: keys/all", "ssh_key_path: keys/region", "", BastionConfig{SSHKeyPath: "../inventory/us-east/keys/region"}},
		{"a key in the file", "ssh_private_key: \"!enc:v1:aes-gcm:b3du\"", "become: true", "", BastionConfig{SSHPrivateKey: "!enc:v1:aes-gcm:b3du"}},
		{"a key of its own", "ssh_key_path: keys/all, ssh_key_passphrase: p1", "become: true", ", ssh_key_path: jump", BastionConfig{SSHKeyPath: "../inventory/us-east/jump"}},
		{"a password of its own", "ssh_key_path: keys/all, ssh_key_passphrase: p1", "become: true", ", ssh_password: x", BastionConfig{SSHPassword: "x"}},
		// The login of the nodes comes as a whole, or not at all.
		{"the agent of the nodes", "ssh_agent: true", "become: true", "", BastionConfig{SSHAgent: true}},
		{"the agent, its key and a certificate", "ssh_agent: true, ssh_key_path: all.pub, ssh_certificate_path: cert", "become: true", "",
			BastionConfig{SSHAgent: true, SSHKeyPath: "../inventory/all.pub", SSHCertificatePath: "../inventory/cert"}},
		{"the agent, and no password of the nodes", "ssh_agent: true, ssh_password: s3cret", "become: true", "", BastionConfig{SSHAgent: true}},
		{"a key of its own, the nodes have the agent", "ssh_agent: true, ssh_certificate_path: cert", "become: true", ", ssh_key_path: jump", BastionConfig{SSHKeyPath: "../inventory/us-east/jump"}},
		{"the agent of its own", "ssh_key_path: keys/all, ssh_key_passphrase: p1, ssh_certificate_path: cert", "become: true", ", ssh_agent: true", BastionConfig{SSHAgent: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := load(t, tt.common, tt.region, tt.bastion)
			if err != nil {
				t.Fatal(err)
			}
			b := p.Inventory.Bastions[0]
			got := BastionConfig{SSHKeyPath: b.SSHKeyPath, SSHPrivateKey: b.SSHPrivateKey, SSHKeyPassphrase: b.SSHKeyPassphrase, SSHPassword: b.SSHPassword,
				SSHAgent: b.SSHAgent, SSHCertificatePath: b.SSHCertificatePath}
			if got != tt.want || b.SSHUser != "u" {
				t.Errorf("got  %+v\nwant %+v", b, tt.want)
			}
		})
	}
	t.Run("only a certificate of its own", func(t *testing.T) {
		if _, err := load(t, "ssh_key_path: keys/all", "become: true", ", ssh_certificate_path: cert"); err == nil || !strings.Contains(err.Error(), "ssh_certificate_path needs the key") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("the password of the nodes", func(t *testing.T) {
		if _, err := load(t, "ssh_password: s3cret", "become: true", ""); err == nil || !strings.Contains(err.Error(), "bastion jump") || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("got %v", err)
		}
	})
}

// Without the line of a private key, YAML reads the key as a part of the text
// before it, such as the name. No other error about the bastion shows it.
func TestBastions_NameWithAKeyInIt(t *testing.T) {
	_, err := Parse([]byte("inventory:\n  masters: [{host: 10.0.0.1}]\n  bastions:\n    - host: 192.0.2.1\n      ssh_port: 70000\n"+
		"      name: eu\n        -----BEGIN KEY-----\n        Zq7\n"), FormatYAML, "")
	if err == nil || !strings.Contains(err.Error(), "bastions[0]: ssh_port 70000") || strings.Contains(err.Error(), "Zq7") {
		t.Errorf("the error is %v", err)
	}
}
