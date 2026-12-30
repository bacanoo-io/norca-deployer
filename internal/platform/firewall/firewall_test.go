// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"errors"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

var ports = Ports{HTTP: 4646, RPC: 4647, Serf: 4648}

func TestRulesBySourceAndRole(t *testing.T) {
	s := Spec{Ports: ports, Server: true, Client: true, OpenEphemeral: true,
		ClusterCIDRs: []string{"10.8.0.0/24"}, APICIDRs: []string{"192.0.2.0/24"}, EphemeralCIDRs: []string{"10.8.0.0/24"}}
	var ids []string
	for _, r := range s.Rules() {
		ids = append(ids, r.ID())
	}
	got := strings.Join(ids, " ")
	want := "norca:4646/tcp:192.0.2.0/24 norca:4647/tcp:10.8.0.0/24 norca:4648/tcp:10.8.0.0/24 norca:4648/udp:10.8.0.0/24 " +
		"norca:20000:32000/tcp:10.8.0.0/24 norca:20000:32000/udp:10.8.0.0/24 norca:fwd:10.8.0.0/24"
	if got != want {
		t.Fatalf("rules:\n got  %s\n want %s", got, want)
	}

	// A server without client opens no allocation ports; any source without CIDRs.
	s = Spec{Ports: ports, Server: true, OpenEphemeral: true}
	for _, r := range s.Rules() {
		if strings.HasPrefix(r.Port, "20000") || r.Forward || r.Source != "" {
			t.Fatalf("unexpected rule %s", r.ID())
		}
	}
}

func TestSSHPortsOnlyWithDefaultDeny(t *testing.T) {
	s := Spec{Ports: ports, SSHPorts: []int{2222}}
	if len(s.Rules()) != 0 {
		t.Fatal("SSH rule without default_deny")
	}
	s.DefaultDeny = true
	if r := s.Rules(); len(r) != 1 || r[0].ID() != "norca:2222/tcp:any" {
		t.Fatalf("rules = %v", r)
	}
}

func TestDetectSSHPorts(t *testing.T) {
	c := connector.NewFakeConnector()
	c.Responses["if command -v ss"] = `ss
LISTEN 0 128 0.0.0.0:2222 0.0.0.0:* users:(("sshd",pid=1,fd=3))
LISTEN 0 128 [::]:2222 [::]:* users:(("sshd",pid=1,fd=4))`
	ports, _ := detectSSHPorts(c)
	if got := mergePorts([]int{22}, ports); len(got) != 2 || got[0] != 22 || got[1] != 2222 {
		t.Fatalf("ports = %v", got)
	}
}

// Without ss (busybox, a minimal image) the listening sockets come from
// /proc/net/tcp and tcp6: port 22 and the ports of sshd -T.
func TestDetectSSHPortsWithoutSS(t *testing.T) {
	c := connector.NewFakeConnector()
	c.Responses["if command -v ss"] = `proc
port 2222
  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:08AE 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0000000000000000 100 0 0 10 0
   1: 0100007F:0035 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 2 1 0000000000000000 100 0 0 10 0
   2: 0A00000B:0016 0A000001:C350 01 00000000:00000000 02:00000000 00000000     0        0 3 4 0000000000000000 20 4 30 10 -1
  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:08AE 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4 1 0000000000000000 100 0 0 10 0
`
	ports, warning := detectSSHPorts(c)
	if len(ports) != 1 || ports[0] != 2222 || warning != "" {
		t.Fatalf("ports %v, warning %q", ports, warning)
	}
	if !strings.Contains(c.Commands[0], "/proc/net/tcp6") || !strings.Contains(c.Commands[0], "sshd -T") {
		t.Fatalf("command %q", c.Commands[0])
	}

	// Nothing found: port 22, with a warning.
	none := connector.NewFakeConnector()
	none.Responses["if command -v ss"] = "proc\n"
	ports, warning = detectSSHPorts(none)
	if len(ports) != 1 || ports[0] != 22 || !strings.Contains(warning, "port 22") {
		t.Fatalf("fallback: ports %v, warning %q", ports, warning)
	}
}

// The listing fails (a node without tcp6 made cat exit 1, which the
// command no longer passes on): port 22 is assumed, with a warning, never
// no port, which left no SSH rule with default_deny (doc/errors.md 7.1).
func TestDetectSSHPortsWhenTheListingFails(t *testing.T) {
	if !strings.Contains(sshPortsCommand, "/proc/net/tcp6 2>/dev/null || true") {
		t.Fatalf("a missing tcp6 fails the command: %s", sshPortsCommand)
	}

	c := connector.NewFakeConnector()
	c.Failures["if command -v ss"] = errors.New("Process exited with status 1")
	ports, warning := detectSSHPorts(c)
	if len(ports) != 1 || ports[0] != 22 || !strings.Contains(warning, "port 22 is assumed") || !strings.Contains(warning, "status 1") {
		t.Fatalf("ports %v, warning %q", ports, warning)
	}
}

// ufwFake simulates ufw with an existing rule set, on a node without nft.
func ufwFake(active bool, added string) *connector.FakeConnector {
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "ss -Htlnp"):
			return `LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:(("sshd",pid=1,fd=3))`, nil, true
		case strings.HasPrefix(cmd, "command -v ufw >/dev/null && ufw status"):
			if active {
				return "Status: active", nil, true
			}
			return "Status: inactive", nil, true
		case strings.HasPrefix(cmd, "command -v firewall-cmd"), strings.HasPrefix(cmd, "command -v nft"):
			return "", errors.New("not found"), true
		case cmd == "command -v ufw >/dev/null":
			return "", nil, true
		case cmd == "ufw show added":
			return added, nil, true
		}
		return "", nil, true
	}
	return c
}

func TestUFWReplacesStaleRulesAfterAddingNewOnes(t *testing.T) {
	added := `Added user rules (see 'ufw status' for running firewall):
ufw allow 22/tcp
ufw allow 4647/tcp comment 'Norca RPC'
ufw allow from 10.8.0.0/24 to any port 4648 proto tcp comment 'norca:4648/tcp:10.8.0.0/24'
ufw allow from 10.9.0.0/24 to any port 4648 proto tcp comment 'norca:4648/tcp:10.9.0.0/24'`
	c := ufwFake(true, added)
	s := Spec{Ports: ports, Server: true, ClusterCIDRs: []string{"10.8.0.0/24"}}
	res, err := Configure(c, s)
	if err != nil || res.Backend != "ufw" {
		t.Fatalf("res=%v err=%v", res, err)
	}
	cmds := strings.Join(c.Commands, "\n")
	addRPC := strings.Index(cmds, "ufw allow from 10.8.0.0/24 to any port 4647 proto tcp comment 'norca:4647/tcp:10.8.0.0/24'")
	delOld := strings.Index(cmds, "ufw delete allow 4647/tcp")
	if addRPC < 0 || delOld < 0 || delOld < addRPC {
		t.Fatalf("expected the restricted RPC rule before deleting the open legacy rule:\n%s", cmds)
	}
	if !strings.Contains(cmds, "ufw delete allow from 10.9.0.0/24 to any port 4648 proto tcp") {
		t.Fatalf("stale CIDR rule not removed:\n%s", cmds)
	}
	for _, keep := range []string{"ufw delete allow 22/tcp", "ufw delete allow from 10.8.0.0/24 to any port 4648"} {
		if strings.Contains(cmds, keep) {
			t.Fatalf("removed a rule that must stay (%s):\n%s", keep, cmds)
		}
	}
	if strings.Contains(cmds, "ufw --force enable") {
		t.Fatal("enabled ufw without default_deny")
	}
}

func TestDefaultDenyEnablesUFWWithSSH(t *testing.T) {
	c := ufwFake(false, "")
	s := Spec{Ports: ports, Client: true, OpenEphemeral: true, ClusterCIDRs: []string{"10.8.0.0/24"},
		DefaultDeny: true, SSHPorts: []int{2200}}
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.Commands, "\n")
	ssh := strings.Index(cmds, "ufw allow 2200/tcp")
	found := strings.Contains(cmds, "ufw allow 22/tcp")
	deny := strings.Index(cmds, "ufw default deny incoming")
	enable := strings.Index(cmds, "ufw --force enable")
	if ssh < 0 || !found || deny < ssh || enable < deny {
		t.Fatalf("SSH must be allowed before deny and enable:\n%s", cmds)
	}
	for _, want := range []string{
		"ufw route allow out on nomad from 10.8.0.0/24 comment 'norca:fwd:10.8.0.0/24'",
		"ufw route allow in on nomad comment 'norca:cni-egress'",
	} {
		if !strings.Contains(cmds, want) {
			t.Fatalf("missing %q:\n%s", want, cmds)
		}
	}
	if strings.Contains(cmds, "cni0") {
		t.Fatalf("a rule names cni0, which is not the bridge of the client:\n%s", cmds)
	}
}

// default_deny turned off again: ufw stays on with deny incoming (the
// deployer does not turn it off), so the SSH rule it made for default_deny
// must stay, or every new SSH connection is refused.
func TestUFWKeepsTheSSHRuleWhenDefaultDenyGoesOff(t *testing.T) {
	added := `Added user rules (see 'ufw status' for running firewall):
ufw allow 22/tcp comment 'norca:22/tcp:any'
ufw allow 2200/tcp comment 'norca:2200/tcp:any'
ufw allow 4646/tcp comment 'norca:4646/tcp:any'`
	c := ufwFake(true, added)
	s := Spec{Ports: ports, Server: true, SSHPorts: []int{2200}}
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.Commands, "\n")
	for _, keep := range []string{"ufw delete allow 22/tcp", "ufw delete allow 2200/tcp"} {
		if strings.Contains(cmds, keep) {
			t.Fatalf("removed the SSH rule (%s):\n%s", keep, cmds)
		}
	}
	// Without default_deny no SSH rule is added.
	if strings.Contains(cmds, "ufw allow 22/tcp comment") {
		t.Fatalf("added an SSH rule without default_deny:\n%s", cmds)
	}
}

// A rule the administrator made without a comment is not taken over: adding
// the same rule with a comment would rewrite the comment of the
// administrator's rule, and a later apply would delete it as the
// deployer's.
func TestUFWLeavesAnIdenticalRuleOfTheAdministrator(t *testing.T) {
	added := `Added user rules (see 'ufw status' for running firewall):
ufw allow 22/tcp
ufw allow 4646/tcp`
	c := ufwFake(true, added)
	s := Spec{Ports: ports, Server: true, DefaultDeny: true}
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.Commands, "\n")
	for _, skip := range []string{"ufw allow 22/tcp comment", "ufw allow 4646/tcp comment"} {
		if strings.Contains(cmds, skip) {
			t.Fatalf("took over the administrator's rule (%s):\n%s", skip, cmds)
		}
	}
	if !strings.Contains(cmds, "ufw allow 4647/tcp comment 'norca:4647/tcp:any'") {
		t.Fatalf("the other rules are missing:\n%s", cmds)
	}
}

// ufw prints a source the way it stores it: without /32 and /128 and with
// the host bits zeroed. The deployer adds it in that form already.
func TestUFWSpecNormalizesTheSource(t *testing.T) {
	tests := []struct {
		name, source, want string
	}{
		{"ipv4 host", "198.51.100.7/32", "allow from 198.51.100.7 to any port 4652 proto tcp"},
		{"ipv4 address", "198.51.100.7", "allow from 198.51.100.7 to any port 4652 proto tcp"},
		{"ipv4 host bits", "10.0.0.5/8", "allow from 10.0.0.0/8 to any port 4652 proto tcp"},
		{"ipv6 host", "2001:DB8:0:0::1/128", "allow from 2001:db8::1 to any port 4652 proto tcp"},
		{"ipv6 network", "2001:db8::5/32", "allow from 2001:db8::/32 to any port 4652 proto tcp"},
		{"not an address", "example.org", "allow from example.org to any port 4652 proto tcp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ufwSpec(Rule{Port: "4652", Proto: "tcp", Source: tt.source}); got != tt.want {
				t.Fatalf("ufwSpec = %q, want %q", got, tt.want)
			}
		})
	}
	fwd := ufwSpec(Rule{Forward: true, Bridge: "nomad", Source: "10.8.0.9/24"})
	if fwd != "route allow out on nomad from 10.8.0.0/24" {
		t.Fatalf("forward spec = %q", fwd)
	}
}

// A /32 source is printed by ufw without the prefix: the rule is the one the
// plan wants and is not deleted right after it was added, whichever form
// ufw prints.
func TestUFWKeepsARuleWhoseSourceUFWRewrites(t *testing.T) {
	for _, printed := range []string{"198.51.100.7", "198.51.100.7/32"} {
		t.Run(printed, func(t *testing.T) {
			added := "Added user rules (see 'ufw status' for running firewall):\n" +
				"ufw allow from " + printed + " to any port 4646 proto tcp comment 'norca:4646/tcp:198.51.100.7/32'"
			c := ufwFake(true, added)
			s := Spec{Ports: ports, Server: true, APICIDRs: []string{"198.51.100.7/32"}}
			if _, err := Configure(c, s); err != nil {
				t.Fatal(err)
			}
			cmds := strings.Join(c.Commands, "\n")
			if strings.Contains(cmds, "ufw delete") {
				t.Fatalf("deleted the rule of the plan:\n%s", cmds)
			}
		})
	}
}

// ufw stores a source of 0.0.0.0/0 or ::/0 as no source and prints the rule
// without "from" (output of ufw 0.36.2 on Ubuntu 24.04 after the first
// apply of this spec). The second apply must keep these rules.
func TestUFWKeepsTheRulesOfAnAnySource(t *testing.T) {
	added := `Added user rules (see 'ufw status' for running firewall):
ufw allow 4646/tcp comment 'norca:4646/tcp:0.0.0.0/0'
ufw allow 20000:32000/tcp comment 'norca:20000:32000/tcp:0.0.0.0/0'
ufw allow 20000:32000/udp comment 'norca:20000:32000/udp:0.0.0.0/0'
ufw route allow out on nomad comment 'norca:fwd:0.0.0.0/0'
ufw route allow in on nomad comment 'norca:cni-egress'
ufw allow 4646/tcp comment 'norca:4646/tcp:::/0'`
	c := ufwFake(true, added)
	s := Spec{Ports: ports, Client: true, OpenEphemeral: true, EphemeralCIDRs: []string{"0.0.0.0/0"},
		Extra: []Extra{{Port: "4646", Proto: "tcp", Sources: []string{"0.0.0.0/0", "::/0"}}}}
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.Commands, "\n")
	if strings.Contains(cmds, "ufw delete") || strings.Contains(cmds, "ufw route delete") {
		t.Fatalf("deleted a rule of the plan:\n%s", cmds)
	}
	// The rules are added for the family the source names, not for both.
	for _, want := range []string{
		"ufw allow from 0.0.0.0/0 to any port 20000:32000 proto tcp comment 'norca:20000:32000/tcp:0.0.0.0/0'",
		"ufw route allow out on nomad from 0.0.0.0/0 comment 'norca:fwd:0.0.0.0/0'",
		"ufw allow from ::/0 to any port 4646 proto tcp comment 'norca:4646/tcp:::/0'",
	} {
		if !strings.Contains(cmds, want) {
			t.Fatalf("missing %q:\n%s", want, cmds)
		}
	}
}

// A rule for any source that the plan narrows to one family (any ->
// 0.0.0.0/0) loses its other family only: ufw prints both forms alike, so
// the deployer deletes the IPv6 half by its own form, never the IPv4 rule
// the plan keeps.
func TestUFWNarrowsAnAnyRuleToOneFamily(t *testing.T) {
	tests := []struct {
		name, source, added, wantDelete string
	}{
		{"ipv4 kept", "0.0.0.0/0", "ufw allow 4646/tcp comment 'norca:4646/tcp:any'",
			"ufw delete allow from ::/0 to any port 4646 proto tcp"},
		{"ipv6 kept", "::/0", "ufw allow 4646/tcp comment 'norca:4646/tcp:any'",
			"ufw delete allow from 0.0.0.0/0 to any port 4646 proto tcp"},
		{"ipv4 kept, v4 rewritten already", "0.0.0.0/0",
			"ufw allow 4646/tcp comment 'norca:4646/tcp:0.0.0.0/0'\nufw allow 4646/tcp comment 'norca:4646/tcp:any'",
			"ufw delete allow from ::/0 to any port 4646 proto tcp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := ufwFake(true, "Added user rules (see 'ufw status' for running firewall):\n"+tt.added)
			s := Spec{Extra: []Extra{{Port: "4646", Proto: "tcp", Sources: []string{tt.source}}}}
			if _, err := Configure(c, s); err != nil {
				t.Fatal(err)
			}
			deletes := c.CommandsWithPrefix("ufw delete")
			if len(deletes) != 1 || deletes[0] != tt.wantDelete {
				t.Fatalf("deletes = %q, want [%q]", deletes, tt.wantDelete)
			}
		})
	}
	c := ufwFake(true, "Added user rules (see 'ufw status' for running firewall):\n"+
		"ufw route allow out on nomad comment 'norca:fwd:any'")
	s := Spec{Client: true, OpenEphemeral: true, EphemeralCIDRs: []string{"0.0.0.0/0"}}
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	if deletes := c.CommandsWithPrefix("ufw route delete"); len(deletes) != 1 ||
		deletes[0] != "ufw route delete allow out on nomad from ::/0" {
		t.Fatalf("route deletes = %q", deletes)
	}
}

// default_deny on a ufw that is already active sets deny incoming and
// leaves the outgoing policy of the administrator alone; a ufw the deployer
// turns on gets allow outgoing.
func TestUFWOutgoingPolicyOnlyWhenTheDeployerEnablesUFW(t *testing.T) {
	s := Spec{Ports: ports, Server: true, DefaultDeny: true}

	c := ufwFake(true, "")
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.Commands, "\n")
	if !strings.Contains(cmds, "ufw default deny incoming") {
		t.Fatalf("no deny incoming:\n%s", cmds)
	}
	if strings.Contains(cmds, "ufw default allow outgoing") {
		t.Fatalf("changed the outgoing policy of an active ufw:\n%s", cmds)
	}

	c = ufwFake(false, "")
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds = strings.Join(c.Commands, "\n")
	if !strings.Contains(cmds, "ufw default allow outgoing") || !strings.Contains(cmds, "ufw --force enable") {
		t.Fatalf("a ufw the deployer turns on lacks allow outgoing:\n%s", cmds)
	}
}

// refusing is the node c on which ufw refuses the commands that begin with cmd.
func refusing(c *connector.FakeConnector, cmd string) *connector.FakeConnector {
	inner := c.Handler
	c.Handler = func(got string) (string, error, bool) {
		if strings.HasPrefix(got, cmd) {
			return "ERROR: problem running ufw", errors.New("exit status 1"), true
		}
		return inner(got)
	}
	return c
}

// A node whose ufw cannot deny is open, which default_deny does not allow: an
// error, as with nftables. Without default_deny nobody relies on the policy.
func TestDefaultDenyNeedsThePolicyOfUFW(t *testing.T) {
	deny := Spec{Ports: ports, Server: true, DefaultDeny: true}
	open := deny
	open.DefaultDeny = false
	for _, tt := range []struct {
		name    string
		active  bool
		refused string
		spec    Spec
		err     string
	}{
		{name: "the policy, on an active ufw", active: true, refused: "ufw default deny incoming", spec: deny, err: "ufw default deny incoming"},
		{name: "the policy, on a ufw that is off", refused: "ufw default deny incoming", spec: deny, err: "ufw default deny incoming"},
		{name: "the start, on an active ufw", active: true, refused: "ufw --force enable", spec: deny, err: "ufw --force enable"},
		{name: "the start", refused: "ufw --force enable", spec: deny, err: "ufw --force enable"},
		// The outgoing policy opens only, so nothing is open that should not be.
		{name: "the outgoing policy", refused: "ufw default allow outgoing", spec: deny},
		{name: "without default_deny", active: true, refused: "ufw reload", spec: open},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := refusing(ufwFake(tt.active, ""), tt.refused)
			res, err := Configure(c, tt.spec)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), "default_deny: "+tt.err+": ERROR: problem running ufw") {
					t.Fatalf("err %v", err)
				}
				if len(c.CommandsWithPrefix("ufw --force enable")) != 0 && tt.refused != "ufw --force enable" {
					t.Error("ufw was turned on without its policy")
				}
				return
			}
			if err != nil || !strings.Contains(strings.Join(res.Warnings, "\n"), tt.refused) {
				t.Errorf("result %+v, err %v", res, err)
			}
		})
	}
}

// Nothing is denied before the SSH ports are open: a refused rule ends the step.
func TestDefaultDenyNeedsTheSSHRuleOfUFW(t *testing.T) {
	s := Spec{Ports: ports, Server: true, DefaultDeny: true, SSHPorts: []int{2200}}
	for _, active := range []bool{true, false} {
		for _, port := range []string{"22/tcp", "2200/tcp"} {
			c := refusing(ufwFake(active, ""), "ufw allow "+port)
			res, err := Configure(c, s)
			if err == nil || !strings.Contains(err.Error(), "SSH") || !strings.Contains(err.Error(), "ufw allow "+port) {
				t.Errorf("%s, active %t: %+v, err %v", port, active, res, err)
			}
			for _, cmd := range []string{"ufw default", "ufw --force enable", "ufw delete", "ufw allow 4646"} {
				if got := c.CommandsWithPrefix(cmd); len(got) != 0 {
					t.Errorf("%s, active %t: %q ran after the refused rule", port, active, got)
				}
			}
		}
	}

	// The rule of the administrator opens the port, so the deployer adds none.
	if _, err := Configure(refusing(ufwFake(true, "ufw allow 22/tcp"), "ufw allow 22/tcp"), Spec{Ports: ports, Server: true, DefaultDeny: true}); err != nil {
		t.Errorf("with the rule of the administrator: %v", err)
	}
	// Without default_deny ufw is not told to deny, so a refused rule is only a warning.
	extra := Spec{Ports: ports, Server: true, SSHPorts: []int{22}, Extra: []Extra{{Port: "22", Proto: "tcp"}}}
	if res, err := Configure(refusing(ufwFake(true, ""), "ufw allow 22/tcp"), extra); err != nil || !strings.Contains(strings.Join(res.Warnings, "\n"), "ufw allow 22/tcp") {
		t.Errorf("without default_deny: %+v, err %v", res, err)
	}
}

// A server that denies what the cluster needs of it would be cut off. Nothing is denied before
// these ports are open either.
func TestDefaultDenyNeedsThePortsOfTheCluster(t *testing.T) {
	s := Spec{Ports: ports, Server: true, DefaultDeny: true, ClusterCIDRs: []string{"10.8.0.0/24"},
		Extra: []Extra{{Port: "9100", Proto: "tcp"}, {Port: "4647", Proto: "tcp", Sources: []string{"10.9.0.0/24"}}}}
	for refused, needed := range map[string]bool{
		"ufw allow 4646/tcp": true,
		"ufw allow from 10.8.0.0/24 to any port 4647 proto tcp": true,
		"ufw allow from 10.8.0.0/24 to any port 4648 proto tcp": true,
		"ufw allow from 10.8.0.0/24 to any port 4648 proto udp": true,
		"ufw allow 9100/tcp": false,
		"ufw allow from 10.9.0.0/24 to any port 4647 proto tcp": false,
	} {
		for _, active := range []bool{true, false} {
			for _, deny := range []bool{true, false} {
				s.DefaultDeny = deny
				c := refusing(ufwFake(active, ""), refused)
				res, err := Configure(c, s)
				if !needed || !deny {
					if err != nil || active && !strings.Contains(strings.Join(res.Warnings, "\n"), refused) {
						t.Errorf("%s, active %t, default_deny %t: %+v, err %v", refused, active, deny, res, err)
					}
					continue
				}
				if err == nil || !strings.HasPrefix(err.Error(), "default_deny: ") || !strings.Contains(err.Error(), refused) {
					t.Errorf("%s, active %t: %+v, err %v", refused, active, res, err)
				}
				for _, cmd := range []string{"ufw default", "ufw --force enable", "ufw delete"} {
					if got := c.CommandsWithPrefix(cmd); len(got) != 0 {
						t.Errorf("%s, active %t: %q ran after the refused rule", refused, active, got)
					}
				}
			}
		}
	}
}

// The rules of bridge mode name the bridge of the client: "nomad" unless the
// spec names another. The rules an earlier version made for cni0 are
// removed, after the new ones are there.
func TestBridgeRules(t *testing.T) {
	spec := Spec{Ports: ports, Client: true, OpenEphemeral: true, ClusterCIDRs: []string{"10.8.0.0/24"}}

	t.Run("ufw replaces the cni0 rules", func(t *testing.T) {
		c := ufwFake(true, `Added user rules (see 'ufw status' for running firewall):
ufw route allow out on cni0 from 10.8.0.0/24 comment 'norca:fwd:10.8.0.0/24'
ufw route allow in on cni0 comment 'norca:cni-egress'`)
		if _, err := Configure(c, spec); err != nil {
			t.Fatal(err)
		}
		cmds := strings.Join(c.Commands, "\n")
		add := strings.Index(cmds, "ufw route allow out on nomad from 10.8.0.0/24 comment 'norca:fwd:10.8.0.0/24'")
		del := strings.Index(cmds, "ufw route delete allow out on cni0 from 10.8.0.0/24")
		if add < 0 || del < add {
			t.Fatalf("expected the rule of nomad before the rule of cni0 is deleted:\n%s", cmds)
		}
		for _, want := range []string{"ufw route allow in on nomad comment 'norca:cni-egress'", "ufw route delete allow in on cni0"} {
			if !strings.Contains(cmds, want) {
				t.Fatalf("missing %q:\n%s", want, cmds)
			}
		}
	})

	t.Run("ufw with a bridge of another name", func(t *testing.T) {
		c := ufwFake(true, "")
		named := spec
		named.Bridge = "br-alloc"
		if _, err := Configure(c, named); err != nil {
			t.Fatal(err)
		}
		cmds := strings.Join(c.Commands, "\n")
		for _, want := range []string{"ufw route allow out on br-alloc from 10.8.0.0/24", "ufw route allow in on br-alloc"} {
			if !strings.Contains(cmds, want) {
				t.Fatalf("missing %q:\n%s", want, cmds)
			}
		}
	})

	t.Run("iptables replaces the cni0 rules", func(t *testing.T) {
		c := connector.NewFakeConnector()
		c.Handler = func(cmd string) (string, error, bool) {
			switch {
			case strings.HasPrefix(cmd, "command -v ufw"), strings.HasPrefix(cmd, "command -v firewall-cmd"), strings.HasPrefix(cmd, "command -v nft"):
				return "", errors.New("not found"), true
			case cmd == "iptables -S FORWARD":
				return "-P FORWARD DROP\n" +
					"-A FORWARD -i cni0 -m comment --comment norca:cni-egress -j ACCEPT\n" +
					"-A FORWARD -s 10.8.0.0/24 -o cni0 -m comment --comment norca:fwd:10.8.0.0/24 -j ACCEPT\n" +
					"-A FORWARD -s 10.8.0.0/24 -o nomad -m comment --comment norca:fwd:10.8.0.0/24 -j ACCEPT", nil, true
			}
			return "", nil, true
		}
		if _, err := Configure(c, spec); err != nil {
			t.Fatal(err)
		}
		cmds := strings.Join(c.Commands, "\n")
		for _, want := range []string{
			"iptables -I FORWARD -o nomad -s 10.8.0.0/24 -m comment --comment norca:fwd:10.8.0.0/24 -j ACCEPT",
			"iptables -I FORWARD -i nomad -m comment --comment norca:cni-egress -j ACCEPT",
			"iptables -D FORWARD -i cni0 -m comment --comment norca:cni-egress -j ACCEPT",
			"iptables -D FORWARD -s 10.8.0.0/24 -o cni0 -m comment --comment norca:fwd:10.8.0.0/24 -j ACCEPT",
		} {
			if !strings.Contains(cmds, want) {
				t.Fatalf("missing %q:\n%s", want, cmds)
			}
		}
		if strings.Contains(cmds, "iptables -D FORWARD -s 10.8.0.0/24 -o nomad") {
			t.Fatalf("removed the rule of the bridge of the client:\n%s", cmds)
		}
	})

	t.Run("firewalld trusts the bridge of the client", func(t *testing.T) {
		c := connector.NewFakeConnector()
		c.Handler = func(cmd string) (string, error, bool) {
			switch {
			case strings.HasPrefix(cmd, "command -v ufw"):
				return "", errors.New("not found"), true
			case strings.HasPrefix(cmd, "command -v firewall-cmd"):
				return "running", nil, true
			}
			return "", nil, true
		}
		if _, err := Configure(c, spec); err != nil {
			t.Fatal(err)
		}
		cmds := strings.Join(c.Commands, "\n")
		for _, want := range []string{
			"firewall-cmd --permanent --zone=trusted --add-interface=nomad",
			"firewall-cmd --permanent --zone=trusted --remove-interface=cni0",
		} {
			if !strings.Contains(cmds, want) {
				t.Fatalf("missing %q:\n%s", want, cmds)
			}
		}
		if strings.Contains(cmds, "--add-interface=cni0") {
			t.Fatalf("cni0 put into the trusted zone:\n%s", cmds)
		}
	})
}

// DEFAULT_FORWARD_POLICY=ACCEPT is named, but not as the way to limit bridge
// mode: the client's CNI chain accepts forwarded traffic to the bridge before
// any ufw chain, whatever the policy.
func TestUFWForwardPolicyWarning(t *testing.T) {
	c := ufwFake(true, "")
	base := c.Handler
	c.Handler = func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "grep -s '^DEFAULT_FORWARD_POLICY=' /etc/default/ufw") {
			return `DEFAULT_FORWARD_POLICY="ACCEPT"`, nil, true
		}
		return base(cmd)
	}
	res, err := Configure(c, Spec{Ports: ports, Server: true})
	if err != nil {
		t.Fatal(err)
	}
	w := strings.Join(res.Warnings, "\n")
	if !strings.Contains(w, "DEFAULT_FORWARD_POLICY is ACCEPT") || !strings.Contains(w, "set it back to DROP") ||
		strings.Contains(w, "to apply ephemeral_cidrs to bridge mode") {
		t.Fatalf("warnings %q", res.Warnings)
	}
}

func TestDefaultDenyNeedsUFWOrFirewalld(t *testing.T) {
	c := connector.NewFakeConnector()
	c.Failures["command -v"] = errors.New("not found")
	if _, err := Configure(c, Spec{Ports: ports, Server: true, DefaultDeny: true}); err == nil || !strings.Contains(err.Error(), "ufw") {
		t.Fatalf("expected an error, got %v", err)
	}
}

func TestIPTablesTaggedRulesAndWarning(t *testing.T) {
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "command -v ufw"), strings.HasPrefix(cmd, "command -v firewall-cmd"), strings.HasPrefix(cmd, "command -v nft"):
			return "", errors.New("not found"), true
		case cmd == "iptables -S INPUT":
			return "-P INPUT ACCEPT\n-A INPUT -s 10.9.0.0/24 -p tcp -m tcp --dport 4647 -m comment --comment norca:4647/tcp:10.9.0.0/24 -j ACCEPT", nil, true
		case cmd == "iptables -S INPUT | head -1":
			return "-P INPUT ACCEPT", nil, true
		}
		return "", nil, true
	}
	res, err := Configure(c, Spec{Ports: ports, Server: true, ClusterCIDRs: []string{"10.8.0.0/24"}})
	if err != nil || res.Backend != "iptables" {
		t.Fatalf("res=%v err=%v", res, err)
	}
	cmds := strings.Join(c.Commands, "\n")
	if !strings.Contains(cmds, "iptables -I INPUT -s 10.8.0.0/24 -p tcp --dport 4647 -m comment --comment norca:4647/tcp:10.8.0.0/24 -j ACCEPT") {
		t.Fatalf("missing restricted rule:\n%s", cmds)
	}
	if !strings.Contains(cmds, "iptables -D INPUT -s 10.9.0.0/24 -p tcp -m tcp --dport 4647 -m comment --comment norca:4647/tcp:10.9.0.0/24 -j ACCEPT") {
		t.Fatalf("stale rule not removed:\n%s", cmds)
	}
	if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, " "), "INPUT policy is ACCEPT") {
		t.Fatalf("expected the ACCEPT policy warning, got %v", res.Warnings)
	}
}

// The iptables fallback puts an IPv6 source into ip6tables, a rule for any
// source into both, and removes stale rules of both.
func TestIPTablesIPv6(t *testing.T) {
	handler := func(ip6tables bool) func(cmd string) (string, error, bool) {
		return func(cmd string) (string, error, bool) {
			switch {
			case strings.HasPrefix(cmd, "command -v ufw"), strings.HasPrefix(cmd, "command -v firewall-cmd"), strings.HasPrefix(cmd, "command -v nft"):
				return "", errors.New("not found"), true
			case strings.HasPrefix(cmd, "command -v ip6tables"):
				if !ip6tables {
					return "", errors.New("not found"), true
				}
			case cmd == "ip6tables -S INPUT":
				return "-P INPUT ACCEPT\n-A INPUT -s 2001:db8:9::/48 -p tcp -m tcp --dport 4647 -m comment --comment norca:4647/tcp:2001:db8:9::/48 -j ACCEPT", nil, true
			}
			return "", nil, true
		}
	}
	s := Spec{Ports: ports, Server: true, ClusterCIDRs: []string{"10.8.0.0/24", "2001:db8::/32"}}

	c := connector.NewFakeConnector()
	c.Handler = handler(true)
	res, err := Configure(c, s)
	if err != nil {
		t.Fatal(err)
	}
	var v4, v6 []string
	for _, cmd := range c.Commands {
		switch {
		case strings.HasPrefix(cmd, "iptables -C"):
			v4 = append(v4, cmd)
		case strings.HasPrefix(cmd, "ip6tables -C"):
			v6 = append(v6, cmd)
		}
	}
	all4, all6 := strings.Join(v4, "\n"), strings.Join(v6, "\n")
	if strings.Contains(all4, "2001:db8") || strings.Contains(all6, "10.8.0.0") {
		t.Fatalf("a rule in the wrong family:\niptables:\n%s\nip6tables:\n%s", all4, all6)
	}
	for _, want := range []string{
		"ip6tables -I INPUT -s 2001:db8::/32 -p tcp --dport 4647 -m comment --comment norca:4647/tcp:2001:db8::/32 -j ACCEPT",
		"ip6tables -I INPUT -p tcp --dport 4646 -m comment --comment norca:4646/tcp:any -j ACCEPT",
	} {
		if !strings.Contains(all6, want) {
			t.Fatalf("missing %q:\n%s", want, all6)
		}
	}
	for _, want := range []string{
		"iptables -I INPUT -s 10.8.0.0/24 -p tcp --dport 4647",
		"iptables -I INPUT -p tcp --dport 4646 -m comment --comment norca:4646/tcp:any -j ACCEPT",
	} {
		if !strings.Contains(all4, want) {
			t.Fatalf("missing %q:\n%s", want, all4)
		}
	}
	cmds := strings.Join(c.Commands, "\n")
	if !strings.Contains(cmds, "ip6tables -D INPUT -s 2001:db8:9::/48 -p tcp -m tcp --dport 4647 -m comment --comment norca:4647/tcp:2001:db8:9::/48 -j ACCEPT") {
		t.Fatalf("stale IPv6 rule not removed:\n%s", cmds)
	}
	if strings.Contains(strings.Join(res.Warnings, " "), "ip6tables") {
		t.Fatalf("warnings: %v", res.Warnings)
	}

	// Without ip6tables: no IPv6 rule, a warning.
	c = connector.NewFakeConnector()
	c.Handler = handler(false)
	res, err = Configure(c, s)
	if err != nil {
		t.Fatal(err)
	}
	if cmds := strings.Join(c.Commands, "\n"); strings.Contains(cmds, "2001:db8::/32") {
		t.Fatalf("an IPv6 rule without ip6tables:\n%s", cmds)
	}
	if !strings.Contains(strings.Join(res.Warnings, " "), "ip6tables") {
		t.Fatalf("no warning about ip6tables: %v", res.Warnings)
	}
}

// A node with ip6tables but without IPv6 (ipv6.disable=1) gets no IPv6
// rules: ip6tables fails there, and every rule would warn on every apply
// (review of fix/review-2026-12-01, B8).
func TestIPTablesWithoutIPv6InTheKernel(t *testing.T) {
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "command -v ufw"), strings.HasPrefix(cmd, "command -v firewall-cmd"), strings.HasPrefix(cmd, "command -v nft"):
			return "", errors.New("not found"), true
		case strings.HasPrefix(cmd, "ip6tables"):
			return "ip6tables v1.8.9 (nf_tables): can't initialize ip6tables table `filter': Address family not supported by protocol",
				errors.New("exit status 3"), true
		}
		return "", nil, true
	}
	s := Spec{Ports: ports, Server: true, ClusterCIDRs: []string{"10.8.0.0/24", "2001:db8::/32"}}
	res, err := Configure(c, s)
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range c.Commands {
		if strings.HasPrefix(cmd, "ip6tables -C") || strings.HasPrefix(cmd, "ip6tables -D") {
			t.Fatalf("an IPv6 rule on a node without IPv6: %s", cmd)
		}
	}
	warnings := strings.Join(res.Warnings, "\n")
	if strings.Count(warnings, "ip6tables") != 1 || !strings.Contains(warnings, "2001:db8::/32") {
		t.Fatalf("want one warning about the IPv6 rules, got:\n%s", warnings)
	}
}

func TestFirewalldRichRules(t *testing.T) {
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "command -v ufw"):
			return "", errors.New("not found"), true
		case strings.HasPrefix(cmd, "command -v firewall-cmd"):
			return "running", nil, true
		case cmd == "firewall-cmd --permanent --list-ports":
			return "22/tcp 4647/tcp 20000-32000/tcp", nil, true
		}
		return "", nil, true
	}
	if _, err := Configure(c, Spec{Ports: ports, Server: true, ClusterCIDRs: []string{"10.8.0.0/24"}}); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.Commands, "\n")
	for _, want := range []string{
		`--add-rich-rule='rule family="ipv4" source address="10.8.0.0/24" port port="4647" protocol="tcp" accept'`,
		"firewall-cmd --permanent --remove-port=4647/tcp",
		"firewall-cmd --permanent --remove-port=20000-32000/tcp",
	} {
		if !strings.Contains(cmds, want) {
			t.Fatalf("missing %q:\n%s", want, cmds)
		}
	}
	if strings.Contains(cmds, "--remove-port=22/tcp") {
		t.Fatal("removed a port the deployer does not own")
	}
}

func TestExtraPorts(t *testing.T) {
	s := Spec{Ports: ports, Client: true, Extra: []Extra{
		{Port: "4222", Proto: "tcp", Sources: []string{"10.8.0.0/24"}},
		{Port: "7422:7423", Proto: "udp"},
	}}
	var ids []string
	for _, r := range s.Rules() {
		ids = append(ids, r.ID())
	}
	if got := strings.Join(ids, " "); got != "norca:4222/tcp:10.8.0.0/24 norca:7422:7423/udp:any" {
		t.Fatalf("rules: %s", got)
	}
}

// Containers on docker0 ask the DNS stub of the host (consul.dns_forwarding
// with docker): 53 over UDP and TCP from the docker0 subnet only.
func TestHostDNSRules(t *testing.T) {
	s := Spec{Ports: ports, HostDNSSources: []string{"172.17.0.0/16"}}
	var ids []string
	for _, r := range s.Rules() {
		ids = append(ids, r.ID())
	}
	if got := strings.Join(ids, " "); got != "norca:53/udp:172.17.0.0/16 norca:53/tcp:172.17.0.0/16" {
		t.Fatalf("rules: %s", got)
	}
	// Never from any source.
	if r := (Spec{Ports: ports}).Rules(); len(r) != 0 {
		t.Fatalf("rules without sources: %v", r)
	}

	// ufw: added with their identifiers; a rule of an earlier docker0
	// subnet goes.
	added := `Added user rules (see 'ufw status' for running firewall):
ufw allow from 172.18.0.0/16 to any port 53 proto udp comment 'norca:53/udp:172.18.0.0/16'`
	c := ufwFake(true, added)
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.Commands, "\n")
	for _, want := range []string{
		"ufw allow from 172.17.0.0/16 to any port 53 proto udp comment 'norca:53/udp:172.17.0.0/16'",
		"ufw allow from 172.17.0.0/16 to any port 53 proto tcp comment 'norca:53/tcp:172.17.0.0/16'",
		"ufw delete allow from 172.18.0.0/16 to any port 53 proto udp",
	} {
		if !strings.Contains(cmds, want) {
			t.Errorf("missing %q:\n%s", want, cmds)
		}
	}
}

func TestCustomDynamicRange(t *testing.T) {
	s := Spec{Ports: ports, Client: true, OpenEphemeral: true, DynamicMin: 21000, DynamicMax: 29000}
	if r := s.Rules(); r[0].ID() != "norca:21000:29000/tcp:any" {
		t.Fatalf("rules: %v", r)
	}
}

func TestRulesBusPorts(t *testing.T) {
	// Servers open the bus ports to the cluster; clients don't.
	p := ports
	p.Bus, p.BusCluster = 4649, 4650
	s := Spec{Ports: p, Server: true, ClusterCIDRs: []string{"10.8.0.0/24"}}
	var ids []string
	for _, r := range s.Rules() {
		ids = append(ids, r.ID())
	}
	got := strings.Join(ids, " ")
	for _, want := range []string{"norca:4649/tcp:10.8.0.0/24", "norca:4650/tcp:10.8.0.0/24"} {
		if !strings.Contains(got, want) {
			t.Fatalf("rules %s lack %s", got, want)
		}
	}
	s = Spec{Ports: p, Client: true, ClusterCIDRs: []string{"10.8.0.0/24"}}
	for _, r := range s.Rules() {
		if r.Port == "4649" || r.Port == "4650" {
			t.Fatalf("client opens the bus port: %s", r.ID())
		}
	}
}

func TestRulesBusLeafNodePort(t *testing.T) {
	p := ports
	p.Bus, p.BusCluster, p.BusLeafNode = 4649, 4650, 4652
	ids := func(s Spec) string {
		var out []string
		for _, r := range s.Rules() {
			out = append(out, r.ID())
		}
		return strings.Join(out, " ")
	}
	// The leaf nodes come from outside: the API sources by default, or
	// their own.
	s := Spec{Ports: p, Server: true, LeafNodes: true, ClusterCIDRs: []string{"10.8.0.0/24"}, APICIDRs: []string{"192.0.2.0/24"}}
	if got := ids(s); !strings.Contains(got, "norca:4652/tcp:192.0.2.0/24") || strings.Contains(got, "norca:4652/tcp:10.8.0.0/24") {
		t.Fatalf("rules %s", got)
	}
	s.LeafNodeCIDRs = []string{"198.51.100.7/32"}
	if got := ids(s); !strings.Contains(got, "norca:4652/tcp:198.51.100.7/32") || strings.Contains(got, "norca:4652/tcp:192.0.2.0/24") {
		t.Fatalf("rules %s", got)
	}
	// Off, or on a client: no rule.
	s.LeafNodes = false
	if got := ids(s); strings.Contains(got, "4652") {
		t.Fatalf("rules %s", got)
	}
	s = Spec{Ports: p, Client: true, LeafNodes: true, ClusterCIDRs: []string{"10.8.0.0/24"}}
	if got := ids(s); strings.Contains(got, "4652") {
		t.Fatalf("client rules %s", got)
	}
}

// firewalld has no comments: the deployer records the ports and rich rules
// it added on the node, and removes the recorded ones the plan no longer
// names (an old extra port), never an SSH port.
func TestFirewalldRemovesRecordedPorts(t *testing.T) {
	oldRich := `rule family="ipv4" source address="10.8.0.0/24" port port="7000" protocol="tcp" accept`
	c := connector.NewFakeConnector()
	c.Files[FirewalldRecord] = []byte("port 22/tcp\nport 4222/tcp\nrich " + oldRich + "\n")
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "command -v ufw"):
			return "", errors.New("not found"), true
		case strings.HasPrefix(cmd, "command -v firewall-cmd"):
			return "running", nil, true
		case cmd == "firewall-cmd --permanent --list-ports":
			return "22/tcp 4222/tcp 8080/tcp", nil, true
		case cmd == "firewall-cmd --permanent --list-rich-rules":
			return oldRich, nil, true
		}
		return "", nil, false
	}
	s := Spec{Ports: ports, Server: true, SSHPorts: []int{22}, Extra: []Extra{{Port: "4223", Proto: "tcp"}}}
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(c.Commands, "\n")
	for _, want := range []string{
		"firewall-cmd --permanent --remove-port=4222/tcp",
		"firewall-cmd --permanent --remove-rich-rule='" + oldRich + "'",
	} {
		if !strings.Contains(cmds, want) {
			t.Fatalf("missing %q:\n%s", want, cmds)
		}
	}
	for _, keep := range []string{"--remove-port=22/tcp", "--remove-port=8080/tcp"} {
		if strings.Contains(cmds, keep) {
			t.Fatalf("removed a port that is not the deployer's to remove (%s):\n%s", keep, cmds)
		}
	}
	record := string(c.Files[FirewalldRecord])
	for _, want := range []string{"port 4646/tcp", "port 4223/tcp"} {
		if !strings.Contains(record, want) {
			t.Fatalf("record lacks %q:\n%s", want, record)
		}
	}
	if strings.Contains(record, "4222") || strings.Contains(record, "7000") {
		t.Fatalf("record keeps a removed entry:\n%s", record)
	}
}

// With firewalld, turning the leaf node listener off removes the rule an
// earlier plan made for its port.
func TestFirewalldRemovesLeafNodePort(t *testing.T) {
	rule := `rule family="ipv4" source address="192.0.2.0/24" port port="4652" protocol="tcp" accept`
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "command -v ufw"):
			return "", errors.New("not found"), true
		case strings.HasPrefix(cmd, "command -v firewall-cmd"):
			return "running", nil, true
		case cmd == "firewall-cmd --permanent --list-rich-rules":
			return rule, nil, true
		}
		return "", nil, true
	}
	p := ports
	p.BusLeafNode = 4652
	spec := Spec{Ports: p, Server: true, APICIDRs: []string{"192.0.2.0/24"}}
	if _, err := Configure(c, spec); err != nil {
		t.Fatal(err)
	}
	if cmds := strings.Join(c.Commands, "\n"); !strings.Contains(cmds, "--remove-rich-rule='"+rule+"'") {
		t.Fatalf("the rule of the leaf node port stays:\n%s", cmds)
	}

	// On: the rule is kept.
	c.Commands = nil
	spec.LeafNodes = true
	if _, err := Configure(c, spec); err != nil {
		t.Fatal(err)
	}
	if cmds := strings.Join(c.Commands, "\n"); strings.Contains(cmds, "--remove-rich-rule") {
		t.Fatalf("the rule of the leaf node port was removed:\n%s", cmds)
	}
}
