// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// simNode is a node with one firewall program, which keeps the rules that the
// commands of the deployer set. A command that it does not know is an error of
// the test, so that none passes unseen.
type simNode struct {
	*connector.FakeConnector
	t       *testing.T
	program string // ufw, firewalld, iptables or nft
	// broken, when set, breaks the connection at the commands that have it.
	broken string

	ufwActive bool
	ufwDeny   bool
	ufw       []string // "allow 4646/tcp comment 'x'"

	permanent, running fwd
	masquerade         bool
	oldFirewalld       bool // ports are only words: no range is joined or cut

	chains map[string][]string // "iptables INPUT": the rules without the chain

	table  string // the loaded table, "" for none
	booted bool   // the boot unit is enabled
}

// fwd are the rules of firewalld, those of its files or the running ones.
type fwd struct{ ports, rich, interfaces []string }

func (f fwd) clone() fwd {
	return fwd{slices.Clone(f.ports), slices.Clone(f.rich), slices.Clone(f.interfaces)}
}

func newSimNode(t *testing.T, program string) *simNode {
	t.Helper()
	n := &simNode{FakeConnector: connector.NewFakeConnector(), t: t, program: program,
		chains: map[string][]string{"iptables INPUT": nil, "iptables FORWARD": nil, "ip6tables INPUT": nil, "ip6tables FORWARD": nil}}
	n.ufwActive = program == "ufw"
	n.Handler = n.handle
	return n
}

// state is everything that a command can change.
func (n *simNode) state() string {
	files := map[string]string{}
	for p, c := range n.Files {
		files[p] = fmt.Sprintf("%s %o", c, n.Modes[p])
	}
	return fmt.Sprint(n.ufwActive, n.ufwDeny, n.ufw, n.permanent, n.running, n.masquerade, n.chains, n.table, n.booted, files, n.Dirs)
}

var errExit = errors.New("exit status 1")

func (n *simNode) handle(cmd string) (string, error, bool) {
	if n.broken != "" && strings.Contains(cmd, n.broken) {
		return "", errors.New("the connection broke"), true
	}
	out, ok := n.run(cmd)
	if !ok {
		return out, errExit, true
	}
	return out, nil, true
}

// run runs a command and says whether it ended with status 0.
func (n *simNode) run(cmd string) (string, bool) {
	// Holds.
	if cond, ok := strings.CutPrefix(cmd, "if {\n"); ok {
		cond, _, _ = strings.Cut(cond, "\n}; then")
		if _, yes := n.run(cond); yes {
			return "norca yes\n", true
		}
		return "norca no\n", true
	}
	if cond, ok := strings.CutPrefix(cmd, "while "); ok {
		cond, rest, _ := strings.Cut(cond, "; do ")
		for range 100 {
			if _, yes := n.run(cond); !yes {
				return "", true
			}
			n.run(strings.TrimSuffix(rest, "; done"))
		}
		n.t.Fatalf("no end: %s", cmd)
	}
	if first, rest, ok := strings.Cut(cmd, " || "); ok && !strings.HasPrefix(cmd, "if ") {
		if out, yes := n.run(first); yes {
			return out, true
		}
		return n.run(rest)
	}
	if first, rest, ok := strings.Cut(cmd, " && "); ok && !strings.HasPrefix(cmd, "if ") {
		if _, yes := n.run(first); !yes {
			return "", false
		}
		return n.run(rest)
	}
	cmd = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(cmd, " 2>&1"), " 2>/dev/null"), " >/dev/null")
	if bin, ok := strings.CutPrefix(cmd, "command -v "); ok {
		has := map[string][]string{"ufw": {"ufw"}, "firewalld": {"firewall-cmd"}, "iptables": {"iptables", "ip6tables"}, "nft": {"nft"}}[n.program]
		if bin == "systemctl" || slices.Contains(has, bin) {
			return "/usr/sbin/" + bin, true
		}
		return "", false
	}
	switch {
	case strings.HasPrefix(cmd, "if command -v ss "):
		return "ss\n" + `LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:(("sshd",pid=1,fd=3))`, true
	case cmd == RemoveNFTablesCommand:
		return "", true // no table was ever there
	case cmd == ":", cmd == "[ -d /run/systemd/system ]", cmd == "systemctl daemon-reload":
		return "", true
	case cmd == "systemctl is-enabled --quiet "+nftUnit:
		return "", n.booted
	case cmd == "systemctl enable --quiet "+nftUnit:
		n.booted = true
		return "", true
	case strings.HasPrefix(cmd, "grep -s '^DEFAULT_FORWARD_POLICY="):
		return `DEFAULT_FORWARD_POLICY="DROP"`, true
	case strings.HasPrefix(cmd, "ufw "):
		return n.runUFW(strings.TrimPrefix(cmd, "ufw "))
	case strings.HasPrefix(cmd, "firewall-cmd "):
		return n.runFirewalld(strings.TrimPrefix(cmd, "firewall-cmd "))
	case strings.HasPrefix(cmd, "iptables "), strings.HasPrefix(cmd, "ip6tables "):
		return n.runIPTables(cmd)
	case cmd == "nft -f "+NFTRulesetPath:
		// The node is a minimal one, without /etc/protocols: nft knows the names
		// of its own grammar only.
		if strings.Contains(string(n.Files[NFTRulesetPath]), "ipv6-icmp") {
			return "Error: Could not resolve protocol name", false
		}
		_, table, _ := strings.Cut(string(n.Files[NFTRulesetPath]), "delete table "+NFTTable+"\n")
		n.table = table
		return "", true
	case cmd == "nft list table "+NFTTable:
		// A list has other words than the file in some places, but not in a
		// comment.
		return strings.NewReplacer("priority filter", "priority 0", "/32 ", " ", "{ icmp, icmpv6 }", "{ 1, 58 }").Replace(n.table), n.table != ""
	case cmd == "echo 'norca yes'":
		return "norca yes\n", true
	case cmd == "echo 'norca none'":
		return "norca none\n", true
	}
	n.t.Errorf("a command that the node does not know: %q", cmd)
	return "", false
}

func (n *simNode) runUFW(args string) (string, bool) {
	index := func(spec string) int {
		return slices.IndexFunc(n.ufw, func(r string) bool { s, _, _ := strings.Cut(r, " comment "); return s == spec })
	}
	switch args {
	case "status", "status verbose":
		if !n.ufwActive {
			return "Status: inactive", true
		}
		policy := "allow"
		if n.ufwDeny {
			policy = "deny"
		}
		return "Status: active\nDefault: " + policy + " (incoming), allow (outgoing), deny (routed)", true
	case "show added":
		out := "Added user rules (see 'ufw status' for running firewall):\n"
		for _, r := range n.ufw {
			out += "ufw " + r + "\n"
		}
		return out, true
	case "reload":
		return "", true
	case "--force enable":
		n.ufwActive = true
		return "", true
	case "default deny incoming":
		n.ufwDeny = true
		return "", true
	case "default allow outgoing":
		return "", true
	}
	if spec, ok := strings.CutPrefix(args, "route delete "); ok {
		args = "delete route " + spec
	}
	if spec, ok := strings.CutPrefix(args, "delete "); ok {
		i := index(spec)
		if i >= 0 {
			n.ufw = slices.Delete(n.ufw, i, i+1)
		}
		return "", i >= 0
	}
	spec, _, _ := strings.Cut(args, " comment ")
	if i := index(spec); i >= 0 {
		n.ufw[i] = args
	} else {
		n.ufw = append(n.ufw, args)
	}
	return "", true
}

func (n *simNode) runFirewalld(args string) (string, bool) {
	switch args {
	case "--state":
		return "running", true
	case "--reload":
		n.running = n.permanent.clone()
		return "", true
	case "--list-ports":
		return strings.Join(n.running.ports, " "), true
	case "--list-rich-rules":
		return strings.Join(n.running.rich, "\n"), true
	}
	args = strings.TrimPrefix(args, "--permanent ")
	args = strings.TrimPrefix(args, "--zone=trusted ")
	name, value, _ := strings.Cut(args, "=")
	value = strings.Trim(value, "'")
	list := map[bool]*[]string{true: &n.permanent.ports}[true]
	switch {
	case strings.HasSuffix(name, "-rich-rule"):
		list = &n.permanent.rich
	case strings.HasSuffix(name, "-interface"):
		list = &n.permanent.interfaces
	}
	switch {
	case name == "--add-port":
		return n.addFirewalldPort(value), true
	case name == "--remove-port":
		return n.removeFirewalldPort(value), true
	case args == "--list-ports":
		return strings.Join(n.permanent.ports, " "), true
	case args == "--list-rich-rules":
		return strings.Join(n.permanent.rich, "\n"), true
	case args == "--query-masquerade":
		return "", n.masquerade
	case args == "--remove-masquerade":
		n.masquerade = false
		return "", true
	case strings.HasPrefix(name, "--add-"):
		if !slices.Contains(*list, value) {
			*list = append(*list, value)
		}
		return "", true
	case strings.HasPrefix(name, "--remove-"):
		*list = slices.DeleteFunc(*list, func(v string) bool { return v == value })
		return "", true
	case strings.HasPrefix(name, "--query-"):
		return "", slices.Contains(*list, value)
	}
	n.t.Errorf("firewalld does not know %q", args)
	return "", false
}

// portText writes a range of ports as firewalld does.
func portText(proto string, low, high int) string {
	if low == high {
		return fmt.Sprintf("%d/%s", low, proto)
	}
	return fmt.Sprintf("%d-%d/%s", low, high, proto)
}

// firewalldEntry is the place of the open port or range that has all of p, or -1.
func (n *simNode) firewalldEntry(p string) int {
	proto, want, _ := portRange(p)
	return slices.IndexFunc(n.permanent.ports, func(entry string) bool {
		has, rng, _ := portRange(entry)
		return entry == p || !n.oldFirewalld && has == proto && rng[0] <= want[0] && want[1] <= rng[1]
	})
}

// addFirewalldPort does what firewalld 1.3.4 and 2.2.3 do: a range inside an open
// one changes nothing, and ranges with a port in common become one. Neighbours
// stay two. An answer that begins with "Warning" has the exit status 0 too.
func (n *simNode) addFirewalldPort(p string) string {
	if n.firewalldEntry(p) >= 0 {
		return "Warning: ALREADY_ENABLED: " + p
	}
	proto, rng, ok := portRange(p)
	if !ok {
		n.t.Errorf("firewalld does not know the port %q", p)
	}
	if !n.oldFirewalld {
		n.permanent.ports = slices.DeleteFunc(n.permanent.ports, func(entry string) bool {
			has, other, _ := portRange(entry)
			common := has == proto && other[0] <= rng[1] && rng[0] <= other[1]
			if common {
				rng = [2]int{min(rng[0], other[0]), max(rng[1], other[1])}
			}
			return common
		})
	}
	n.permanent.ports = append(n.permanent.ports, portText(proto, rng[0], rng[1]))
	return "success"
}

// removeFirewalldPort cuts a range out of the open one that has all of it. When
// there is none, nothing is changed.
func (n *simNode) removeFirewalldPort(p string) string {
	i := n.firewalldEntry(p)
	if i < 0 {
		return "Warning: NOT_ENABLED: " + p
	}
	proto, cut, _ := portRange(p)
	_, rng, _ := portRange(n.permanent.ports[i])
	n.permanent.ports = slices.Delete(n.permanent.ports, i, i+1)
	if rng[0] < cut[0] {
		n.permanent.ports = append(n.permanent.ports, portText(proto, rng[0], cut[0]-1))
	}
	if cut[1] < rng[1] {
		n.permanent.ports = append(n.permanent.ports, portText(proto, cut[1]+1, rng[1]))
	}
	return "success"
}

// The simulated firewalld does what the real one was measured to do.
func TestSimNode_FirewalldPorts(t *testing.T) {
	for name, tt := range map[string]struct {
		ports []string
		args  []string // the word port left out: "add=20000-25000/tcp"
		want  [][]string
	}{
		"narrower": {[]string{"20000-32000/tcp"}, []string{"add=20000-25000/tcp", "remove=20000-32000/tcp"},
			[][]string{{"20000-32000/tcp"}, {}}},
		"shifted": {[]string{"20000-32000/tcp"}, []string{"add=25000-35000/tcp", "remove=20000-32000/tcp"},
			[][]string{{"20000-35000/tcp"}, {"32001-35000/tcp"}}},
		"wider": {[]string{"20000-25000/tcp"}, []string{"add=20000-32000/tcp", "remove=20000-25000/tcp"},
			[][]string{{"20000-32000/tcp"}, {"25001-32000/tcp"}}},
		"neighbours": {nil, []string{"add=4646/tcp", "add=4647/tcp", "add=4648/tcp", "remove=4646/tcp"},
			[][]string{{"4646/tcp"}, {"4646/tcp", "4647/tcp"}, {"4646/tcp", "4647/tcp", "4648/tcp"}, {"4647/tcp", "4648/tcp"}}},
		"remove first": {[]string{"20000-32000/tcp"}, []string{"remove=20000-32000/tcp", "add=20000-25000/tcp"},
			[][]string{{}, {"20000-25000/tcp"}}},
		"partly open": {[]string{"30000-32000/tcp"}, []string{"remove=20000-32000/tcp"}, [][]string{{"30000-32000/tcp"}}},
	} {
		n := newSimNode(t, "firewalld")
		n.permanent.ports = tt.ports
		for i, arg := range tt.args {
			n.runFirewalld("--permanent --" + strings.Replace(arg, "=", "-port=", 1))
			if !slices.Equal(n.permanent.ports, tt.want[i]) {
				t.Errorf("%s: after %s: %q, want %q", name, arg, n.permanent.ports, tt.want[i])
			}
		}
	}
}

func (n *simNode) runIPTables(cmd string) (string, bool) {
	if cmd == "iptables -S INPUT | head -1" {
		return "-P INPUT ACCEPT", true
	}
	f := strings.SplitN(cmd, " ", 4)
	chain := f[0] + " " + f[2]
	rules, known := n.chains[chain]
	if !known {
		n.t.Fatalf("no chain %q: %s", chain, cmd)
	}
	switch f[1] {
	case "-S":
		out := "-P " + f[2] + " ACCEPT\n"
		for _, r := range rules {
			out += "-A " + f[2] + " " + r + "\n"
		}
		return out, true
	case "-C":
		return "", slices.Contains(rules, f[3])
	case "-I":
		n.chains[chain] = append([]string{f[3]}, rules...)
		return "", true
	case "-D":
		i := slices.Index(rules, f[3])
		if i >= 0 {
			n.chains[chain] = slices.Delete(slices.Clone(rules), i, i+1)
		}
		return "", i >= 0
	}
	n.t.Errorf("iptables does not know %q", cmd)
	return "", false
}

// preview runs Configure over a preview, which must leave the node alone, and
// returns the changes without what runs at each apply, each as "kind: what".
func (n *simNode) preview(s Spec) []string {
	n.t.Helper()
	before := n.state()
	p := connector.Preview(n)
	if _, err := Configure(p, s); err != nil {
		n.t.Fatalf("preview: %v", err)
	}
	if after := n.state(); after != before {
		n.t.Fatalf("the preview changed the node:\n%s\nwas\n%s", after, before)
	}
	var res []string
	for _, c := range p.Changes() {
		if !c.EveryTime {
			res = append(res, string(c.Kind)+": "+c.What)
		}
	}
	return res
}

func (n *simNode) apply(s Spec) {
	n.t.Helper()
	if _, err := Configure(n, s); err != nil {
		n.t.Fatalf("apply: %v", err)
	}
}

func (n *simNode) wantPreview(when string, s Spec, want ...string) {
	n.t.Helper()
	if got := n.preview(s); !slices.Equal(got, want) {
		n.t.Errorf("%s:\n got %q\nwant %q", when, got, want)
	}
}

var previewSpec = Spec{Ports: ports, Server: true, Client: true, OpenEphemeral: true, SSHPorts: []int{22},
	APICIDRs: []string{"10.1.0.0/16"}, EphemeralCIDRs: []string{"10.2.0.0/16"}}

// For each firewall program: a new node gets every rule, after an apply there
// is no change, and a rule that somebody took away is one change.
func TestPreview_EachProgram(t *testing.T) {
	const missing = "create: firewall: 4646/tcp from 10.1.0.0/16"
	rules := []string{missing, "create: firewall: 4647/tcp from any source", "create: firewall: 4648/tcp from any source",
		"create: firewall: 4648/udp from any source", "create: firewall: 20000-32000/tcp from 10.2.0.0/16",
		"create: firewall: 20000-32000/udp from 10.2.0.0/16"}
	const forward, egress = "create: firewall: forwarding to the bridge nomad from 10.2.0.0/16", "create: firewall: forwarding from the bridge nomad"
	files := []string{"create: /etc/nftables.d", "create: " + NFTRulesetPath, "create: " + NFTUnitPath,
		"run: firewall: systemd reads its units again", "run: firewall: norca-nftables.service starts at boot"}

	without := func(list []string, part string) []string {
		return slices.DeleteFunc(list, func(r string) bool { return strings.Contains(r, part) })
	}
	for _, tt := range []struct {
		program string
		all     []string
		take    func(n *simNode)
		want    string
	}{
		{"ufw", slices.Concat(rules, []string{forward, egress}),
			func(n *simNode) { n.ufw = without(n.ufw, "port 4646") }, missing},
		{"firewalld", slices.Concat(rules, []string{"create: firewall: the bridge nomad in the zone trusted"}),
			func(n *simNode) { n.permanent.rich = without(n.permanent.rich, `"4646"`) }, missing},
		{"iptables", slices.Concat(rules, []string{forward, egress}),
			func(n *simNode) { n.chains["iptables INPUT"] = without(n.chains["iptables INPUT"], "4646") }, missing},
		{"nft", files, func(n *simNode) {
			n.table = strings.Join(without(strings.SplitAfter(n.table, "\n"), "4646"), "")
		}, "run: firewall: the nftables table inet norca is loaded again, as it is not the one of its file"},
	} {
		t.Run(tt.program, func(t *testing.T) {
			n := newSimNode(t, tt.program)
			got, want := n.preview(previewSpec), tt.all
			if tt.program == "iptables" {
				// A rule for any source is there for IPv6 too.
				got = slices.DeleteFunc(got, func(c string) bool { return strings.HasSuffix(c, " (IPv6)") })
			}
			if !slices.Equal(got, want) {
				t.Errorf("a new node:\n got %q\nwant %q", got, want)
			}
			n.apply(previewSpec)
			n.wantPreview("after the apply", previewSpec)
			tt.take(n)
			n.wantPreview("without a rule", previewSpec, tt.want)
			n.apply(previewSpec)
			n.wantPreview("after the repair", previewSpec)
		})
	}
}

// A rule that the plan drops goes, and is a change as long as the node has it.
func TestPreview_RemovedRule(t *testing.T) {
	old, now := previewSpec, previewSpec
	old.Extra = []Extra{{Port: "8080", Proto: "tcp", Sources: []string{"10.3.0.0/16"}}}
	for program, want := range map[string]string{
		"ufw":       "delete: firewall: the rule allow from 10.3.0.0/16 to any port 8080 proto tcp",
		"firewalld": `delete: firewall: the rule rule family="ipv4" source address="10.3.0.0/16" port port="8080" protocol="tcp" accept`,
		"iptables":  "delete: firewall: the rule INPUT -s 10.3.0.0/16 -p tcp --dport 8080 -m comment --comment norca:8080/tcp:10.3.0.0/16 -j ACCEPT",
		"nft":       "update: " + NFTRulesetPath,
	} {
		t.Run(program, func(t *testing.T) {
			n := newSimNode(t, program)
			n.apply(old)
			n.wantPreview("with the old rule", now, want)
			n.apply(now)
			n.wantPreview("after the apply", now)
		})
	}
}

// ufw: the policy, the comment of an earlier version, and the rule of the
// administrator, which stays as it is.
func TestPreview_UFW(t *testing.T) {
	deny := Spec{Ports: ports, Server: true, SSHPorts: []int{22}, DefaultDeny: true}
	n := newSimNode(t, "ufw")
	n.ufw = []string{"allow 22/tcp", "allow 4646/tcp comment 'Norca API'"}
	n.wantPreview("an active ufw that lets everything in", deny,
		"update: firewall: 4646/tcp from any source", "create: firewall: 4647/tcp from any source", "create: firewall: 4648/tcp from any source",
		"create: firewall: 4648/udp from any source", "update: firewall: ufw denies incoming traffic")
	n.apply(deny)
	n.wantPreview("after the apply", deny)

	n = newSimNode(t, "ufw")
	n.ufwActive = false
	got := n.preview(deny)
	for _, want := range []string{"update: firewall: ufw denies incoming traffic", "update: firewall: ufw allows outgoing traffic", "update: firewall: ufw is turned on"} {
		if !slices.Contains(got, want) {
			t.Errorf("a ufw that is off: no %q in %q", want, got)
		}
	}
	n.apply(deny)
	n.wantPreview("after ufw was turned on", deny)
}

// firewalld: the running rules can be others than those of its files, a port can
// be in a wider range, and the masquerade of an earlier version goes.
func TestPreview_Firewalld(t *testing.T) {
	s := Spec{Ports: ports, Server: true, Client: true}
	n := newSimNode(t, "firewalld")
	n.apply(s)
	n.running.ports = slices.DeleteFunc(n.running.ports, func(p string) bool { return p == "4646/tcp" })
	n.wantPreview("a port that was closed until the next start", s,
		"run: firewall: firewalld loads its rules again, as the running ones are others")
	n.apply(s)

	n.permanent.ports = []string{"4646-4647/tcp", "4648/tcp", "4648/udp"}
	n.running = n.permanent.clone()
	n.wantPreview("a range that has two of the ports", s)
	n.permanent.ports = []string{"4600-4646/tcp", "4648/tcp", "4648/udp"}
	n.running = n.permanent.clone()
	n.wantPreview("a range that has one of them", s, "create: firewall: 4647/tcp from any source")
	n.apply(s)

	// A narrower range: the old one goes, and the new one is not open before,
	// although the old one has it.
	wide := s
	wide.OpenEphemeral, wide.DynamicMin, wide.DynamicMax = true, 20000, 32000
	narrow := wide
	narrow.DynamicMax = 25000
	n.apply(wide)
	n.wantPreview("a narrower range", narrow,
		"delete: firewall: the port 20000-32000/tcp", "delete: firewall: the port 20000-32000/udp",
		"create: firewall: 20000-25000/tcp from any source", "create: firewall: 20000-25000/udp from any source")
	n.apply(narrow)
	n.wantPreview("after the apply of it", narrow)
	n.apply(s)

	n.masquerade = true
	n.permanent.interfaces = append(n.permanent.interfaces, "cni0")
	n.wantPreview("the settings of an earlier version", s,
		"delete: firewall: the masquerade of the zone trusted", "delete: firewall: the bridge cni0 in the zone trusted")
}

func dynamicSpec(low, high int, extra ...Extra) Spec {
	return Spec{Client: true, OpenEphemeral: true, DynamicMin: low, DynamicMax: high, Extra: extra}
}

func tcpPort(p string) Extra { return Extra{Port: p, Proto: "tcp"} }

func ephemeralFrom(s Spec, cidr string) Spec {
	s.EphemeralCIDRs = []string{cidr}
	return s
}

// changedPorts are plans that follow each other, with ports that the administrator
// opened before (also TestFirewalldPreviewOnThisSystem).
var changedPorts = []struct {
	name     string
	admin    string // open before the first apply
	old, now Spec
	want     string   // the open TCP ports after it, without 22
	preview  []string // of the change, TCP only
}{
	{"a narrower range", "", dynamicSpec(20000, 32000), dynamicSpec(20000, 25000), "20000-25000/tcp",
		[]string{"delete: the port 20000-32000/tcp", "create: 20000-25000/tcp from any source"}},
	{"a shifted range", "", dynamicSpec(20000, 32000), dynamicSpec(25000, 35000), "25000-35000/tcp",
		[]string{"delete: the port 20000-32000/tcp", "create: 25000-35000/tcp from any source"}},
	{"a wider range", "", dynamicSpec(20000, 25000), dynamicSpec(20000, 32000), "20000-32000/tcp",
		[]string{"create: 20000-32000/tcp from any source"}},
	{"a static port stays when the range around it goes", "", dynamicSpec(20000, 32000, tcpPort("21000")), Spec{Extra: []Extra{tcpPort("21000")}},
		"21000/tcp", []string{"delete: the port 20000-32000/tcp", "create: 21000/tcp from any source"}},
	{"a static port goes, the range around it stays", "", dynamicSpec(20000, 32000, tcpPort("21000")), dynamicSpec(20000, 32000),
		"20000-32000/tcp", nil},
	{"a static range that has a part of the range goes", "", dynamicSpec(20000, 32000, tcpPort("31000:33000")), dynamicSpec(20000, 32000),
		"20000-32000/tcp", []string{"delete: the port 20000-33000/tcp", "create: 20000-32000/tcp from any source"}},
	{"both ranges go", "", dynamicSpec(20000, 32000, tcpPort("31000:33000")), Spec{}, "", []string{"delete: the port 20000-33000/tcp"}},
	{"a source for the range", "", dynamicSpec(20000, 32000), ephemeralFrom(dynamicSpec(20000, 32000), "10.2.0.0/16"), "",
		[]string{"delete: the port 20000-32000/tcp", "create: 20000-32000/tcp from 10.2.0.0/16"}},
	{"a port of the administrator in the range", "25000/tcp", dynamicSpec(20000, 32000), dynamicSpec(20000, 22000), "20000-22000/tcp 25000/tcp",
		[]string{"delete: the port 22001-24999/tcp", "delete: the port 25001-32000/tcp"}},
	{"a port of the administrator next to the range", "32001/tcp", dynamicSpec(20000, 32000), dynamicSpec(20000, 25000), "20000-25000/tcp 32001/tcp",
		[]string{"delete: the port 20000-32000/tcp", "create: 20000-25000/tcp from any source"}},
	{"a range of the administrator over the end of the range", "31000-33000/tcp", dynamicSpec(20000, 32000), Spec{}, "31000-33000/tcp",
		[]string{"delete: the port 20000-30999/tcp"}},
	{"a range of the administrator that has a port of the plan", "4000-5000/tcp", Spec{Extra: []Extra{tcpPort("4700")}}, Spec{}, "4000-5000/tcp", nil},
	{"the port of the administrator is also one of the plan", "4700/tcp", Spec{Extra: []Extra{tcpPort("4700")}}, Spec{}, "4700/tcp", nil},
	{"the port of SSH is in the range that goes", "", dynamicSpec(20, 30), Spec{}, "22/tcp",
		[]string{"delete: the port 20-21/tcp", "delete: the port 23-30/tcp"}},
}

// A change of the ports that firewalld opens for any source: after the apply
// exactly the ports of the plan and those of the administrator are open, and the
// preview named every change before.
func TestFirewalld_ChangedPorts(t *testing.T) {
	for _, tt := range changedPorts {
		t.Run(tt.name, func(t *testing.T) {
			n := newSimNode(t, "firewalld")
			n.permanent.ports = strings.Fields(tt.admin)
			n.apply(tt.old)
			var got []string
			for _, c := range n.preview(tt.now) {
				if strings.Contains(c, "/tcp") {
					got = append(got, strings.Replace(c, " firewall:", "", 1))
				}
			}
			if !slices.Equal(got, tt.preview) {
				t.Errorf("preview:\n got %q\nwant %q", got, tt.preview)
			}
			n.apply(tt.now)
			tcp := slices.DeleteFunc(slices.Clone(n.running.ports), func(p string) bool { return strings.HasSuffix(p, "/udp") })
			if slices.Sort(tcp); strings.Join(tcp, " ") != tt.want {
				t.Errorf("open: %q, want %q", tcp, tt.want)
			}
			n.wantPreview("after the apply", tt.now)
		})
	}
}

// What an apply could not close or list, the next one closes: it stays in the
// record. The record knows a new port before firewalld does.
func TestFirewalld_FailedApply(t *testing.T) {
	wide := Spec{Client: true, OpenEphemeral: true, DynamicMin: 21000, DynamicMax: 29000}
	narrow := wide
	narrow.DynamicMax = 25000
	for _, broken := range []string{"--remove-port", "--permanent --list-ports", "--add-port"} {
		n := newSimNode(t, "firewalld")
		n.apply(wide)
		inner := n.Handler
		n.Handler = func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, "--add-port") && !strings.Contains(string(n.Files[FirewalldRecord]), "21000-25000/tcp") {
				t.Errorf("%s: %s before the record", broken, cmd)
			}
			return inner(cmd)
		}
		n.broken = broken
		n.apply(narrow)
		n.broken = ""
		n.apply(narrow)
		if want := []string{"21000-25000/tcp", "21000-25000/udp"}; !slices.Equal(n.running.ports, want) {
			t.Errorf("%s failed once: open %q, want %q", broken, n.running.ports, want)
		}
	}
}

// openPorts are the open ports, each by itself.
func openPorts(entries []string) map[string]bool {
	open := map[string]bool{}
	for _, e := range entries {
		proto, rng, _ := portRange(e)
		for p := rng[0]; p <= rng[1]; p++ {
			open[portText(proto, p, p)] = true
		}
	}
	return open
}

// Any row of plans, with ports that the administrator opens in between: the open
// ports are those of the plan, of the administrator, and the SSH ports that were
// open; no command closes an SSH port, not even until the next one; and the
// preview tells what the apply does.
func TestFirewalld_AnyChanges(t *testing.T) {
	const low = 20000
	for seed := range uint64(400) {
		rnd := rand.New(rand.NewPCG(seed, 1)) // the row is the same at each run
		n := newSimNode(t, "firewalld")
		// An old firewalld cannot cut: there only the ports of the plan.
		n.oldFirewalld = seed%4 == 0
		ssh, admin := []int{22}, map[string]bool{}
		if !n.oldFirewalld {
			ssh = append(ssh, low+5)
		}
		inner := n.Handler
		var sshOpen map[string]bool
		n.Handler = func(cmd string) (string, error, bool) {
			out, err, ok := inner(cmd)
			open := openPorts(n.permanent.ports)
			for p := range sshOpen {
				if !open[p] {
					t.Fatalf("seed %d: %s closed the SSH port %s", seed, cmd, p)
				}
			}
			return out, err, ok
		}
		var history []string
		for range 6 {
			before := openPorts(n.permanent.ports)
			if a := low + rnd.IntN(12); !n.oldFirewalld && rnd.IntN(2) == 0 && !before[portText("tcp", a, a)] && !before[portText("tcp", a+1, a+1)] {
				n.addFirewalldPort(portText("tcp", a, a+1))
				admin[portText("tcp", a, a)], admin[portText("tcp", a+1, a+1)] = true, true
				before = openPorts(n.permanent.ports)
				history = append(history, fmt.Sprintf("administrator %d-%d", a, a+1))
			}
			s := Spec{Client: true, OpenEphemeral: rnd.IntN(4) > 0, SSHPorts: ssh, DefaultDeny: rnd.IntN(3) == 0,
				DynamicMin: low + rnd.IntN(8)}
			s.DynamicMax = s.DynamicMin + 1 + rnd.IntN(8)
			if rnd.IntN(5) == 0 {
				s.EphemeralCIDRs = []string{"10.2.0.0/16"}
			}
			for range rnd.IntN(3) {
				e := Extra{Port: strconv.Itoa(low + rnd.IntN(14)), Proto: "tcp"}
				if p := low + rnd.IntN(14); rnd.IntN(3) == 0 {
					e.Port = fmt.Sprintf("%d:%d", p, p+2)
				}
				if rnd.IntN(4) == 0 {
					e.Sources = []string{"10.3.0.0/16"}
				}
				s.Extra = append(s.Extra, e)
			}
			// An entry that has the name of a port of the plan goes with a changed
			// source, whoever opened it: so leave out a plan that can name one of
			// the administrator.
			names := []string{fmt.Sprintf("%d:%d", s.DynamicMin, s.DynamicMax)}
			for _, e := range s.Extra {
				names = append(names, e.Port)
			}
			if slices.ContainsFunc(names, func(name string) bool {
				first, last, isRange := strings.Cut(name, ":")
				if !isRange {
					last = first
				}
				other := func(p string) bool { return admin[p+"/tcp"] || p == strconv.Itoa(low+5) }
				return other(first) && other(last)
			}) {
				continue
			}
			history = append(history, fmt.Sprintf("plan %+v", s.Rules()))
			fail := func(format string, args ...any) {
				t.Fatalf("seed %d: %s\n%s", seed, fmt.Sprintf(format, args...), strings.Join(history, "\n"))
			}

			want := maps.Clone(admin)
			for _, r := range s.Rules() {
				if !r.Forward && r.Source == "" {
					maps.Copy(want, openPorts([]string{strings.Replace(r.Port, ":", "-", 1) + "/" + r.Proto}))
				}
			}
			sshOpen = map[string]bool{}
			for _, p := range ssh {
				if p := portText("tcp", p, p); before[p] {
					sshOpen[p], want[p] = true, true
				}
			}
			changes := n.preview(s)
			n.Commands = nil
			n.apply(s)
			open := openPorts(n.permanent.ports)
			if !maps.Equal(open, want) {
				fail("open %v\nwant %v", slices.Sorted(maps.Keys(open)), slices.Sorted(maps.Keys(want)))
			}
			if !slices.Equal(n.running.ports, n.permanent.ports) {
				fail("not loaded")
			}
			var deleted, removed []string
			created := map[string]bool{}
			for _, c := range changes {
				if p, ok := strings.CutPrefix(c, "delete: firewall: the port "); ok {
					deleted = append(deleted, p)
				} else if p, ok := strings.CutPrefix(c, "create: firewall: "); ok && strings.HasSuffix(p, " from any source") {
					maps.Copy(created, openPorts([]string{strings.TrimSuffix(p, " from any source")}))
				}
			}
			for _, cmd := range n.Commands {
				if _, p, ok := strings.Cut(cmd, "--remove-port="); ok {
					removed = append(removed, p)
				}
			}
			if !slices.Equal(deleted, removed) {
				fail("the preview deletes %q, the apply %q", deleted, removed)
			}
			for p := range open {
				if !before[p] && !created[p] {
					fail("the preview does not tell that %s is opened: %q", p, changes)
				}
			}
			if again := n.preview(s); len(again) > 0 {
				fail("a change after the apply: %q", again)
			}
		}
	}
}

// iptables: the rules of an earlier version have no comment.
func TestPreview_IPTablesLegacy(t *testing.T) {
	s := Spec{Ports: ports, Server: true}
	n := newSimNode(t, "iptables")
	n.apply(s)
	n.chains["iptables INPUT"] = append(n.chains["iptables INPUT"], "-p tcp --dport 4646 -j ACCEPT", "-p tcp --dport 4646 -j ACCEPT")
	n.wantPreview("rules without a comment", s, "delete: firewall: the rule INPUT -p tcp --dport 4646 -j ACCEPT of an earlier version")
	n.apply(s)
	n.wantPreview("after the apply", s)
}

// The table is compared by its chains, their policies, and the values of each
// rule: a node lists it in other words than the file.
func TestPreview_NFTablesLoaded(t *testing.T) {
	deny := previewSpec
	deny.DefaultDeny = true
	const again = "run: firewall: the nftables table inet norca is loaded again, as it is not the one of its file"
	replace := func(old, now string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, now, 1) }
	}
	for name, change := range map[string]func(table string) string{
		"a rule without its source":     replace("ip saddr 10.1.0.0/16 tcp dport 4646", "tcp dport 4646"),
		"a rule from more addresses":    replace("ip saddr 10.1.0.0/16 tcp dport 4646", "ip saddr 10.0.0.0/8 tcp dport 4646"),
		"another port":                  replace("tcp dport 4647 accept", "tcp dport 1-4647 accept"),
		"another protocol":              replace("tcp dport 4647 accept", "udp dport 4647 accept"),
		"another interface":             replace(`iifname "lo" accept`, `iifname "eth0" accept`),
		"every state":                   replace("ct state established,related accept", "ct state established,related,new accept"),
		"more protocols":                replace("{ icmp, icmpv6 }", "{ icmp, tcp, icmpv6 }"),
		"a chain that filters nothing":  replace("hook input", "hook output"),
		"another place among the rules": replace("\t\tct state invalid drop\n\t\tmeta l4proto { icmp, icmpv6 } accept\n", "\t\tmeta l4proto { icmp, icmpv6 } accept\n\t\tct state invalid drop\n"),
		"no table":                      func(string) string { return "" },
		"another policy":                func(s string) string { return strings.Replace(s, "policy drop", "policy accept", 1) },
		"a rule without a mark":         func(s string) string { return strings.Replace(s, "\t\tct state invalid drop\n", "", 1) },
		"a rule by hand": func(s string) string {
			return strings.Replace(s, "\t\tiifname", "\t\ttcp dport 9 accept\n\t\tiifname", 1)
		},
		"another verdict": func(s string) string { return strings.Replace(s, `4647 accept comment`, `4647 drop comment`, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			n := newSimNode(t, "nft")
			n.apply(deny)
			n.wantPreview("after the apply", deny)
			was := n.table
			if n.table = change(n.table); n.table == was {
				t.Fatalf("the test changed nothing in:\n%s", was)
			}
			n.wantPreview("another table", deny, again)
		})
	}
}

// The words that nft can list for those of the file are no change.
func TestPreview_NFTablesOtherWords(t *testing.T) {
	s := previewSpec
	s.DefaultDeny = true
	s.ClusterCIDRs = []string{"10.7.8.9/16", "10.9.0.4/32", "fd00:0::5/128", "FD01::1/64"}
	s.Extra = []Extra{{Port: "4222:4223", Proto: "tcp", Sources: []string{"10.3.0.0/16"}}, {Port: "8080:8080", Proto: "udp"}}
	n := newSimNode(t, "nft")
	n.apply(s)
	was := n.table
	for name, words := range map[string][]string{
		"addresses": {"10.7.8.9/16", "10.7.0.0/16", "10.9.0.4/32", "10.9.0.4", "fd00:0::5/128", "fd00::5", "FD01::1/64", "fd01::/64"},
		"numbers":   {"priority filter", "priority 0", "{ icmp, icmpv6 }", "{ 1, 58 }", "l4proto tcp", "l4proto 6", "8080-8080", "8080"},
		"sets": {"{ icmp, icmpv6 }", "{ ipv6-icmp, icmp }", "established,related", "related,established", "ct state new drop",
			"ct state { new } drop"},
		"no quotes": {`iifname "lo"`, "iifname lo", `oifname "nomad"`, "oifname nomad"},
	} {
		t.Run(name, func(t *testing.T) {
			n.t = t
			// The mark of a rule stays as it was given.
			var lines []string
			for line := range strings.SplitSeq(was, "\n") {
				rule, mark, marked := strings.Cut(line, " comment ")
				if rule = strings.NewReplacer(words...).Replace(rule); marked {
					rule += " comment " + mark
				}
				lines = append(lines, rule)
			}
			if n.table = strings.Join(lines, "\n"); n.table == was {
				t.Fatalf("the test changed nothing in:\n%s", was)
			}
			n.wantPreview("the same rules", s)
		})
	}
}

// With Spec.NFTLines, what one node needed to read is not read again for the next one.
func TestPreview_NFTablesLinesOnce(t *testing.T) {
	s := previewSpec
	s.ClusterCIDRs = []string{"10.1.0.7/32"}
	s.NFTLines = &NFTLines{}
	for _, name := range []string{"first", "second"} {
		n := newSimNode(t, "nft")
		n.apply(s)
		n.table = strings.ReplaceAll(n.table, "/32 ", " ") // as nft lists it
		n.wantPreview("the "+name+" node", s)
		const line = `ip saddr 10.1.0.7 tcp dport 4647 accept comment "norca:4647/tcp:10.1.0.7/32"`
		text, ok := s.NFTLines.read(line)
		if want, _ := nftRule(line); !ok || text != want {
			t.Fatalf("got %q, want %q", text, want)
		}
		if name == "second" {
			s.NFTLines.rules.Store(line, "another rule")
			n.wantPreview("a line that is known", s, "run: firewall: the nftables table inet norca is loaded again, as it is not the one of its file")
		}
	}
	if text, ok := s.NFTLines.read("jump other"); ok {
		t.Errorf("read %q", text)
	}
}

// A line that the deployer cannot read says so: it is never "no change".
func TestPreview_NFTablesUnreadable(t *testing.T) {
	deny := previewSpec
	deny.DefaultDeny = true
	for name, words := range map[string][3]string{
		"a service name":      {"tcp dport 4647 accept", "tcp dport ssh accept", `tcp dport ssh accept comment "norca:4647/tcp:any"`},
		"a counter":           {"ct state invalid drop", "ct state invalid counter packets 0 bytes 0 drop", "ct state invalid counter packets 0 bytes 0 drop"},
		"not an interface":    {`iifname "lo" accept`, `iifname != "lo" accept`, `iifname != "lo" accept`},
		"another chain":       {`iifname "lo" accept`, "jump other", "jump other"},
		"a table that is off": {"\tchain input {", "\tflags dormant\n\tchain input {", "flags dormant"},
		"no end of a set":     {"{ icmp, icmpv6 } accept", "{ icmp, icmpv6 accept", "meta l4proto { icmp, icmpv6 accept"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newSimNode(t, "nft")
			n.apply(deny)
			was := n.table
			if n.table = strings.Replace(n.table, words[0], words[1], 1); n.table == was {
				t.Fatalf("the test changed nothing in:\n%s", was)
			}
			n.wantPreview("a line with another form", deny, "run: firewall: the nftables table inet norca is loaded again, "+
				"as its loaded rules cannot be compared with its file: unknown form of the line: "+words[2])
		})
	}
}

// Every ruleset of the deployer has only lines that it can read again.
func TestNFTRules_OwnRulesets(t *testing.T) {
	s := previewSpec
	s.HostDNSSources = []string{"172.17.0.0/16"}
	s.ClusterCIDRs = []string{"fd00::/8", "10.0.0.1"}
	s.Extra = []Extra{{Port: "4222:4223", Proto: "tcp", Sources: s.ClusterCIDRs}, {Port: "53", Proto: "udp"}}
	for _, s.DefaultDeny = range []bool{false, true} {
		for _, render := range []func(Spec) (string, error){RenderNFTables, RenderNFTablesBridgeFilter} {
			text, err := render(s)
			if err != nil {
				t.Fatal(err)
			}
			lines, unread := nftRules(text, nil)
			if unread != "" {
				t.Errorf("not read: %s", unread)
			}
			if want := strings.Count(text, " accept") + strings.Count(text, " drop") + strings.Count(text, "chain "); len(lines) != want {
				t.Errorf("%d lines, want %d:\n%s\n%q", len(lines), want, text, lines)
			}
		}
	}
}

// Another program filters the node now: the table of nftables and its files go.
func TestPreview_NFTablesRemoved(t *testing.T) {
	n := newSimNode(t, "ufw")
	s := Spec{Ports: ports, Server: true}
	n.apply(s)
	there := []string{NFTUnitPath, NFTRulesetPath}
	for _, p := range there {
		n.Files[p], n.Modes[p] = []byte("x"), 0o644
	}
	inner := n.Handler
	n.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "nft list table "+NFTTable) && cmd != RemoveNFTablesCommand {
			return "norca yes\n", nil, true
		}
		return inner(cmd)
	}
	n.wantPreview("with the table", s, "delete: firewall: the nftables table inet norca", "delete: "+NFTUnitPath, "delete: "+NFTRulesetPath)
}

// A connection that breaks is an error, not a rule that is missing.
func TestPreview_BrokenConnection(t *testing.T) {
	for program, cmd := range map[string]string{"iptables": "iptables -C", "firewalld": "--list-rich-rules", "nft": "nft list", "ufw": "ufw show added"} {
		n := newSimNode(t, program)
		n.apply(previewSpec)
		n.broken = cmd
		p := connector.Preview(n)
		if _, err := Configure(p, previewSpec); err == nil || !strings.Contains(err.Error(), "connection broke") {
			t.Errorf("%s: err %v, changes %+v", program, err, p.Changes())
		}
	}
}

// Without a program default_deny is refused with an error that the caller can
// tell: a package of the same run can bring the program.
func TestConfigure_NoProgram(t *testing.T) {
	n := newSimNode(t, "none")
	s := previewSpec
	s.DefaultDeny = true
	if _, err := Configure(connector.Preview(n), s); !errors.Is(err, ErrNoProgram) {
		t.Errorf("err %v", err)
	}
	// A node that does not answer is not one without a program.
	n.Handler = func(string) (string, error, bool) { return "", errors.New("the connection broke"), true }
	if _, err := Configure(connector.Preview(n), s); err == nil || errors.Is(err, ErrNoProgram) || !strings.Contains(err.Error(), "connection broke") {
		t.Errorf("a dead node: err %v", err)
	}
}

// Where the text of a rule is for a person, it names the port, the protocol and
// the source.
func TestRule_String(t *testing.T) {
	for want, r := range map[string]Rule{
		"4646/tcp from 10.1.0.0/16":                  {Port: "4646", Proto: "tcp", Source: "10.1.0.0/16"},
		"20000-32000/udp from any source":            {Port: "20000:32000", Proto: "udp"},
		"forwarding to the bridge br0 from fd00::/8": {Forward: true, Bridge: "br0", Source: "fd00::/8"},
	} {
		if got := r.String(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
