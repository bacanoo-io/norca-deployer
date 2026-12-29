// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// noAgent is a machine without an SSH agent.
func noAgent(t *testing.T) {
	t.Helper()
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none"))
}

// useAgent starts an agent with the keys, and it is the one of this machine for the test.
func useAgent(t *testing.T, privateKeys ...string) *sshtest.Agent {
	t.Helper()
	a := sshtest.StartAgent(t, privateKeys...)
	t.Setenv("SSH_AUTH_SOCK", a.Addr)
	return a
}

// writeBeside writes a file into the directory of the plan.
func writeBeside(t *testing.T, plan *config.DeploymentPlan, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(plan.BaseDir(), name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// commands are what connects the nodes of a cluster. Each one makes its own runner, with the
// limit if there is one, which the check of the daemon does not have.
func (c *readCluster) commands(t *testing.T, connect func(host string), limit ...string) map[string]func() ([]string, error) {
	t.Helper()
	runner := func() *Runner {
		r := c.runner()
		if len(limit) > 0 {
			r.Selection, r.AcceptRelease = selected(t, c.plan, limit...), true
		}
		inner := r.connect
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
			connect(n.Host)
			return inner(n)
		}
		return r
	}
	return map[string]func() ([]string, error){
		"apply": func() (warnings []string, err error) {
			out := captureStdout(t, func() { err = runner().Apply(t.Context()) })
			for line := range strings.Lines(out) {
				if w, ok := strings.CutPrefix(strings.TrimSpace(line), "[WARN] "); ok {
					warnings = append(warnings, w)
				}
			}
			return warnings, err
		},
		"plan": func() ([]string, error) {
			for _, h := range c.hosts {
				h.writes = 0 // a status before it wrote the files of its calls to the cluster
			}
			r := runner()
			_, err := c.previewWith(t, r)
			return r.Notes().Warnings, err
		},
		"status": func() ([]string, error) {
			before := dirTree(t, c.plan.BaseDir())
			res, err := runner().Status(t.Context(), "")
			sameTree(t, before, dirTree(t, c.plan.BaseDir()))
			if res == nil {
				return nil, err
			}
			return res.Warnings, err
		},
		"check of the daemon": func() ([]string, error) {
			res, err := c.checker(connect).Check(t.Context())
			return res.Notes.Warnings, err
		},
	}
}

// A login that cannot work ends an apply and a plan before the first connection, to a node and
// to a bastion. A status and a check of the daemon say it at each node that has it, which they
// do not connect, and read the others.
func TestCheckLogins_BeforeTheFirstConnection(t *testing.T) {
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	public := sshtest.PublicKeyOf(t, key)
	ended := time.Now().Add(-time.Minute)
	bastion := sshtest.Start(t, sshtest.Options{})
	throughBastion := func(b config.BastionConfig, clients ...int) func(*config.DeploymentPlan) {
		b.Name, b.Host, b.SSHPort, b.SSHUser = "edge", bastion.Host, bastion.Port, "jump"
		return func(p *config.DeploymentPlan) {
			p.Inventory.Bastions = []config.BastionConfig{b}
			for _, i := range clients {
				p.Inventory.Clients[i].Connection.Bastion = new("edge")
			}
		}
	}
	leaving := func(p *config.DeploymentPlan) {
		p.Inventory.Clients = p.Inventory.Clients[:1]
		p.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2"}}
	}
	const (
		endedText = "ssh_certificate_path (BASE/ended-cert.pub): it ended at END"
		noAgentAt = "no SSH agent at SSH_AUTH_SOCK ("
		atBastion = "bastion edge (ADDR): "
	)
	for _, tt := range []struct {
		name   string
		change func(*config.DeploymentPlan)
		stored func(*config.ConnectionConfig) // of c2 in the list of installed nodes
		want   string                         // the error of an apply and a plan
		faults map[string]string              // the reasons of the nodes in the others
	}{
		{"a certificate that ended", func(p *config.DeploymentPlan) {
			p.Inventory.Clients[0].Connection.SSHKeyPath, p.Inventory.Clients[0].Connection.SSHCertificatePath = "key", "ended-cert.pub"
		}, nil, "node c1: " + endedText, map[string]string{"c1": endedText}},
		{"no agent", func(p *config.DeploymentPlan) { p.Inventory.Masters[0].Connection.SSHAgent = true }, nil,
			"node s1: " + noAgentAt, map[string]string{"s1": noAgentAt}},
		{"two nodes, each with a reason of its own", func(p *config.DeploymentPlan) {
			p.Inventory.Clients[0].Connection.SSHAgent = true
			p.Inventory.Clients[1].Connection.SSHKeyPath, p.Inventory.Clients[1].Connection.SSHCertificatePath = "key", "ended-cert.pub"
		}, nil, "node c1: " + noAgentAt, map[string]string{"c1": noAgentAt, "c2": endedText}},
		{"every node", func(p *config.DeploymentPlan) {
			for _, n := range []*config.NodeConfig{&p.Inventory.Masters[0], &p.Inventory.Clients[0], &p.Inventory.Clients[1]} {
				n.Connection.SSHAgent = true
			}
		}, nil, "node s1: " + noAgentAt, map[string]string{"s1": noAgentAt, "c1": noAgentAt, "c2": noAgentAt}},
		{"a bastion with a certificate that ended", throughBastion(config.BastionConfig{SSHKeyPath: "key", SSHCertificatePath: "ended-cert.pub"}, 1), nil,
			"bastion edge: " + endedText, map[string]string{"c2": atBastion + endedText}},
		{"a bastion without an agent, before two nodes", throughBastion(config.BastionConfig{SSHAgent: true}, 0, 1), nil,
			"bastion edge: " + noAgentAt, map[string]string{"c1": atBastion + noAgentAt, "c2": atBastion + noAgentAt}},
		{"a bastion that also forwards a port to a node", func(p *config.DeploymentPlan) {
			throughBastion(config.BastionConfig{SSHAgent: true}, 0, 1)(p)
			p.Inventory.Clients[1].Connection.ForwardPort = 2201
		}, nil, "bastion edge: " + noAgentAt, map[string]string{"c1": atBastion + noAgentAt}},
		{"a bastion and a node behind it", func(p *config.DeploymentPlan) {
			throughBastion(config.BastionConfig{SSHKeyPath: "key", SSHCertificatePath: "ended-cert.pub"}, 0, 1)(p)
			p.Inventory.Clients[1].Connection.SSHAgent = true
		}, nil, "bastion edge: " + endedText, map[string]string{"c1": atBastion + endedText, "c2": atBastion + endedText}},
		{"a node that leaves", leaving, func(c *config.ConnectionConfig) { c.SSHAgent = true },
			"node c2: " + noAgentAt, map[string]string{"c2": noAgentAt}},
		{"a node that leaves, behind a bastion", func(p *config.DeploymentPlan) {
			throughBastion(config.BastionConfig{SSHAgent: true})(p)
			leaving(p)
		}, func(c *config.ConnectionConfig) { c.Bastion = new("edge") },
			"bastion edge: " + noAgentAt, map[string]string{"c2": atBastion + noAgentAt}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noAgent(t)
			c, _ := newStatusCluster(t, twoClientsPlan)
			writeBeside(t, c.plan, "key", key)
			writeBeside(t, c.plan, "ended-cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "root", sshtest.ValidFor(ended.Add(-time.Hour), ended))))
			for i := range c.plan.Inventory.Clients {
				c.plan.Inventory.Clients[i].Connection.SSHUser = "root"
			}
			tt.change(c.plan)
			if tt.stored != nil {
				changeInstalled(t, c.plan, "c2", tt.stored)
			}
			text := strings.NewReplacer("BASE/", c.plan.BaseDir()+string(filepath.Separator), "END", ended.UTC().Format(time.RFC3339),
				"ADDR", net.JoinHostPort(bastion.Host, strconv.Itoa(bastion.Port)))
			commands := c.commands(t, func(host string) { t.Errorf("connected %s", host) })
			for _, name := range []string{"apply", "plan"} {
				_, err := commands[name]()
				want := text.Replace(tt.want)
				if name == "apply" {
					want = "SSH login (nothing was changed): " + want
				}
				if err == nil || !strings.HasPrefix(err.Error(), want) {
					t.Errorf("%s: %v, want %q", name, err, want)
				}
			}

			for _, command := range []string{"check of the daemon", "status"} {
				reasons, connected := c.notReached(t, command)
				for name, host := range map[string]string{"s1": "10.0.0.1", "c1": "10.0.0.2", "c2": "10.0.0.3"} {
					want, fault := tt.faults[name]
					isRead := !fault
					if name == "c2" && len(c.plan.Inventory.Decommission) > 0 { // neither command reads it
						fault, isRead = command == "status", false
					}
					want = text.Replace(want)
					if got, ok := reasons[name]; ok != fault || fault && (!strings.HasPrefix(got, want) || strings.Count(got, want) != 1) {
						t.Errorf("%s: %s: %q, want %t %q", command, name, got, fault, want)
					}
					if slices.Contains(connected, host) != isRead {
						t.Errorf("%s: connected %q, want %s: %t", command, connected, name, isRead)
					}
				}
			}
			if n := bastion.Accepted.Load(); n != 0 {
				t.Errorf("%d connections to the bastion", n)
			}
		})
	}
}

// notReached are the nodes that a status or a check of the daemon does not reach, or cannot
// decommission, each with the reason, and the hosts that it connects.
func (c *readCluster) notReached(t *testing.T, command string) (reasons map[string]string, connected []string) {
	t.Helper()
	var mu sync.Mutex
	record := func(host string) {
		mu.Lock()
		defer mu.Unlock()
		connected = append(connected, host)
	}
	reasons = map[string]string{}
	const prefix = "not reached: connection error: "
	if command != "status" {
		for _, n := range c.check(t, c.checker(record)).Nodes {
			why, ok := strings.CutPrefix(n.Error, prefix)
			if ok != n.NotReached || !ok && n.Error != "" {
				t.Errorf("%s: %+v", command, n)
			}
			if ok {
				reasons[n.Key] = why
			}
		}
		return reasons, connected
	}
	r := c.runner()
	inner := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) { record(n.Host); return inner(n) }
	for _, l := range c.status(t, r).Nodes {
		why, ok := strings.CutPrefix(l.Detail, prefix)
		if !ok {
			why, ok = strings.CutPrefix(l.Detail, "not read: the next apply cannot decommission it, as its SSH login cannot work: ")
		}
		if ok != (l.Level == LevelError) || ok && l.Reached != nil && *l.Reached {
			t.Errorf("%s: %+v", command, l)
		}
		if ok {
			reasons[l.Name] = why
		}
	}
	return reasons, connected
}

// For the rest of a status a server with a login that cannot work is one that is not reached:
// the others are asked, and without one nobody knows the cluster.
func TestStatus_ServerWithoutALogin(t *testing.T) {
	noAgent(t)
	c, f := newStatusCluster(t, threeServers)
	for count := range 4 {
		reports := map[bool]*StatusReport{}
		for _, login := range []bool{false, true} {
			r := c.runner()
			inner := r.connect
			r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
				for i := range count {
					if n.Host != c.plan.Inventory.Masters[i].Host {
						continue
					}
					if login {
						t.Errorf("connected %s", n.Host)
					}
					return nil, errors.New("no route")
				}
				return inner(n)
			}
			for i := range count {
				c.plan.Inventory.Masters[i].Connection.SSHAgent = login
			}
			f.calls = nil
			reports[login] = c.status(t, r)
			for _, call := range f.calls {
				for i := range count {
					if strings.HasPrefix(call, c.plan.Inventory.Masters[i].Host+" ") {
						t.Errorf("%d servers: asked %s", count, call)
					}
				}
			}
		}
		away, noLogin := reports[false], reports[true]
		if away.Level != noLogin.Level || (count > 0) != (noLogin.Level == LevelError) {
			t.Errorf("%d servers: level %s, and %s when they are away", count, noLogin.Level, away.Level)
		}
		for i, section := range noLogin.sections() {
			want, got := linesOf(*away.sections()[i]), linesOf(*section)
			for j, l := range got {
				got[j], _, _ = strings.Cut(l, "connection error: ")
			}
			for j, l := range want {
				want[j], _, _ = strings.Cut(l, "connection error: ")
			}
			if !slices.Equal(got, want) {
				t.Errorf("%d servers, section %d:\ngot  %q\nwant %q", count, i, got, want)
			}
		}
	}
}

// A login that a command does not use does not stop it.
func TestCheckLogins_LoginsThatAreNotUsed(t *testing.T) {
	leaves := func(unreachable bool) func(*testing.T, *config.DeploymentPlan) {
		return func(t *testing.T, p *config.DeploymentPlan) {
			changeInstalled(t, p, "c2", func(c *config.ConnectionConfig) { c.SSHAgent = true })
			p.Inventory.Clients = p.Inventory.Clients[:1]
			p.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2", Unreachable: unreachable}}
		}
	}
	for _, tt := range []struct {
		name     string
		change   func(*testing.T, *config.DeploymentPlan)
		commands []string
	}{
		{"a machine that is gone", leaves(true), []string{"plan", "status"}},
		{"a node that leaves, which the daemon does not read", leaves(false), []string{"check of the daemon"}},
		{"this machine", func(_ *testing.T, p *config.DeploymentPlan) {
			p.Inventory.Clients[1].Connection = config.ConnectionConfig{Mode: "Local", SSHAgent: true}
		}, []string{"plan", "check of the daemon", "status"}},
		{"a bastion that only forwards a port", func(_ *testing.T, p *config.DeploymentPlan) {
			p.Inventory.Bastions = []config.BastionConfig{{Name: "edge", Host: "10.0.0.9", SSHUser: "jump", SSHAgent: true}}
			p.Inventory.Clients[1].Connection.Bastion, p.Inventory.Clients[1].Connection.ForwardPort = new("edge"), 2201
		}, []string{"plan", "check of the daemon", "status"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noAgent(t)
			c, _ := newStatusCluster(t, twoClientsPlan)
			tt.change(t, c.plan)
			for _, name := range tt.commands {
				if name == "plan" {
					if _, err := c.commands(t, func(string) {})[name](); err != nil {
						t.Errorf("%s: %v", name, err)
					}
				} else if reasons, _ := c.notReached(t, name); len(reasons) > 0 {
					t.Errorf("%s: %q", name, reasons)
				}
			}
		})
	}
}

// changeInstalled changes the connection of a node in the list of the installed nodes.
func changeInstalled(t *testing.T, plan *config.DeploymentPlan, name string, change func(*config.ConnectionConfig)) {
	t.Helper()
	store, err := state.Open(plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := store.LoadInstalled(plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	change(&inst.Nodes[name].Node.Connection)
	if err := store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
}

// A plan with the logins of before has the result of before: a key that is not there is the
// error of its node, and the other nodes are read.
func TestCheckLogins_KeyFileAlone(t *testing.T) {
	noAgent(t)
	for _, name := range []string{"apply", "plan", "check of the daemon", "status"} {
		t.Run(name, func(t *testing.T) {
			c := appliedCluster(t, twoClientsPlan)
			c.plan.Inventory.Clients[0].Connection.SSHUser, c.plan.Inventory.Clients[0].Connection.SSHKeyPath = "root", "none"
			var mu sync.Mutex
			var connected []string
			_, err := c.commands(t, func(host string) {
				mu.Lock()
				defer mu.Unlock()
				connected = append(connected, host)
			})[name]()
			if err != nil {
				t.Error(err)
			}
			slices.Sort(connected)
			if got := slices.Compact(connected); !slices.Equal(got, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}) {
				t.Errorf("connected %q", got)
			}
		})
	}
}

// A run asks the agent once, however many logins there are. What it says of a certificate is one
// line for all nodes that have it: the machines may map another name to the user.
func TestCheckLogins_AgentAndCertificateOnce(t *testing.T) {
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	agent := useAgent(t, key)
	c, _ := newStatusCluster(t, twoClientsPlan)
	writeBeside(t, c.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "ops-team")))
	i := 0
	for _, nodes := range [][]config.NodeConfig{c.plan.Inventory.Masters, c.plan.Inventory.Clients} {
		for j := range nodes {
			i++ // each node has a login of its own
			nodes[j].Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "deploy", SSHAgent: true, SSHCertificatePath: "cert.pub", BecomePassword: fmt.Sprint("secret-", i)}
		}
	}
	commands := c.commands(t, func(string) {})
	for _, name := range []string{"plan", "status", "check of the daemon", "apply"} {
		before := agent.Accepted.Load()
		warnings, err := commands[name]()
		if err != nil && name != "apply" { // the servers of this test take no change
			t.Errorf("%s: %v", name, err)
		}
		warnings = slices.DeleteFunc(warnings, func(w string) bool { return !strings.Contains(w, "ssh_certificate_path") })
		if len(warnings) != 1 || !strings.HasPrefix(warnings[0], "node s1: ssh_certificate_path (") || !strings.Contains(warnings[0], `it is for "ops-team", and not the ssh_user "deploy"`) {
			t.Errorf("%s: warnings %q", name, warnings)
		}
		if n := agent.Accepted.Load() - before; n != 1 {
			t.Errorf("%s asked the agent %d times", name, n)
		}
	}
}

// A login is checked for each node where a part of it differs, and with the secrets that the
// plan has.
func TestCheckLogins_EachPartOfALogin(t *testing.T) {
	ca, key, other := sshtest.NewKey(t), sshtest.NewPrivateKey(t), sshtest.NewPrivateKey(t)
	public := sshtest.PublicKeyOf(t, key)
	vault := testVault(t)
	hide := func(text string) string {
		t.Helper()
		hidden, err := vault.Encrypt(text)
		if err != nil {
			t.Fatal(err)
		}
		return hidden
	}
	raw, err := ssh.ParseRawPrivateKey([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(raw, "", []byte("the-passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	ended := time.Now().Add(-time.Minute)
	good := config.ConnectionConfig{SSHUser: "deploy", SSHKeyPath: "key", SSHCertificatePath: "good"}
	locked := config.ConnectionConfig{SSHUser: "deploy", SSHKeyPath: "locked", SSHKeyPassphrase: hide("the-passphrase"), SSHCertificatePath: "good"}
	inPlan := config.ConnectionConfig{SSHUser: "deploy", SSHPrivateKey: hide(key), SSHCertificatePath: "good"}
	emptyAgent := config.ConnectionConfig{SSHUser: "deploy", SSHAgent: true, SSHPassword: "x"}
	for _, tt := range []struct {
		name   string
		first  config.ConnectionConfig
		change func(*config.ConnectionConfig) // of the second node; nil for one alone
		want   string                         // of the error of the second node
	}{
		{"an encrypted passphrase", locked, nil, ""},
		{"an encrypted key", inPlan, nil, ""},
		{"the certificate", good, func(c *config.ConnectionConfig) { c.SSHCertificatePath = "ended" }, "ssh_certificate_path ("},
		{"the agent", good, func(c *config.ConnectionConfig) { c.SSHAgent = true }, "no SSH agent"},
		{"the key file", good, func(c *config.ConnectionConfig) { c.SSHKeyPath = "other" }, "ssh_certificate_path ("},
		{"the key", inPlan, func(c *config.ConnectionConfig) { c.SSHPrivateKey = hide(other) }, "ssh_certificate_path ("},
		{"the passphrase", locked, func(c *config.ConnectionConfig) { c.SSHKeyPassphrase = "wrong" }, "failed to parse private key ("},
		{"the password", emptyAgent, func(c *config.ConnectionConfig) { c.SSHPassword = "" }, "the SSH agent has no key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noAgent(t)
			if tt.first.SSHAgent {
				useAgent(t)
			}
			c := newReadCluster(t, twoClientsPlan)
			for name, text := range map[string]string{
				"key": key, "other": other, "locked": string(pem.EncodeToMemory(block)),
				"good":  sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy")),
				"ended": sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "deploy", sshtest.ValidFor(ended.Add(-time.Hour), ended))),
			} {
				writeBeside(t, c.plan, name, text)
			}
			r := NewRunner(c.plan, vault)
			c.plan.Inventory.Clients[0].Connection = tt.first
			c.plan.Inventory.Clients[1].Connection = config.ConnectionConfig{Mode: "local"}
			if warnings, err := r.checkLogins(t.Context()); err != nil || len(warnings) > 0 {
				t.Fatalf("one node: %q, %v", warnings, err)
			}
			if tt.change == nil {
				return
			}
			second := tt.first
			tt.change(&second)
			c.plan.Inventory.Clients[1].Connection = second
			if _, err := r.checkLogins(t.Context()); err == nil || !strings.HasPrefix(err.Error(), "node c2: "+tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}

			// The user makes no login a fault, but a certificate for another one gives a warning.
			second = tt.first
			second.SSHUser = "admin"
			c.plan.Inventory.Clients[1].Connection = second
			warnings, err := r.checkLogins(t.Context())
			if err != nil || (second.SSHCertificatePath == "") != (len(warnings) == 0) || len(warnings) > 0 && !strings.HasPrefix(warnings[0], "node c2: ssh_certificate_path (") {
				t.Errorf("another user: %q, %v", warnings, err)
			}
		})
	}
}

// Every warning is kept, and a bastion wants more of a certificate than a node.
func TestCheckLogins_BastionCertificate(t *testing.T) {
	noAgent(t)
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	c := newReadCluster(t, twoClientsPlan)
	writeBeside(t, c.plan, "key", key)
	writeBeside(t, c.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "ops-team",
		func(c *ssh.Certificate) { delete(c.Extensions, "permit-port-forwarding") })))
	login := config.ConnectionConfig{SSHUser: "deploy", SSHKeyPath: "key", SSHCertificatePath: "cert.pub"}
	c.plan.Inventory.Bastions = []config.BastionConfig{{Name: "edge", Host: "10.0.0.9", SSHUser: "deploy", SSHKeyPath: "key", SSHCertificatePath: "cert.pub"}}
	for i := range c.plan.Inventory.Clients {
		c.plan.Inventory.Clients[i].Connection = login
		c.plan.Inventory.Clients[i].Connection.Bastion = new("edge")
	}
	warnings, err := c.runner().checkLogins(t.Context())
	at := "ssh_certificate_path (" + filepath.Join(c.plan.BaseDir(), "cert.pub") + "): "
	if err != nil || len(warnings) != 2 || !strings.HasPrefix(warnings[0], "node c1: "+at+`it is for "ops-team"`) || !strings.HasPrefix(warnings[1], "bastion edge: "+at+"it has no extension permit-port-forwarding") {
		t.Errorf("got %q, %v", warnings, err)
	}
}

// An agent that does not answer holds a command no longer than its limit.
func TestCheckLogins_AgentDoesNotAnswer(t *testing.T) {
	c, _ := newStatusCluster(t, twoClientsPlan)
	c.plan.Inventory.Clients[0].Connection.SSHAgent = true
	t.Setenv("SSH_AUTH_SOCK", sshtest.StartSilentAgent(t).Addr)
	setReadLimit(t, 2*time.Second)
	start := time.Now()
	_, err := c.commands(t, func(host string) { t.Errorf("connected %s", host) })["plan"]()
	if err == nil || !strings.HasPrefix(err.Error(), "node c1: the SSH agent did not answer") || time.Since(start) > 20*time.Second {
		t.Errorf("after %s: %v", time.Since(start), err)
	}

	// The time of a status that the agent took is no fault of another login.
	setStatusLimit(t, 2*time.Second)
	key := sshtest.NewPrivateKey(t)
	writeBeside(t, c.plan, "key", key)
	writeBeside(t, c.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, sshtest.NewKey(t), sshtest.PublicKeyOf(t, key), "root")))
	c.plan.Inventory.Clients[1].Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHKeyPath: "key", SSHCertificatePath: "cert.pub"}
	start = time.Now()
	for _, l := range c.status(t, c.runner()).Nodes {
		if strings.HasPrefix(l.Detail, "not reached: connection error: the SSH agent did not answer") != (l.Name == "c1") || (l.Name != "c1" && !*l.Reached) {
			t.Errorf("status: %+v", l)
		}
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("a status took %s", took)
	}
}

// A token that nobody touches is the reason why a status does not reach a node, and it says so
// within its limit. A node that is slow itself has the error that it had before.
func TestStatus_NobodyTouchesTheToken(t *testing.T) {
	key := sshtest.NewPrivateKey(t)
	useAgent(t, key).WaitForTouch(t)
	setStatusLimit(t, 2*time.Second)
	node := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	silent := sshtest.Start(t, sshtest.Options{Silent: true})
	c, _ := newStatusCluster(t, twoClientsPlan)
	for i, srv := range []*sshtest.Server{node, silent} {
		n := &c.plan.Inventory.Clients[i]
		n.Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHPort: srv.Port, SSHAgent: true, HostKeyChecking: config.HostKeyOff}
	}
	r := c.runner()
	inner := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if n.Host == "10.0.0.1" {
			return inner(n)
		}
		real := *n
		real.Host = node.Host // both servers are on this machine
		return r.createConnector(&real)
	}
	start := time.Now()
	report, err := r.Status(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("the status took %s", took)
	}
	for _, l := range report.Nodes {
		touch := strings.HasPrefix(l.Detail, "not reached: connection error: ") && strings.Contains(l.Detail, "the SSH agent did not answer within 2s (a key on a token waits for a touch)")
		if touch != (l.Name == "c1") || l.Name == "c2" && (*l.Reached || strings.Contains(l.Detail, "agent")) {
			t.Errorf("%+v", l)
		}
	}
}

// agentCluster is a status of a cluster with more clients, which all log in to one real SSH
// server with the key of the agent. What a status asks a client then has the answers of
// newStatusCluster.
func agentCluster(t *testing.T, key string, clients int) *Runner {
	t.Helper()
	node := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	c, _ := newStatusCluster(t, twoClientsPlan)
	for i := len(c.plan.Inventory.Clients); i < clients; i++ {
		c.addClient(fmt.Sprintf("10.0.1.%d", i), fmt.Sprintf("x%d", i))
	}
	for i := range c.plan.Inventory.Clients {
		c.plan.Inventory.Clients[i].Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHPort: node.Port, SSHAgent: true, HostKeyChecking: config.HostKeyOff}
	}
	r := c.runner()
	loginFirst(r, node)
	return r
}

// loginFirst lets a runner log in to a real SSH server for each node with ssh_agent, before it
// gets the connection of the test.
func loginFirst(r *Runner, node *sshtest.Server) {
	inner := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if n.Connection.SSHAgent {
			real := *n
			real.Host = node.Host
			conn, err := r.createConnector(&real)
			if err != nil {
				return nil, err
			}
			_ = conn.Close()
		}
		return inner(n)
	}
}

// The time that a status gives a node is not used up while the agent signs for other nodes.
func TestStatus_SlowCard(t *testing.T) {
	key := sshtest.NewPrivateKey(t)
	useAgent(t, key).OneByOne(200 * time.Millisecond)
	r := agentCluster(t, key, 16)
	setStatusLimit(t, 2*time.Second)
	report, err := r.Status(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range report.Nodes {
		if !*l.Reached {
			t.Errorf("%s: %s", l.Name, l.Detail)
		}
	}
	if len(report.Nodes) != 17 {
		t.Errorf("%d nodes", len(report.Nodes))
	}
}

// When the agent stands still, a status waits for one answer of it for each group of nodes that
// it reads together, and not for one for each node.
func TestStatus_AgentStandsStill(t *testing.T) {
	const limit = 2 * time.Second
	key := sshtest.NewPrivateKey(t)
	a := useAgent(t, key)
	a.OneByOne(0)
	a.WaitForTouch(t)
	r := agentCluster(t, key, 3*defaultReadAtOnce)
	setStatusLimit(t, limit)
	start := time.Now()
	report, err := r.Status(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	touch := 0
	for _, l := range report.Nodes {
		if l.Name == "s1" {
			continue
		}
		if *l.Reached || !strings.Contains(l.Detail, "the SSH agent did not answer within 2s") && !strings.Contains(l.Detail, "the SSH agent still had the questions of other logins") {
			t.Errorf("%+v", l)
		}
		if strings.Contains(l.Detail, "touch") {
			touch++
		}
	}
	if touch == 0 || touch > 6 {
		t.Errorf("%d nodes say that a touch is missing", touch)
	}
	if took > 12*limit {
		t.Errorf("it took %s for %d nodes", took, len(report.Nodes))
	}
}

// untilAsked is a context that ends when a run asked the agent once more.
func untilAsked(t *testing.T, a *sshtest.Agent) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	before := a.Accepted.Load()
	go func() {
		for a.Accepted.Load() == before && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	return ctx
}

// The end of the run while an agent is asked is no fault of a login.
func TestCheckLogins_Interrupted(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	changeInstalled(t, c.plan, "c2", func(c *config.ConnectionConfig) { c.SSHAgent = true })
	c.plan.Inventory.Clients = c.plan.Inventory.Clients[:1]
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2"}}
	c.plan.Inventory.Clients[0].Connection.SSHAgent = true
	a := sshtest.StartSilentAgent(t)
	t.Setenv("SSH_AUTH_SOCK", a.Addr)
	start := time.Now()
	res, err := c.runner().Status(untilAsked(t, a), "")
	if err == nil || !strings.HasPrefix(err.Error(), "interrupted: ") || res == nil {
		t.Fatalf("status: %v, %v", res, err)
	}
	want := []string{"unknown s1: interrupted", "unknown c1: interrupted", "unknown c2: not read: the next apply decommissions it"}
	if got := linesOf(res.Nodes); !slices.Equal(got, want) {
		t.Errorf("status: %q, want %q", got, want)
	}
	if _, err := c.checker(nil).Check(untilAsked(t, a)); err == nil || !strings.HasPrefix(err.Error(), "interrupted: ") {
		t.Errorf("check of the daemon: %v", err)
	}
	for name, run := range map[string]func(context.Context) error{
		"plan":  func(ctx context.Context) error { _, err := c.runner().Preview(ctx, ""); return err },
		"apply": func(ctx context.Context) error { return c.runner().Apply(ctx) },
	} {
		captureStdout(t, func() { err = run(untilAsked(t, a)) })
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if took := time.Since(start); took > 8*time.Second { // the limit of the agent is longer
		t.Errorf("the end of four runs took %s", took)
	}
}

func TestCheckLogins_CertificateEndsSoon(t *testing.T) {
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	end := time.Now().Add(5 * time.Minute)
	c, _ := newStatusCluster(t, twoClientsPlan)
	writeBeside(t, c.plan, "key", key)
	writeBeside(t, c.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "deploy", sshtest.ValidFor(time.Now().Add(-time.Hour), end))))
	c.plan.Inventory.Clients[0].Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "deploy", SSHKeyPath: "key", SSHCertificatePath: "cert.pub"}
	commands := c.commands(t, func(string) {})
	for _, name := range []string{"plan", "status", "check of the daemon", "apply"} {
		warnings, err := commands[name]()
		if err != nil && name != "apply" { // the servers of this test take no change
			t.Errorf("%s: %v", name, err)
		}
		if !slices.ContainsFunc(warnings, func(w string) bool {
			return strings.HasPrefix(w, "node c1: ssh_certificate_path (") && strings.Contains(w, "it ends at "+end.UTC().Format(time.RFC3339))
		}) {
			t.Errorf("%s: warnings %q", name, warnings)
		}
	}
}

// A certificate of a node that leaves is the matter of the commands that decommission it or say so.
// The check of the daemon does not connect this node, so it says nothing about its login.
func TestCheckLogins_CertificateOfALeavingNode(t *testing.T) {
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	c, _ := newStatusCluster(t, twoClientsPlan)
	writeBeside(t, c.plan, "key", key)
	writeBeside(t, c.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "deploy", sshtest.ValidFor(time.Now().Add(-time.Hour), time.Now().Add(5*time.Minute)))))
	changeInstalled(t, c.plan, "c2", func(c *config.ConnectionConfig) {
		*c = config.ConnectionConfig{Mode: "ssh", SSHUser: "deploy", SSHKeyPath: "key", SSHCertificatePath: "cert.pub"}
	})
	c.plan.Inventory.Clients = c.plan.Inventory.Clients[:1]
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2"}}
	commands := c.commands(t, func(string) {})
	for name, want := range map[string]bool{"plan": true, "status": true, "check of the daemon": false} {
		warnings, err := commands[name]()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "c2") && strings.Contains(w, "it ends at ") }); got != want {
			t.Errorf("%s: warnings %q", name, warnings)
		}
	}
}

// The daemon starts with a login that can work again later, and warns: a certificate that ended,
// and an agent that is away or lacks the key. What only a change of the plan or of a file
// repairs still stops it.
func TestNodeChecker_ReadyAgentAndCertificate(t *testing.T) {
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	public, ended := sshtest.PublicKeyOf(t, key), time.Now().Add(-time.Minute)
	password := config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHPassword: "x"}
	agentLogin := config.ConnectionConfig{SSHUser: "root", SSHAgent: true}
	endedLogin := config.ConnectionConfig{SSHUser: "root", SSHKeyPath: "key", SSHCertificatePath: "ended"}
	const until = ": until that changes, the check does not reach the nodes with this login"
	for _, tt := range []struct {
		name    string
		agent   []string // nil without an agent
		clients [2]config.ConnectionConfig
		bastion *config.BastionConfig // of the first client
		want    string                // of the error
		warn    []string              // the start and the end of each warning
	}{
		{"an agent", []string{key}, [2]config.ConnectionConfig{{SSHUser: "root", SSHAgent: true, SSHKeyPath: "key.pub"}, password}, nil, "", nil},
		{"no agent, for two logins", nil, [2]config.ConnectionConfig{agentLogin, {SSHUser: "admin", SSHAgent: true}}, nil, "", []string{"node c1: no SSH agent", until}},
		{"an agent without a key", []string{}, [2]config.ConnectionConfig{password, agentLogin}, nil, "", []string{"node c2: the SSH agent has no key", until}},
		{"an ended certificate, and an agent without the key", []string{sshtest.NewPrivateKey(t)}, [2]config.ConnectionConfig{endedLogin, {SSHUser: "root", SSHAgent: true, SSHKeyPath: "key.pub"}}, nil, "",
			[]string{"node c1: ssh_certificate_path (", ": it ended at " + ended.UTC().Format(time.RFC3339) + until, "node c2: the SSH agent does not have the key of ssh_key_path (", until}},
		{"a bastion with an ended certificate", nil, [2]config.ConnectionConfig{password, password},
			&config.BastionConfig{SSHUser: "jump", SSHKeyPath: "key", SSHCertificatePath: "ended"}, "", []string{"bastion edge: ssh_certificate_path (", until}},
		{"a certificate for another user", nil, [2]config.ConnectionConfig{{SSHUser: "admin", SSHKeyPath: "key", SSHCertificatePath: "good"}, password}, nil, "",
			[]string{"node c1: ssh_certificate_path (", "unless it maps a name to this user"}},

		{"no certificate", nil, [2]config.ConnectionConfig{{SSHUser: "root", SSHKeyPath: "key", SSHCertificatePath: "none"}, password}, nil, "node c1: ssh_certificate_path (", nil},
		{"a public key without the agent", nil, [2]config.ConnectionConfig{{SSHUser: "root", SSHKeyPath: "key.pub"}, password}, nil, "is a public key", nil},
		{"no certificate, and no agent", nil, [2]config.ConnectionConfig{{SSHUser: "root", SSHAgent: true, SSHCertificatePath: "none"}, password}, nil, "node c1: ssh_certificate_path (", nil},
		{"no key file, after an ended certificate", nil, [2]config.ConnectionConfig{endedLogin, {SSHUser: "root", SSHKeyPath: "none"}}, nil, "node c2: failed to read private key file (", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noAgent(t)
			if tt.agent != nil {
				useAgent(t, tt.agent...)
			}
			c := appliedCluster(t, twoClientsPlan)
			for name, text := range map[string]string{
				"key": key, "key.pub": sshtest.PublicKeyFile(public),
				"good":  sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "root")),
				"ended": sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, public, "root", sshtest.ValidFor(ended.Add(-time.Hour), ended))),
			} {
				writeBeside(t, c.plan, name, text)
			}
			c.plan.Inventory.Masters[0].Connection = password
			for i, login := range tt.clients {
				c.plan.Inventory.Clients[i].Connection = login
			}
			if tt.bastion != nil {
				tt.bastion.Name, tt.bastion.Host = "edge", "10.0.0.9"
				c.plan.Inventory.Bastions = []config.BastionConfig{*tt.bastion}
				c.plan.Inventory.Clients[0].Connection.Bastion = new("edge")
			}
			warnings, err := c.checker(func(host string) { t.Errorf("connected %s", host) }).Ready()
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
			if err != nil {
				return
			}
			if len(warnings) != len(tt.warn)/2 {
				t.Fatalf("warnings %q", warnings)
			}
			for i, w := range warnings {
				if !strings.HasPrefix(w, tt.warn[2*i]) || !strings.HasSuffix(w, tt.warn[2*i+1]) {
					t.Errorf("warning %q, want %q", w, tt.warn[2*i:2*i+2])
				}
			}
		})
	}
}

// The log of the daemon has the warnings of its start, so they have no secret, even one that a
// path repeats.
func TestNodeChecker_ReadyHidesSecrets(t *testing.T) {
	const secret = "Zq7-login-secret"
	noAgent(t)
	key, ended := sshtest.NewPrivateKey(t), time.Now().Add(-time.Minute)
	c := appliedCluster(t, twoClientsPlan)
	writeBeside(t, c.plan, "key", key)
	writeBeside(t, c.plan, secret, sshtest.PublicKeyFile(sshtest.NewCertificate(t, sshtest.NewKey(t), sshtest.PublicKeyOf(t, key), "root", sshtest.ValidFor(ended.Add(-time.Hour), ended))))
	c.plan.Inventory.Masters[0].Connection = config.ConnectionConfig{SSHUser: "root", SSHPassword: "x"}
	c.plan.Inventory.Clients[1].Connection = config.ConnectionConfig{SSHUser: "root", SSHPassword: "x"}
	c.plan.Inventory.Clients[0].Connection = config.ConnectionConfig{SSHUser: "root", SSHPassword: secret, SSHKeyPath: "key", SSHCertificatePath: secret}
	warnings, err := c.checker(nil).Ready()
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "it ended at") || strings.Contains(warnings[0], secret) {
		t.Errorf("%q, %v", warnings, err)
	}
}

// The next check of the daemon reaches a node again when a tool has renewed its certificate.
func TestNodeChecker_RenewedCertificate(t *testing.T) {
	ca, key := sshtest.NewKey(t), sshtest.NewPrivateKey(t)
	c := appliedCluster(t, twoClientsPlan)
	write := func(end time.Time) {
		writeBeside(t, c.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "root", sshtest.ValidFor(end.Add(-time.Hour), end))))
	}
	writeBeside(t, c.plan, "key", key)
	c.plan.Inventory.Clients[0].Connection = config.ConnectionConfig{SSHUser: "root", SSHKeyPath: "key", SSHCertificatePath: "cert.pub"}
	checker := c.checker(nil)
	for _, ended := range []bool{true, false} {
		write(time.Now().Add(-time.Minute))
		if !ended {
			write(time.Now().Add(30 * time.Minute))
		}
		for _, n := range c.check(t, checker).Nodes {
			if n.NotReached != (ended && n.Key == "c1") {
				t.Errorf("ended %t: %+v", ended, n)
			}
		}
	}
}

// The connections of the engine use the new logins, with the paths of the plan: the agent at
// the bastion, and a certificate at the node.
func TestCreateConnector_AgentAndCertificate(t *testing.T) {
	ca, key, jump := sshtest.NewKey(t), sshtest.NewPrivateKey(t), sshtest.NewPrivateKey(t)
	node := sshtest.Start(t, sshtest.Options{UserCA: ca.PublicKey(), Exec: func(string, []byte) (string, string, uint32) { return "s1\n", "", 0 }})
	bastion := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, jump), Forward: forwardTo(map[string]*sshtest.Server{"10.1.0.11:22": node})})
	useAgent(t, sshtest.NewPrivateKey(t), jump, key)
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_agent: true, ssh_key_path: jump.pub",
		"{host: 10.1.0.11, hostname: s1, connection: {bastion: us-east, ssh_user: root, ssh_agent: true, ssh_certificate_path: cert.pub}}"))
	writeBeside(t, r.plan, "jump.pub", sshtest.PublicKeyFile(sshtest.PublicKeyOf(t, jump)))
	writeBeside(t, r.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "root")))
	conn, err := r.createConnector(&r.plan.Inventory.Masters[0])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	useNode(t, conn, "s1")
	if tried := bastion.Tried(); len(tried) == 0 || slices.ContainsFunc(tried, func(k string) bool { return k != ssh.FingerprintSHA256(sshtest.PublicKeyOf(t, jump)) }) {
		t.Errorf("the bastion was asked for %q", tried)
	}

	// The certificate of a bastion is beside the plan too.
	jumpCA := sshtest.NewKey(t)
	bastion = sshtest.Start(t, sshtest.Options{UserCA: jumpCA.PublicKey(), Forward: forwardTo(map[string]*sshtest.Server{"10.1.0.11:22": node})})
	r = bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_agent: true, ssh_certificate_path: jump-cert.pub",
		"{host: 10.1.0.11, hostname: s1, connection: {bastion: us-east, ssh_user: root, ssh_agent: true, ssh_certificate_path: cert.pub}}"))
	writeBeside(t, r.plan, "jump-cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, jumpCA, sshtest.PublicKeyOf(t, jump), "jump")))
	writeBeside(t, r.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "root")))
	if conn, err := r.createConnector(&r.plan.Inventory.Masters[0]); err != nil {
		t.Error(err)
	} else {
		_ = conn.Close()
	}

	// A bastion that refused the certificate is asked once in a run.
	refusing := sshtest.Start(t, sshtest.Options{UserCA: sshtest.NewKey(t).PublicKey()})
	r = bastionRunner(t, nil, bastionPlan(refusing, ", ssh_user: jump, ssh_agent: true, ssh_certificate_path: cert.pub",
		"{host: 10.1.0.11, hostname: s1, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"))
	writeBeside(t, r.plan, "cert.pub", sshtest.PublicKeyFile(sshtest.NewCertificate(t, ca, sshtest.PublicKeyOf(t, key), "jump")))
	for i := range 2 {
		if _, err := r.createConnector(&r.plan.Inventory.Masters[0]); err == nil || !strings.Contains(err.Error(), "a new certificate needs a new run") {
			t.Errorf("connection %d: %v", i, err)
		}
	}
	if n := refusing.Accepted.Load(); n != 1 {
		t.Errorf("%d connections to the bastion, want 1", n)
	}
}

// The list of installed nodes keeps the login of a node for its removal.
func TestInstalled_KeepsTheLogin(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	want := config.ConnectionConfig{Mode: "ssh", SSHUser: "deploy", SSHAgent: true, SSHKeyPath: "deploy.pub", SSHCertificatePath: "deploy-cert.pub"}
	changeInstalled(t, c.plan, "c2", func(c *config.ConnectionConfig) { *c = want })
	c.plan.Inventory.Clients = c.plan.Inventory.Clients[:1]
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2"}}
	inst, err := state.OpenReadOnly(c.plan, nil).LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	decom, _, err := resolveDecommission(c.plan, inst)
	if err != nil {
		t.Fatal(err)
	}
	got := decom[0].Connection
	if got.SSHAgent != want.SSHAgent || got.SSHKeyPath != want.SSHKeyPath || got.SSHCertificatePath != want.SSHCertificatePath || got.SSHUser != want.SSHUser {
		t.Errorf("got %+v", got)
	}
}

// The key of a certificate can be that of the installed node, so the whole is checked.
func TestDecommission_CertificateNeedsAKey(t *testing.T) {
	src := func(entry string) string {
		return "metadata: {region: eu}\ninventory:\n  masters: [{host: 10.9.0.1, hostname: s1}]\n  decommission: [{hostname: w2" + entry + "}]\n"
	}
	const certificate = ", connection: {ssh_certificate_path: cert}"
	for _, tt := range []struct {
		name, entry string
		stored      config.ConnectionConfig
		want        string
	}{
		{"the stored key", certificate, config.ConnectionConfig{SSHKeyPath: "keys/w2"}, ""},
		{"the stored agent", certificate, config.ConnectionConfig{SSHAgent: true}, ""},
		{"a stored password", certificate, config.ConnectionConfig{SSHPassword: "x"}, "decommission w2: connection.ssh_certificate_path needs the key"},
		{"a stored password, and the machine is gone", certificate + ", unreachable: true", config.ConnectionConfig{SSHPassword: "x"}, ""},
	} {
		inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
		tt.stored.Mode, tt.stored.SSHUser = "ssh", "root"
		inst.Nodes["w2"].Node.Connection = tt.stored
		_, _, err := resolveDecommission(loadPlan(t, src(tt.entry)), inst)
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tt.want)) {
			t.Errorf("%s: got %v, want %q", tt.name, err, tt.want)
		}
	}
	if _, _, err := resolveDecommission(loadPlan(t, src(fmt.Sprintf("%s, host: 10.9.0.9, role: client", certificate))), installedWith(map[string]string{"s1": "master"})); err == nil {
		t.Error("a node that is not in the list, and a certificate without a key: no error")
	}
}

// The session of a bastion breaks during a status, and nobody touches the token for its new login.
// The nodes behind it say so before their own limit is over. With a bastion that does not use the
// agent they have the error of a node that does not answer, as before.
func TestReading_BastionWaitsForTheAgent(t *testing.T) {
	key := sshtest.NewPrivateKey(t)
	node := startNode(t, "s1", "x")
	for _, tt := range []struct {
		name, login, want string
		limit             time.Duration
		breaks            func(*testing.T, *sshtest.Agent, *sshtest.Server)
	}{
		{"no touch", "ssh_agent: true", "the SSH agent did not answer", 10 * time.Second, // a tenth of it is for the error
			func(t *testing.T, a *sshtest.Agent, _ *sshtest.Server) { a.WaitForTouch(t) }},
		{"a password", "ssh_password: b", "the node gave no answer within 1s", time.Second,
			func(t *testing.T, _ *sshtest.Agent, b *sshtest.Server) { t.Cleanup(b.Freeze()) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := useAgent(t, key)
			bastion := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key), Password: "b", Forward: func(string) (string, error) { return node.Addr(), nil }})
			r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, "+tt.login,
				"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x, host_key_checking: off}}",
				"{host: 10.1.0.12, connection: {bastion: us-east, ssh_user: root, ssh_password: x, host_key_checking: off}}"))
			r.openBastions(t.Context())
			r.reading = &reading{ctx: t.Context(), limit: tt.limit, reached: map[*config.NodeConfig]bool{}}
			tt.breaks(t, a, bastion)
			bastion.Break()
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range errs {
				wg.Go(func() { _, errs[i] = r.openConn(&r.plan.Inventory.Masters[i]) })
			}
			wg.Wait()
			for _, err := range errs {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("got %v, want %q", err, tt.want)
				}
				if agent := tt.name == "no touch"; err != nil && strings.Contains(err.Error(), "bastion us-east (") != agent {
					t.Errorf("got %v", err)
				}
			}
		})
	}
}
