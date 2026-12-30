// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// nftSpec is a client and server with default_deny, IPv4 and IPv6
// sources, an extra UDP port and the DNS of docker0.
func nftSpec() Spec {
	return Spec{
		Ports: ports, Server: true, Client: true, OpenEphemeral: true, DefaultDeny: true, SSHPorts: []int{22, 2222},
		ClusterCIDRs: []string{"10.77.0.0/16", "fd00:77::/64"}, APICIDRs: []string{"10.77.1.0/24"},
		Extra:          []Extra{{Port: "4222:4223", Proto: "udp"}},
		HostDNSSources: []string{"172.17.0.0/16"},
	}
}

func TestRenderNFTables(t *testing.T) {
	got, err := RenderNFTables(nftSpec())
	if err != nil {
		t.Fatal(err)
	}
	want := `# Managed by norca-deployer. Do not edit: the deployer writes the table
# inet norca whole on every apply, and loads this file at boot.
table inet norca
delete table inet norca
table inet norca {
	chain input {
		type filter hook input priority filter; policy drop;
		iifname "lo" accept
		ct state established,related accept
		ct state invalid drop
		meta l4proto { icmp, icmpv6 } accept
		udp sport 67 udp dport 68 accept
		udp sport 547 udp dport 546 accept
		tcp dport 22 accept comment "norca:22/tcp:any"
		tcp dport 2222 accept comment "norca:2222/tcp:any"
		ip saddr 10.77.1.0/24 tcp dport 4646 accept comment "norca:4646/tcp:10.77.1.0/24"
		ip saddr 10.77.0.0/16 tcp dport 4647 accept comment "norca:4647/tcp:10.77.0.0/16"
		ip6 saddr fd00:77::/64 tcp dport 4647 accept comment "norca:4647/tcp:fd00:77::/64"
		ip saddr 10.77.0.0/16 tcp dport 4648 accept comment "norca:4648/tcp:10.77.0.0/16"
		ip6 saddr fd00:77::/64 tcp dport 4648 accept comment "norca:4648/tcp:fd00:77::/64"
		ip saddr 10.77.0.0/16 udp dport 4648 accept comment "norca:4648/udp:10.77.0.0/16"
		ip6 saddr fd00:77::/64 udp dport 4648 accept comment "norca:4648/udp:fd00:77::/64"
		ip saddr 10.77.0.0/16 tcp dport 20000-32000 accept comment "norca:20000:32000/tcp:10.77.0.0/16"
		ip6 saddr fd00:77::/64 tcp dport 20000-32000 accept comment "norca:20000:32000/tcp:fd00:77::/64"
		ip saddr 10.77.0.0/16 udp dport 20000-32000 accept comment "norca:20000:32000/udp:10.77.0.0/16"
		ip6 saddr fd00:77::/64 udp dport 20000-32000 accept comment "norca:20000:32000/udp:fd00:77::/64"
		udp dport 4222-4223 accept comment "norca:4222:4223/udp:any"
		ip saddr 172.17.0.0/16 udp dport 53 accept comment "norca:53/udp:172.17.0.0/16"
		ip saddr 172.17.0.0/16 tcp dport 53 accept comment "norca:53/tcp:172.17.0.0/16"
	}
	chain forward {
		type filter hook forward priority filter; policy accept;
		oifname "nomad" ct state established,related accept
		oifname "nomad" iifname "nomad" accept
		oifname "nomad" ip saddr 10.77.0.0/16 accept comment "norca:fwd:10.77.0.0/16"
		oifname "nomad" ip6 saddr fd00:77::/64 accept comment "norca:fwd:fd00:77::/64"
		oifname "nomad" meta l4proto udp ct original proto-dst 4222-4223 accept comment "norca:fwd:4222:4223/udp:any"
		oifname "nomad" ct state new drop
	}
}
`
	if got != want {
		t.Fatalf("RenderNFTables:\n%s\nwant:\n%s", got, want)
	}
}

// Without default_deny the policies stay accept and nothing is dropped; a
// server without client has no forward chain.
func TestRenderNFTablesWithoutDefaultDeny(t *testing.T) {
	s := nftSpec()
	s.DefaultDeny, s.Client = false, false
	got, err := RenderNFTables(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"drop", "chain forward", "dport 22 ", "ct state"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("%q in:\n%s", unwanted, got)
		}
	}
	if !strings.Contains(got, "policy accept;") || !strings.Contains(got, `tcp dport 4646 accept comment "norca:4646/tcp:10.77.1.0/24"`) {
		t.Errorf("ruleset:\n%s", got)
	}
}

// The bridge filter of the ufw and firewalld backends: the table inet norca
// with the forward chain only, which drops new connections into the bridge
// from other sources than those of bridge mode, with or without
// default_deny (the backend that loads it denies incoming traffic).
func TestRenderNFTablesBridgeFilter(t *testing.T) {
	want := `# Managed by norca-deployer. Do not edit: the deployer writes the table
# inet norca whole on every apply, and loads this file at boot.
# The filter of bridge mode only: ufw or firewalld filter the input side.
table inet norca
delete table inet norca
table inet norca {
	chain forward {
		type filter hook forward priority filter; policy accept;
		oifname "nomad" ct state established,related accept
		oifname "nomad" iifname "nomad" accept
		oifname "nomad" ip saddr 10.77.0.0/16 accept comment "norca:fwd:10.77.0.0/16"
		oifname "nomad" ip6 saddr fd00:77::/64 accept comment "norca:fwd:fd00:77::/64"
		oifname "nomad" meta l4proto udp ct original proto-dst 4222-4223 accept comment "norca:fwd:4222:4223/udp:any"
		oifname "nomad" ct state new drop
	}
}
`
	for _, deny := range []bool{true, false} {
		s := nftSpec()
		s.DefaultDeny = deny
		got, err := RenderNFTablesBridgeFilter(s)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("default_deny %t:\n%s\nwant:\n%s", deny, got, want)
		}
	}

	// The sources of ephemeral_cidrs, on a bridge of another name.
	s := nftSpec()
	s.Bridge, s.EphemeralCIDRs = "br-alloc", []string{"192.0.2.0/24"}
	got, err := RenderNFTablesBridgeFilter(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{`oifname "br-alloc" ip saddr 192.0.2.0/24 accept`, `oifname "br-alloc" ct state new drop`} {
		if !strings.Contains(got, w) {
			t.Errorf("no %q in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "10.77.0.0/16") {
		t.Errorf("a cluster CIDR in the filter of ephemeral_cidrs:\n%s", got)
	}
}

// The words of the bridge filter are checked as those of the whole table.
func TestRenderNFTablesBridgeFilterRefusesOtherWords(t *testing.T) {
	for name, mutate := range map[string]func(s *Spec){
		"source": func(s *Spec) { s.EphemeralCIDRs = []string{`10.0.0.0/8 accept; }`} },
		"bridge": func(s *Spec) { s.Bridge = `nomad" accept` },
	} {
		t.Run(name, func(t *testing.T) {
			s := nftSpec()
			mutate(&s)
			if _, err := RenderNFTablesBridgeFilter(s); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// A value of the plan that is no word of a rule is refused, not written.
func TestRenderNFTablesRefusesOtherWords(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(s *Spec)
	}{
		{name: "source", mutate: func(s *Spec) { s.ClusterCIDRs = []string{`10.0.0.0/8 accept; }`} }},
		{name: "port", mutate: func(s *Spec) { s.Extra = []Extra{{Port: "1-2", Proto: "tcp"}} }},
		{name: "protocol", mutate: func(s *Spec) { s.Extra = []Extra{{Port: "1", Proto: "sctp"}} }},
		{name: "bridge", mutate: func(s *Spec) { s.Bridge = `nomad" accept` }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := nftSpec()
			tt.mutate(&s)
			if _, err := RenderNFTables(s); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// nftNode is a fake node: which firewall tools it has, whether ufw is
// active and firewalld runs, systemd (or OpenRC), and whether nft -f fails.
type nftNode struct {
	tools          []string
	ufwActive      bool
	firewalldOn    bool
	noSystemd      bool
	openrc         bool
	nftFails       bool
	removeAnswered string
	// ufwVerbose is the output of ufw status verbose.
	ufwVerbose string
}

func (n nftNode) fake() *connector.FakeConnector {
	c := connector.NewFakeConnector()
	has := func(tool string) bool { return slices.Contains(n.tools, tool) }
	c.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "command -v ufw >/dev/null && ufw status"):
			if has("ufw") && n.ufwActive {
				return "Status: active", nil, true
			}
			return "Status: inactive", nil, true
		case strings.HasPrefix(cmd, "command -v firewall-cmd >/dev/null && firewall-cmd --state"):
			if has("firewall-cmd") && n.firewalldOn {
				return "running", nil, true
			}
			return "", errors.New("not running"), true
		case strings.HasPrefix(cmd, "command -v "):
			tool := strings.Fields(cmd)[2]
			if !has(tool) {
				return "", errors.New("not found"), true
			}
			return "/usr/sbin/" + tool + "\n", nil, true
		case strings.HasPrefix(cmd, "nft -f "):
			if n.nftFails {
				return "Error: syntax error", errors.New("exit status 1"), true
			}
			return "", nil, true
		case strings.HasPrefix(cmd, "[ -d /run/systemd/system ]"):
			if n.noSystemd {
				return "", errors.New("exit status 1"), true
			}
			return "", nil, true
		case strings.HasPrefix(cmd, "[ -d /run/openrc ]"):
			if !n.openrc {
				return "", errors.New("exit status 1"), true
			}
			return "", nil, true
		case strings.HasPrefix(cmd, "if command -v nft >/dev/null 2>&1 && nft list table"):
			return n.removeAnswered, nil, true
		case cmd == "ufw status verbose":
			return n.ufwVerbose, nil, true
		}
		return "", nil, true
	}
	return c
}

// The chooser: an active ufw, a running firewalld, nft, with default_deny an
// installed ufw, iptables, none.
func TestChooseBackend(t *testing.T) {
	tests := []struct {
		name    string
		node    nftNode
		deny    bool
		backend string
		err     string
	}{
		{name: "active ufw first", node: nftNode{tools: []string{"ufw", "firewall-cmd", "nft", "iptables"}, ufwActive: true, firewalldOn: true}, backend: "ufw"},
		{name: "running firewalld", node: nftNode{tools: []string{"ufw", "firewall-cmd", "nft", "iptables"}, firewalldOn: true}, backend: "firewalld"},
		{name: "nft before iptables", node: nftNode{tools: []string{"nft", "iptables"}}, backend: "nftables"},
		{name: "nft before an inactive ufw with default_deny", node: nftNode{tools: []string{"ufw", "nft", "iptables"}}, deny: true, backend: "nftables"},
		{name: "an inactive ufw without nft with default_deny", node: nftNode{tools: []string{"ufw", "iptables"}}, deny: true, backend: "ufw"},
		{name: "iptables", node: nftNode{tools: []string{"ufw", "iptables"}}, backend: "iptables"},
		{name: "default_deny with iptables only", node: nftNode{tools: []string{"iptables"}}, deny: true, err: "default_deny needs nftables (nft), ufw or a running firewalld"},
		{name: "none", node: nftNode{}, backend: "none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Spec{Ports: ports, Server: true, DefaultDeny: tt.deny}
			res, err := Configure(tt.node.fake(), s)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil || res.Backend != tt.backend {
				t.Fatalf("backend %v, %v; want %s", res, err, tt.backend)
			}
		})
	}
}

// The ruleset is written, loaded with nft -f and loaded again at boot by
// the unit, which is enabled once; a second apply loads the same file and
// changes nothing else.
func TestNFTablesApply(t *testing.T) {
	c := nftNode{tools: []string{"nft", "iptables"}}.fake()
	s := nftSpec()
	res, err := Configure(c, s)
	if err != nil || res.Backend != "nftables" {
		t.Fatalf("%v %v", res, err)
	}
	want, _ := RenderNFTables(withDetectedSSH(s))
	if got := string(c.Files[NFTRulesetPath]); got != want {
		t.Fatalf("ruleset:\n%s", got)
	}
	unit := string(c.Files[NFTUnitPath])
	// After the firewalls whose start may replace the ruleset: the table is
	// loaded last (After= orders only, it pulls none of them in).
	if !strings.Contains(unit, "ExecStart=/usr/sbin/nft -f "+NFTRulesetPath) || !strings.Contains(unit, "WantedBy=sysinit.target") ||
		!strings.Contains(unit, "\nAfter=nftables.service firewalld.service ufw.service\n") || !strings.Contains(unit, "\nWants=network-pre.target\n") {
		t.Fatalf("unit:\n%s", unit)
	}
	cmds := strings.Join(c.Commands, "\n")
	for _, w := range []string{"nft -f " + NFTRulesetPath, "systemctl daemon-reload", "systemctl is-enabled --quiet norca-nftables.service || systemctl enable --quiet norca-nftables.service"} {
		if !strings.Contains(cmds, w) {
			t.Errorf("no %q in:\n%s", w, cmds)
		}
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings with default_deny: %q", res.Warnings)
	}

	c.Commands = nil
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	cmds = strings.Join(c.Commands, "\n")
	if !strings.Contains(cmds, "nft -f "+NFTRulesetPath) || strings.Contains(cmds, "daemon-reload") || strings.Contains(cmds, "nft delete") {
		t.Fatalf("second apply:\n%s", cmds)
	}
	if again, _ := RenderNFTables(withDetectedSSH(s)); string(c.Files[NFTRulesetPath]) != again {
		t.Fatal("the ruleset of the second apply differs")
	}
}

// withDetectedSSH is the spec as Configure completes it on the fake node
// (no ss: no detected port).
func withDetectedSSH(s Spec) Spec {
	s.SSHPorts = mergePorts(s.SSHPorts, nil)
	return s
}

// A ruleset nft refuses fails the node with default_deny and is a warning
// without it; without systemd and OpenRC the file is not loaded at boot
// (warning); without default_deny the accept policy is named.
func TestNFTablesFailuresAndWarnings(t *testing.T) {
	s := nftSpec()
	if _, err := Configure(nftNode{tools: []string{"nft"}, nftFails: true}.fake(), s); err == nil || !strings.Contains(err.Error(), "default_deny: nft -f") {
		t.Fatalf("default_deny with a failed nft: %v", err)
	}
	s.DefaultDeny = false
	res, err := Configure(nftNode{tools: []string{"nft"}, nftFails: true}.fake(), s)
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "Error: syntax error") {
		t.Fatalf("%v %v", res, err)
	}
	res, err = Configure(nftNode{tools: []string{"nft"}, noSystemd: true}.fake(), s)
	if err != nil || !strings.Contains(strings.Join(res.Warnings, "\n"), "neither systemd nor OpenRC runs") ||
		!strings.Contains(strings.Join(res.Warnings, "\n"), "policy of the nftables table inet norca is accept") {
		t.Fatalf("%v %v", res, err)
	}
}

// On an OpenRC host (Alpine) a service of the boot runlevel loads the
// table at boot, after the nftables service of Alpine (whose ruleset may
// flush) and before the network; the nftables service itself is not
// enabled. A second apply writes nothing new.
func TestNFTablesOpenRC(t *testing.T) {
	c := nftNode{tools: []string{"nft"}, noSystemd: true, openrc: true}.fake()
	s := nftSpec()
	res, err := Configure(c, s)
	if err != nil || res.Backend != "nftables" || len(res.Warnings) != 0 {
		t.Fatalf("%v %v", res, err)
	}
	script := string(c.Files[NFTInitScriptPath])
	for _, w := range []string{"#!/sbin/openrc-run\n", "after nftables iptables ip6tables firewalld ufw\n", "before net\n",
		"/usr/sbin/nft -f " + NFTRulesetPath + "\n"} {
		if !strings.Contains(script, w) {
			t.Errorf("no %q in the service:\n%s", w, script)
		}
	}
	if c.Modes[NFTInitScriptPath] != 0o755 {
		t.Errorf("mode of the service %o", c.Modes[NFTInitScriptPath])
	}
	enable := "[ -e /etc/runlevels/boot/norca-nftables ] || rc-update add norca-nftables boot >/dev/null"
	cmds := strings.Join(c.Commands, "\n")
	if !strings.Contains(cmds, enable) || strings.Contains(cmds, "systemctl enable") || strings.Contains(cmds, "rc-update add nftables") {
		t.Fatalf("commands:\n%s", cmds)
	}
	c.Commands = nil
	if _, err := Configure(c, s); err != nil {
		t.Fatal(err)
	}
	if again := strings.Join(c.Commands, "\n"); !strings.Contains(again, enable) || !strings.Contains(again, "nft -f "+NFTRulesetPath) {
		t.Fatalf("second apply:\n%s", again)
	}
	if !strings.Contains(RemoveNFTablesCommand, "rc-update del norca-nftables boot") || !strings.Contains(RemoveNFTablesCommand, "rm -f "+NFTInitScriptPath) {
		t.Fatalf("the removal leaves the OpenRC service:\n%s", RemoveNFTablesCommand)
	}
}

// Another backend removes the table of an earlier nftables apply: its
// policy drop would still filter what ufw lets in.
func TestNFTablesRemovedByAnotherBackend(t *testing.T) {
	c := nftNode{tools: []string{"ufw", "nft"}, ufwActive: true, removeAnswered: "removed\nremoved\n"}.fake()
	res, err := Configure(c, Spec{Ports: ports, Server: true})
	if err != nil || res.Backend != "ufw" {
		t.Fatalf("%v %v", res, err)
	}
	if len(c.CommandsWithPrefix("if command -v nft >/dev/null 2>&1 && nft list table inet norca")) != 1 ||
		!strings.Contains(strings.Join(res.Warnings, "\n"), "of an earlier apply was removed: ufw filters the node now") {
		t.Fatalf("warnings %q, commands:\n%s", res.Warnings, strings.Join(c.Commands, "\n"))
	}
}

// bridgeSpec is a client with default_deny whose allocations take the
// cluster CIDR.
func bridgeSpec() Spec {
	return Spec{Ports: ports, Client: true, OpenEphemeral: true, DefaultDeny: true, SSHPorts: []int{22}, ClusterCIDRs: []string{"10.77.0.0/16"}}
}

const (
	ufwDenies  = "Status: active\nLogging: on (low)\nDefault: deny (incoming), allow (outgoing), deny (routed)\n"
	ufwAllows  = "Status: active\nLogging: on (low)\nDefault: allow (incoming), allow (outgoing), deny (routed)\n"
	ufwRejects = "Status: active\nLogging: on (low)\nDefault: reject (incoming), allow (outgoing), disabled (routed)\n"
)

// writeFails is a node on which writing one file fails.
type writeFails struct {
	*connector.FakeConnector
	path string
}

func (w writeFails) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	if dest == w.path {
		return errors.New("disk full")
	}
	return w.FakeConnector.CopyFile(src, dest, mode)
}

// removed counts the runs of RemoveNFTablesCommand.
func removed(c *connector.FakeConnector) int {
	return len(c.CommandsWithPrefix("if command -v nft >/dev/null 2>&1 && nft list table inet norca"))
}

// With ufw or firewalld denying incoming traffic, a node with nft loads the
// bridge filter: the forward chain of the table inet norca, no input chain,
// loaded with nft -f and at boot by the unit. The client's CNI chain accepts
// every source into the bridge before the forward rules of ufw and firewalld
// are looked at; the drop of this table is final.
func TestBridgeFilterWithUFWAndFirewalld(t *testing.T) {
	tests := []struct {
		name    string
		node    nftNode
		deny    bool
		backend string
	}{
		{name: "ufw with default_deny", node: nftNode{tools: []string{"ufw", "nft"}, ufwActive: true}, deny: true, backend: "ufw"},
		{name: "ufw denying incoming without default_deny", node: nftNode{tools: []string{"ufw", "nft"}, ufwActive: true, ufwVerbose: ufwDenies}, backend: "ufw"},
		{name: "ufw rejecting incoming without default_deny", node: nftNode{tools: []string{"ufw", "nft"}, ufwActive: true, ufwVerbose: ufwRejects}, backend: "ufw"},
		{name: "firewalld", node: nftNode{tools: []string{"firewall-cmd", "nft"}, firewalldOn: true}, backend: "firewalld"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.node.fake()
			s := bridgeSpec()
			s.DefaultDeny = tt.deny
			res, err := Configure(c, s)
			if err != nil || res.Backend != tt.backend {
				t.Fatalf("%v %v", res, err)
			}
			want, err := RenderNFTablesBridgeFilter(s)
			if err != nil {
				t.Fatal(err)
			}
			got := string(c.Files[NFTRulesetPath])
			if got != want {
				t.Fatalf("ruleset:\n%s\nwant:\n%s", got, want)
			}
			if strings.Contains(got, "chain input") || !strings.Contains(got, `oifname "nomad" ip saddr 10.77.0.0/16 accept`) ||
				!strings.Contains(got, `oifname "nomad" ct state new drop`) {
				t.Fatalf("ruleset:\n%s", got)
			}
			cmds := strings.Join(c.Commands, "\n")
			for _, w := range []string{"nft -f " + NFTRulesetPath, "systemctl is-enabled --quiet norca-nftables.service || systemctl enable --quiet norca-nftables.service"} {
				if !strings.Contains(cmds, w) {
					t.Errorf("no %q in:\n%s", w, cmds)
				}
			}
			if !strings.Contains(string(c.Files[NFTUnitPath]), "ExecStart=/usr/sbin/nft -f "+NFTRulesetPath) {
				t.Errorf("unit:\n%s", c.Files[NFTUnitPath])
			}
			if removed(c) != 0 {
				t.Errorf("the table was removed after it was loaded:\n%s", cmds)
			}
			if w := strings.Join(res.Warnings, "\n"); strings.Contains(w, "bridge mode") || strings.Contains(w, "inet norca") {
				t.Errorf("warnings: %q", res.Warnings)
			}
		})
	}
}

// With default_deny a client whose allocation ports the plan does not open has the
// filter too, as with nftables: no source comes in but those of extra_ports, to
// their port.
func TestBridgeFilterClosesBridgeMode(t *testing.T) {
	const drop = `oifname "nomad" ct state new drop`
	extra := Extra{Port: "4222", Proto: "tcp", Sources: []string{"10.8.0.0/24"}}
	const extraRule = `oifname "nomad" ip saddr 10.8.0.0/24 meta l4proto tcp ct original proto-dst 4222 accept`
	for name, node := range map[string]nftNode{
		"active ufw": {tools: []string{"ufw", "nft"}, ufwActive: true},
		"firewalld":  {tools: []string{"firewall-cmd", "nft"}, firewalldOn: true},
	} {
		for extraName, list := range map[string][]Extra{"no extra port": nil, "an extra port": {extra}} {
			t.Run(name+", "+extraName, func(t *testing.T) {
				c := node.fake()
				s := bridgeSpec()
				s.OpenEphemeral, s.Extra = false, list
				res, err := Configure(c, s)
				if err != nil {
					t.Fatal(err)
				}
				got := string(c.Files[NFTRulesetPath])
				if strings.Contains(got, "chain input") || !strings.Contains(got, drop) || strings.Contains(got, "10.77.0.0/16") {
					t.Fatalf("ruleset:\n%s", got)
				}
				if i := strings.Index(got, extraRule); (i >= 0) != (list != nil) || i > strings.Index(got, drop) {
					t.Errorf("the rule of the extra port in:\n%s", got)
				}
				if len(c.CommandsWithPrefix("nft -f "+NFTRulesetPath)) != 1 || removed(c) != 0 {
					t.Errorf("commands:\n%s", strings.Join(c.Commands, "\n"))
				}
				if w := strings.Join(res.Warnings, "\n"); strings.Contains(w, "bridge mode") {
					t.Errorf("warnings: %q", res.Warnings)
				}
			})
		}
	}
}

// Without default_deny the rules stay as they are, and one warning says what is
// open although ufw or firewalld denies incoming traffic, and which key closes it.
func TestBridgeModeLeftOpen(t *testing.T) {
	ufw := nftNode{tools: []string{"ufw", "nft"}, ufwActive: true, ufwVerbose: ufwDenies}
	allowing := ufw
	allowing.ufwVerbose = ufwAllows
	for _, tt := range []struct {
		name   string
		node   nftNode
		mutate func(s *Spec)
		// program is the one of the warning; there is none when it is empty.
		program string
	}{
		{name: "ufw", node: ufw, program: "ufw"},
		{name: "ufw without nft", node: nftNode{tools: []string{"ufw"}, ufwActive: true, ufwVerbose: ufwDenies}, program: "ufw"},
		{name: "firewalld", node: nftNode{tools: []string{"firewall-cmd", "nft"}, firewalldOn: true}, program: "firewalld"},
		{name: "ufw that lets everything in", node: allowing},
		{name: "no client", node: ufw, mutate: func(s *Spec) { s.Client, s.Server = false, true }},
		{name: "iptables", node: nftNode{tools: []string{"iptables"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.node.fake()
			s := Spec{Ports: ports, Client: true, DynamicMin: 21000, DynamicMax: 22000}
			if tt.mutate != nil {
				tt.mutate(&s)
			}
			res, err := Configure(c, s)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := c.Files[NFTRulesetPath]; ok || removed(c) != 1 {
				t.Errorf("the rules are others:\n%s", strings.Join(c.Commands, "\n"))
			}
			var got []string
			for _, w := range res.Warnings {
				if strings.Contains(w, "bridge mode") {
					got = append(got, w)
				}
			}
			if tt.program == "" {
				if len(got) != 0 {
					t.Errorf("warnings %q", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("warnings %q", res.Warnings)
			}
			for _, want := range []string{"every source", "21000-22000", "static ports", tt.program, "tuning.firewall.default_deny"} {
				if !strings.Contains(got[0], want) {
					t.Errorf("no %q in %q", want, got[0])
				}
			}
		})
	}
}

// No bridge filter where it is not wanted: any source may reach bridge mode
// (no ephemeral_cidrs and no cluster_cidrs), the node runs no client, or ufw
// allows incoming traffic anyway. The table of an earlier apply is removed as
// before.
func TestBridgeFilterNotWanted(t *testing.T) {
	ufw := nftNode{tools: []string{"ufw", "nft"}, ufwActive: true}
	firewalld := nftNode{tools: []string{"firewall-cmd", "nft"}, firewalldOn: true}
	allowing := ufw
	allowing.ufwVerbose = ufwAllows
	tests := []struct {
		name   string
		node   nftNode
		mutate func(s *Spec)
	}{
		{name: "ufw, any source", node: ufw, mutate: func(s *Spec) { s.ClusterCIDRs = nil }},
		{name: "firewalld, any source", node: firewalld, mutate: func(s *Spec) { s.ClusterCIDRs = nil }},
		{name: "ufw, no client", node: ufw, mutate: func(s *Spec) { s.Client, s.Server = false, true }},
		{name: "ufw allowing incoming without default_deny", node: allowing, mutate: func(s *Spec) { s.DefaultDeny = false }},
		{name: "ufw without status without default_deny", node: ufw, mutate: func(s *Spec) { s.DefaultDeny = false }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.node.fake()
			s := bridgeSpec()
			tt.mutate(&s)
			res, err := Configure(c, s)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := c.Files[NFTRulesetPath]; ok || len(c.CommandsWithPrefix("nft -f")) != 0 {
				t.Fatalf("a table was loaded:\n%s", c.Files[NFTRulesetPath])
			}
			if removed(c) != 1 {
				t.Fatalf("the table of an earlier apply was not removed:\n%s", strings.Join(c.Commands, "\n"))
			}
			if w := strings.Join(res.Warnings, "\n"); strings.Contains(w, "bridge mode") {
				t.Errorf("warnings: %q", res.Warnings)
			}
		})
	}
}

// Without nft no table can filter bridge mode: a warning names the gap and
// the remedy, and the node does not fail.
func TestBridgeFilterWithoutNFT(t *testing.T) {
	for _, node := range []nftNode{
		{tools: []string{"ufw"}, ufwActive: true},
		{tools: []string{"ufw"}},
		{tools: []string{"firewall-cmd"}, firewalldOn: true},
	} {
		c := node.fake()
		res, err := Configure(c, bridgeSpec())
		if err != nil {
			t.Fatalf("%v: %v", node, err)
		}
		if _, ok := c.Files[NFTRulesetPath]; ok {
			t.Fatalf("%v: a ruleset without nft", node)
		}
		w := strings.Join(res.Warnings, "\n")
		for _, want := range []string{"no nft", "ephemeral_cidrs does not limit allocations in bridge mode", "install nftables with host_packages"} {
			if !strings.Contains(w, want) {
				t.Errorf("%s: no %q in the warnings %q", res.Backend, want, res.Warnings)
			}
		}

		// Where the plan opens no ports of the allocations it is default_deny that does not hold.
		s := bridgeSpec()
		s.OpenEphemeral = false
		if res, err = Configure(node.fake(), s); err != nil {
			t.Fatalf("%v: %v", node, err)
		}
		w = strings.Join(res.Warnings, "\n")
		if !strings.Contains(w, "no nft on the node: default_deny does not close allocations in bridge mode") || strings.Contains(w, "ephemeral_cidrs") {
			t.Errorf("%s: warnings %q", res.Backend, res.Warnings)
		}
	}
}

// A bridge filter nft refuses is a warning with the remedy, also with
// default_deny (ufw and firewalld filter the input side); the table of an
// earlier apply is removed, as its input chain would filter what the
// backend lets in.
func TestBridgeFilterLoadFails(t *testing.T) {
	c := nftNode{tools: []string{"ufw", "nft"}, ufwActive: true, nftFails: true}.fake()
	res, err := Configure(c, bridgeSpec())
	if err != nil {
		t.Fatal(err)
	}
	w := strings.Join(res.Warnings, "\n")
	for _, want := range []string{"nft -f " + NFTRulesetPath + " failed: Error: syntax error", "ephemeral_cidrs does not limit allocations in bridge mode"} {
		if !strings.Contains(w, want) {
			t.Errorf("no %q in the warnings %q", want, res.Warnings)
		}
	}
	// nft is there: installing it is no remedy.
	if strings.Contains(w, "install nftables") {
		t.Errorf("the warnings name installing nftables although nft is there: %q", res.Warnings)
	}
	if removed(c) != 1 {
		t.Fatalf("the table was not removed:\n%s", strings.Join(c.Commands, "\n"))
	}
	if strings.Contains(strings.Join(c.Commands, "\n"), "systemctl enable") {
		t.Fatal("the boot unit of a table that does not load was enabled")
	}
}

// A bridge filter that is loaded but whose boot unit cannot be written stays
// loaded: a warning says that it is not loaded at boot; the table is not
// removed.
func TestBridgeFilterBootSetupFails(t *testing.T) {
	fake := nftNode{tools: []string{"ufw", "nft"}, ufwActive: true}.fake()
	res, err := Configure(writeFails{fake, NFTUnitPath}, bridgeSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.Files[NFTRulesetPath]; !ok || len(fake.CommandsWithPrefix("nft -f "+NFTRulesetPath)) != 1 {
		t.Fatalf("the bridge filter was not loaded:\n%s", strings.Join(fake.Commands, "\n"))
	}
	if removed(fake) != 0 {
		t.Fatalf("a loaded bridge filter was removed:\n%s", strings.Join(fake.Commands, "\n"))
	}
	w := strings.Join(res.Warnings, "\n")
	if !strings.Contains(w, "is loaded, but not loaded at boot") || !strings.Contains(w, "disk full") {
		t.Fatalf("warnings %q", res.Warnings)
	}
}

// The switches between the backends: the whole table of the nftables
// backend becomes the bridge filter when ufw filters the node (written over
// in one transaction, not removed), and the bridge filter is removed when
// it is no longer wanted.
func TestBridgeFilterTransitions(t *testing.T) {
	t.Run("nftables to ufw", func(t *testing.T) {
		c := nftNode{tools: []string{"ufw", "nft"}}.fake()
		s := bridgeSpec()
		if res, err := Configure(c, s); err != nil || res.Backend != "nftables" {
			t.Fatalf("%v %v", res, err)
		}
		if !strings.Contains(string(c.Files[NFTRulesetPath]), "chain input") {
			t.Fatalf("ruleset of the nftables backend:\n%s", c.Files[NFTRulesetPath])
		}
		next := nftNode{tools: []string{"ufw", "nft"}, ufwActive: true}.fake()
		next.Files = c.Files
		if res, err := Configure(next, s); err != nil || res.Backend != "ufw" {
			t.Fatalf("%v %v", res, err)
		}
		want, _ := RenderNFTablesBridgeFilter(s)
		if got := string(next.Files[NFTRulesetPath]); got != want || removed(next) != 0 {
			t.Fatalf("ruleset:\n%s\ncommands:\n%s", got, strings.Join(next.Commands, "\n"))
		}
		if !strings.HasPrefix(want, "# Managed by norca-deployer.") || !strings.Contains(want, "delete table inet norca\n") {
			t.Fatalf("the bridge filter does not replace the table whole:\n%s", want)
		}
	})
	for _, node := range []nftNode{
		{tools: []string{"ufw", "nft"}, ufwActive: true},
		{tools: []string{"firewall-cmd", "nft"}, firewalldOn: true},
	} {
		for name, mutate := range map[string]func(s *Spec){
			"without default_deny and open ports": func(s *Spec) { s.OpenEphemeral, s.DefaultDeny = false, false },
			"any source":                          func(s *Spec) { s.ClusterCIDRs = nil },
		} {
			c := node.fake()
			s := bridgeSpec()
			if _, err := Configure(c, s); err != nil {
				t.Fatal(err)
			}
			if _, ok := c.Files[NFTRulesetPath]; !ok {
				t.Fatalf("%s: no bridge filter", name)
			}
			c.Commands = nil
			mutate(&s)
			res, err := Configure(c, s)
			if err != nil {
				t.Fatal(err)
			}
			if removed(c) != 1 || len(c.CommandsWithPrefix("nft -f")) != 0 {
				t.Fatalf("%s, %s: the bridge filter stays:\n%s", res.Backend, name, strings.Join(c.Commands, "\n"))
			}
		}
	}
}

// The firewalld backend against a running firewalld (RHEL uses it as
// before): NORCA_TEST_FIREWALLD=1 as root where firewalld runs (a test
// container that started dbus and firewalld). The rules are in the
// permanent configuration after a reload, a second apply adds nothing new,
// and the nftables backend is not chosen.
func TestFirewalldOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_FIREWALLD") != "1" {
		t.Skip("NORCA_TEST_FIREWALLD is not set (a running firewalld)")
	}
	conn := connector.NewLocalConnector(t.Context())
	s := Spec{Ports: ports, Server: true, Client: true, OpenEphemeral: true, ClusterCIDRs: []string{"10.77.0.0/16"}}
	for run := 1; run <= 2; run++ {
		res, err := Configure(conn, s)
		if err != nil || res.Backend != "firewalld" {
			t.Fatalf("run %d: %v %v", run, res, err)
		}
		t.Logf("run %d warnings: %q", run, res.Warnings)
	}
	out, err := conn.ExecuteCommand("firewall-cmd --list-rich-rules; firewall-cmd --zone=trusted --list-interfaces")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, w := range []string{`rule family="ipv4" source address="10.77.0.0/16" port port="4647" protocol="tcp" accept`,
		`port port="20000-32000" protocol="udp" accept`, "nomad"} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in:\n%s", w, out)
		}
	}
	if strings.Count(out, `port port="4647"`) != 1 {
		t.Errorf("a rule twice:\n%s", out)
	}
	// With nft the bridge filter is there, without an input chain (firewalld
	// filters the input side); without nft there is no table.
	table, err := conn.ExecuteCommand("nft list table " + NFTTable)
	if _, hasNFT := exec.LookPath("nft"); hasNFT == nil {
		if err != nil || strings.Contains(table, "chain input") || !strings.Contains(table, `oifname "nomad" ct state new drop`) {
			t.Errorf("the bridge filter next to firewalld (%v):\n%s", err, table)
		}
	} else if err == nil {
		t.Errorf("the nftables table exists next to firewalld:\n%s", table)
	}
	t.Logf("firewalld:\n%s\n%s", out, table)
}

// The ruleset loads into a real nftables and loads again the same:
// NORCA_TEST_NFT=1 as root with CAP_NET_ADMIN (a test container), nft
// installed. The listing of the table is compared before and after the
// second load; then another backend removes it.
func TestNFTablesOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_NFT") != "1" {
		t.Skip("NORCA_TEST_NFT is not set (a container with CAP_NET_ADMIN and nft)")
	}
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("no nft")
	}
	conn := connector.NewLocalConnector(t.Context())
	t.Cleanup(func() { _, _ = conn.ExecuteCommand(RemoveNFTablesCommand) })
	list := func(t *testing.T) string {
		t.Helper()
		out, err := conn.ExecuteCommand("nft list table " + NFTTable)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return out
	}
	for _, deny := range []bool{true, false} {
		s := nftSpec()
		s.DefaultDeny = deny
		res, err := Configure(conn, s)
		if err != nil || res.Backend != "nftables" {
			t.Fatalf("default_deny %t: %v %v", deny, res, err)
		}
		first := list(t)
		for _, w := range []string{"policy " + map[bool]string{true: "drop", false: "accept"}[deny], `comment "norca:4647/tcp:10.77.0.0/16"`, "20000-32000"} {
			if !strings.Contains(first, w) {
				t.Errorf("default_deny %t: no %q in:\n%s", deny, w, first)
			}
		}
		if _, err := Configure(conn, s); err != nil {
			t.Fatal(err)
		}
		if second := list(t); second != first {
			t.Fatalf("the second load differs:\n%s\nfirst:\n%s", second, first)
		}
		t.Logf("default_deny %t:\n%s", deny, first)
	}
	// The bridge filter of ufw and firewalld replaces the whole table: the
	// input chain is gone, the forward chain drops other sources.
	res := &Result{Backend: "ufw"}
	configureBridgeFilter(conn, nftSpec(), res, true)
	filter := list(t)
	if strings.Contains(strings.Join(res.Warnings, "\n"), "bridge mode") || strings.Contains(filter, "chain input") ||
		!strings.Contains(filter, `oifname "nomad" ip saddr 10.77.0.0/16 accept`) || !strings.Contains(filter, `oifname "nomad" ct state new drop`) {
		t.Fatalf("bridge filter, warnings %q:\n%s", res.Warnings, filter)
	}
	t.Logf("bridge filter:\n%s", filter)

	res = &Result{Backend: "ufw"}
	removeNFTables(conn, res)
	if out, err := conn.ExecuteCommand("nft list table " + NFTTable); err == nil || len(res.Warnings) != 1 {
		t.Fatalf("the table is still there: %s, warnings %q", out, res.Warnings)
	}
}
