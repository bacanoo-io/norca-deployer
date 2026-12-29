// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A run with a limit looks at the logins that it uses: those of the selected nodes, of all
// servers, and of the bastions in front of them. One of them that cannot work stops an apply and
// a plan before the first connection, also that of a server which is only asked: it is no server
// that does not answer. The login of another node stops nothing.
func TestLimit_LoginsOfTheRun(t *testing.T) {
	const noAgentAt = "no SSH agent at SSH_AUTH_SOCK ("
	bastion := sshtest.Start(t, sshtest.Options{})
	throughBastion := func(clients ...int) func(*testing.T, *config.DeploymentPlan) {
		return func(_ *testing.T, p *config.DeploymentPlan) {
			p.Inventory.Bastions = []config.BastionConfig{{Name: "edge", Host: bastion.Host, SSHPort: bastion.Port, SSHUser: "jump", SSHAgent: true}}
			for _, i := range clients {
				p.Inventory.Clients[i].Connection.Bastion = new("edge")
			}
		}
	}
	client := func(i int) func(*testing.T, *config.DeploymentPlan) {
		return func(_ *testing.T, p *config.DeploymentPlan) { p.Inventory.Clients[i].Connection.SSHAgent = true }
	}
	server := func(i int) func(*testing.T, *config.DeploymentPlan) {
		return func(_ *testing.T, p *config.DeploymentPlan) { p.Inventory.Masters[i].Connection.SSHAgent = true }
	}
	for _, tt := range []struct {
		name   string
		change func(*testing.T, *config.DeploymentPlan)
		limit  string
		want   string // the first words of the error, "" when the run goes on
	}{
		{"a selected client", client(0), "c1", "node c1: " + noAgentAt},
		{"a client that is left out", client(1), "c1", ""},
		{"clients that are left out, in a run about a server", client(1), "s1", ""},
		{"a selected server", server(1), "s2", "node s2: " + noAgentAt},
		{"a server that a run about a client only asks", server(1), "c1", "node s2: " + noAgentAt},
		{"a server that a run about a server only asks", server(1), "s1", "node s2: " + noAgentAt},
		{"a bastion of clients that are left out", throughBastion(1), "c1", ""},
		{"a bastion of a selected client and of others", throughBastion(0, 1), "c1", "bastion edge: " + noAgentAt},
		{"a node that leaves", func(t *testing.T, p *config.DeploymentPlan) {
			changeInstalled(t, p, "c2", func(c *config.ConnectionConfig) { c.SSHAgent = true })
			p.Inventory.Clients = p.Inventory.Clients[:1]
			p.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2"}}
		}, "c1", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noAgent(t)
			c, _ := appliedThreeServers(t, threeServersPlan)
			tt.change(t, c.plan)
			var mu sync.Mutex
			connected := map[string]bool{}
			commands := c.commands(t, func(host string) {
				mu.Lock()
				defer mu.Unlock()
				connected[host] = true
			}, tt.limit)
			for _, name := range []string{"plan", "apply"} {
				clear(connected)
				_, err := commands[name]()
				if tt.want == "" {
					if err != nil {
						t.Errorf("%s: %v", name, err)
					}
					if len(connected) == 0 || connected["10.0.0.5"] {
						t.Errorf("%s: connected %v", name, slices.Sorted(maps.Keys(connected)))
					}
					continue
				}
				if err == nil || !strings.HasPrefix(strings.TrimPrefix(err.Error(), "SSH login (nothing was changed): "), tt.want) {
					t.Errorf("%s: %v, want %q", name, err, tt.want)
				}
				if len(connected) > 0 {
					t.Errorf("%s: connected %v", name, slices.Sorted(maps.Keys(connected)))
				}
			}
			if n := bastion.Accepted.Load(); n > 0 {
				t.Errorf("%d connections to the bastion", n)
			}
		})
	}
}

// A status with a limit takes a login that cannot work as one without a limit does: a server that
// is left out counts as not reached for the lines of the cluster, and has no line of its own.
// Nothing is said about the logins of the clients that are left out.
func TestStatusLimit_Logins(t *testing.T) {
	for _, tt := range []struct {
		name string
		node func(*config.DeploymentPlan) *config.NodeConfig
		// nodes are the levels of the lines of the nodes.
		nodes []string
	}{
		{"a selected client", func(p *config.DeploymentPlan) *config.NodeConfig { return &p.Inventory.Clients[0] }, []string{"error c1"}},
		{"a client that is left out", func(p *config.DeploymentPlan) *config.NodeConfig { return &p.Inventory.Clients[1] }, []string{"ok c1"}},
		{"a server that is left out", func(p *config.DeploymentPlan) *config.NodeConfig { return &p.Inventory.Masters[0] }, []string{"ok c1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noAgent(t)
			c, _ := newStatusCluster(t, twoMoreClients)
			n := tt.node(c.plan)
			reports := map[bool]*StatusReport{}
			for _, login := range []bool{false, true} {
				n.Connection.SSHAgent = login
				r := c.runner()
				r.Selection = selected(t, c.plan, "c1")
				inner := r.connect
				r.connect = func(of *config.NodeConfig) (connector.Connector, error) {
					if of.Host != n.Host {
						return inner(of)
					}
					if login {
						t.Errorf("connected %s", of.Host)
					}
					return nil, errors.New("no route")
				}
				reports[login] = c.status(t, r)
			}
			var nodes []string
			for _, l := range linesOf(reports[true].Nodes) {
				name, _, _ := strings.Cut(l, ":")
				nodes = append(nodes, name)
			}
			if !slices.Equal(nodes, tt.nodes) || len(reports[true].Warnings) > 0 {
				t.Errorf("nodes %q, warnings %q", nodes, reports[true].Warnings)
			}
			if reports[true].Level != reports[false].Level {
				t.Errorf("level %s, and %s when it is away", reports[true].Level, reports[false].Level)
			}
			for i, section := range reports[true].sections() {
				got, want := linesOf(*section), linesOf(*reports[false].sections()[i])
				for j, l := range want {
					if before, _, ok := strings.Cut(l, "no route"); ok && j < len(got) && strings.HasPrefix(got[j], before+"no SSH agent at ") {
						want[j] = got[j]
					}
				}
				if !slices.Equal(got, want) {
					t.Errorf("section %d:\ngot  %q\nwant %q", i, got, want)
				}
			}
		})
	}
}

// The start of a stopped cluster is a run about all nodes, so each login of the plan has to work
// before the first server starts.
func TestApply_StartStoppedClusterLogins(t *testing.T) {
	noAgent(t)
	c, f := appliedThreeServers(t, threeServersPlan)
	f.applies = true
	for _, n := range c.plan.Inventory.Masters {
		stopAgent(c.hosts[n.Host])
	}
	for _, n := range []*config.NodeConfig{&c.plan.Inventory.Masters[1], &c.plan.Inventory.Clients[1]} {
		n.Connection.SSHAgent = true
		run := c.limitedApply(t, func(r *Runner) { r.StartStoppedCluster = true })
		if want := "SSH login (nothing was changed): node " + n.Hostname + ": no SSH agent"; run.err == nil || !strings.HasPrefix(run.err.Error(), want) {
			t.Errorf("err %v, want %q", run.err, want)
		}
		if len(run.logs) > 0 {
			t.Errorf("%s: connected %v", n.Hostname, slices.Sorted(maps.Keys(run.logs)))
		}
		n.Connection.SSHAgent = false
	}
	if run := c.limitedApply(t, func(r *Runner) { r.StartStoppedCluster = true }); run.err != nil {
		t.Errorf("with the logins repaired: %v\n%s", run.err, run.out)
	}
}

// A client that is left out, and of which a firewall rule needs the address, is a node that the
// run can do without: its login stops nothing, and the warning about the address has the reason.
func TestApplyLimit_LoginForAnAddress(t *testing.T) {
	noAgent(t)
	node := sshtest.Start(t, sshtest.Options{Key: sshtest.NewKey(t).PublicKey()})
	c, _ := appliedThreeServers(t, threeServersPlan)
	c.changeList(t, olderList)
	c2 := &c.plan.Inventory.Clients[1]
	c2.Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHPort: node.Port, SSHAgent: true, HostKeyChecking: config.HostKeyOff}
	for name, run := range map[string]func(*Runner) error{
		"apply": func(r *Runner) error { return r.Apply(t.Context()) },
		"plan":  func(r *Runner) error { _, err := r.Preview(t.Context(), ""); return err },
	} {
		r := c.runner()
		r.Selection, r.AcceptRelease = selected(t, c.plan, "c1"), true
		inner := r.connect
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
			if n.Host != c2.Host {
				return inner(n)
			}
			real := *n
			real.Host = node.Host
			return r.createConnector(&real)
		}
		var err error
		out := captureStdout(t, func() { err = run(r) })
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for _, w := range r.Notes().Warnings {
			out += "[WARN] " + w
		}
		if want := "[WARN] firewall: the address of c2 is not known, as it was not read (connection error: "; !strings.Contains(out, want) || !strings.Contains(out, "no SSH agent at SSH_AUTH_SOCK (") {
			t.Errorf("%s: printed\n%s", name, out)
		}
	}
}

// Nobody touches the token for a server that a run about a client only asks. The server can be
// well, so the run does not go on without it as without one that does not answer. The time that
// the run gives the server stands still while the agent signs for others.
func TestLimit_ServerWaitsForTheAgent(t *testing.T) {
	const limit = 2 * time.Second
	key := sshtest.NewPrivateKey(t)
	node := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	for _, tt := range []struct {
		name    string
		agent   func(*testing.T, *sshtest.Agent)
		servers []int    // those with a login that needs the agent
		want    []string // parts of the error, none when the run goes on
	}{
		{"no touch for one of three", func(t *testing.T, a *sshtest.Agent) { a.WaitForTouch(t) }, []int{1},
			[]string{"node [10.0.0.2]: ", "the SSH agent did not answer within 2s (a key on a token waits for a touch)"}},
		{"a slow card", func(_ *testing.T, a *sshtest.Agent) { a.OneByOne(limit * 2 / 5) }, []int{0, 1, 2}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.agent(t, useAgent(t, key))
			c, _ := appliedThreeServers(t, threeServersPlan)
			setReadLimit(t, limit)
			for _, i := range tt.servers {
				c.plan.Inventory.Masters[i].Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHPort: node.Port, SSHAgent: true, HostKeyChecking: config.HostKeyOff}
			}
			for name, run := range map[string]func(*Runner) error{
				"apply": func(r *Runner) error { return r.Apply(t.Context()) },
				"plan": func(r *Runner) error {
					if _, err := r.Preview(t.Context(), ""); err != nil {
						return err
					}
					for _, refusal := range r.Notes().Refusals {
						return errors.New(refusal.Reason)
					}
					return nil
				},
			} {
				r := c.runner()
				r.Selection, r.AcceptRelease = selected(t, c.plan, "c1"), true
				loginFirst(r, node)
				var err error
				out := captureStdout(t, func() { err = run(r) })
				if (err == nil) != (tt.want == nil) {
					t.Errorf("%s: %v\n%s", name, err, out)
				}
				for _, want := range tt.want {
					if err != nil && !strings.Contains(err.Error(), want) {
						t.Errorf("%s: %v, want %q", name, err, want)
					}
				}
				if strings.Contains(out, "does not answer") {
					t.Errorf("%s: printed\n%s", name, out)
				}
			}
		})
	}
}
