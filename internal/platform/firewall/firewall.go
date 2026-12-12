// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package firewall opens the Norca ports on Linux nodes with ufw, firewalld,
// nftables or, as a fallback, iptables. Windows nodes are not configured.
//
// Every rule the deployer adds carries an identifier (ufw, iptables and
// nftables comments), so that a later apply can remove its own rules that
// the plan no longer asks for (e.g. after a CIDR change) without touching
// other rules. New rules are added before stale ones are removed, so a port
// that stays open is never closed in between; the nftables backend writes
// its own table whole, in one transaction.
package firewall

import (
	"fmt"
	"net/netip"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// Ports are the agent ports from the plan.
type Ports struct {
	HTTP, RPC, Serf int

	// Bus and BusCluster are the ports of the system bus of the servers;
	// 0 opens nothing.
	Bus, BusCluster int

	// BusLeafNode is the port of the leaf nodes of the bus. It is opened
	// only with Spec.LeafNodes (to LeafNodeCIDRs) and to
	// Spec.FederationCIDRs; without them a rule the deployer made for the
	// port earlier is removed.
	BusLeafNode int
}

const (
	// Default range of the dynamic allocation ports.
	dynamicLow  = 20000
	dynamicHigh = 32000

	// DefaultBridge is the bridge of the bridge network mode of a client
	// whose configuration does not name one (bridge_network_name): the
	// interface the allocations of that mode are attached to.
	DefaultBridge = "nomad"
	// staleBridge is the interface the rules of earlier deployer versions
	// named: the default bridge of the CNI bridge plugin, which is not the
	// one the client makes. Those rules matched nothing.
	staleBridge = "cni0"

	// idPrefix starts the identifier of every rule the deployer manages.
	idPrefix = "norca:"
	// legacyPrefix starts the ufw comments of earlier deployer versions.
	legacyPrefix = "Norca "

	// FirewalldRecord lists the ports and rich rules the deployer added to
	// firewalld, which has no comments to mark them: one "port <port>/<proto>"
	// or "rich <rule>" per line.
	FirewalldRecord = "/var/lib/norca-deployer/firewalld"
)

// Spec describes what a node needs.
type Spec struct {
	Ports  Ports
	Server bool // the node runs a server: HTTP, RPC and Serf
	Client bool // the node runs a client: allocation ports and CNI forwarding

	// Bridge is the bridge of the client's bridge network mode; empty is
	// DefaultBridge.
	Bridge string

	OpenEphemeral bool
	// DynamicMin/Max is the allocation port range; 0 uses 20000-32000.
	DynamicMin, DynamicMax int

	// Sources; an empty list means any source.
	ClusterCIDRs  []string // RPC and Serf
	APICIDRs      []string // HTTP API
	LeafNodeCIDRs []string // leaf nodes of the bus; default APICIDRs

	// LeafNodes opens Ports.BusLeafNode on the servers: the leaf node
	// listener of the bus is on.
	LeafNodes      bool
	EphemeralCIDRs []string // allocation ports; default ClusterCIDRs

	// FederationCIDRs are the networks of the other regions of a
	// federation: they reach RPC, Serf (tcp and udp) and Ports.BusLeafNode
	// of the servers. Empty opens nothing to them; ClusterCIDRs keep their
	// own rules.
	FederationCIDRs []string

	// DefaultDeny denies incoming traffic by default: the policy drop of
	// the nftables table, or ufw enabled with deny incoming (firewalld
	// denies by default already). SSHPorts are always allowed then, so the
	// deployer cannot lock itself out.
	DefaultDeny bool
	SSHPorts    []int

	// Extra are further ports of the node (static workload ports).
	Extra []Extra

	// HostDNSSources may ask the DNS stub of the host on port 53 (UDP and
	// TCP): the docker0 subnet when systemd-resolved listens there for the
	// containers (consul.dns_forwarding.docker). Empty opens nothing.
	HostDNSSources []string
}

// Extra is a static port or range ("4222" or "4222:4223") of one protocol.
type Extra struct {
	Port, Proto string
	Sources     []string // empty: any
}

// Rule is one allowed inbound port or range from one source.
type Rule struct {
	Port   string // "4647" or "20000:32000"
	Proto  string // tcp or udp
	Source string // CIDR or address; "" = any
	// Forward rules allow forwarded traffic to the CNI bridge: allocation
	// ports in bridge mode are DNATed to the allocation in PREROUTING, so
	// the traffic never reaches INPUT, and FORWARD sees the allocation's own
	// port. Forward rules therefore match the source only, not the port.
	Forward bool
	// Bridge is the bridge a forward rule is for.
	Bridge string
}

// ID identifies a rule: norca:<port>/<proto>:<source|any>, or
// norca:fwd:<source|any> for a forward rule.
func (r Rule) ID() string {
	src := r.Source
	if src == "" {
		src = "any"
	}
	if r.Forward {
		return idPrefix + "fwd:" + src
	}
	return idPrefix + r.Port + "/" + r.Proto + ":" + src
}

func sources(list []string) []string {
	if len(list) == 0 {
		return []string{""}
	}
	return list
}

// bridge returns the bridge of the client's bridge network mode.
func (s Spec) bridge() string {
	if s.Bridge == "" {
		return DefaultBridge
	}
	return s.Bridge
}

// Rules returns the rules the node needs.
func (s Spec) Rules() []Rule {
	var rules []Rule
	add := func(port, proto string, srcs []string, forward bool) {
		for _, src := range sources(srcs) {
			r := Rule{Port: port, Proto: proto, Source: src, Forward: forward}
			if forward {
				r.Bridge = s.bridge()
			}
			rules = append(rules, r)
		}
	}
	if s.DefaultDeny {
		for _, p := range s.SSHPorts {
			add(strconv.Itoa(p), "tcp", nil, false)
		}
	}
	if s.Server {
		add(strconv.Itoa(s.Ports.HTTP), "tcp", s.APICIDRs, false)
		add(strconv.Itoa(s.Ports.RPC), "tcp", s.ClusterCIDRs, false)
		add(strconv.Itoa(s.Ports.Serf), "tcp", s.ClusterCIDRs, false)
		add(strconv.Itoa(s.Ports.Serf), "udp", s.ClusterCIDRs, false)
		// The system bus: nodes connect to the bus port, the servers of
		// the region route to each other on the cluster port.
		if s.Ports.Bus != 0 {
			add(strconv.Itoa(s.Ports.Bus), "tcp", s.ClusterCIDRs, false)
		}
		if s.Ports.BusCluster != 0 {
			add(strconv.Itoa(s.Ports.BusCluster), "tcp", s.ClusterCIDRs, false)
		}
		// Leaf nodes come from outside the cluster, as API clients do.
		if s.LeafNodes && s.Ports.BusLeafNode != 0 {
			leaf := s.LeafNodeCIDRs
			if len(leaf) == 0 {
				leaf = s.APICIDRs
			}
			add(strconv.Itoa(s.Ports.BusLeafNode), "tcp", leaf, false)
		}
		rules = append(rules, s.federationRules(rules)...)
	}
	if s.Client && s.OpenEphemeral {
		eph := s.EphemeralCIDRs
		if len(eph) == 0 {
			eph = s.ClusterCIDRs
		}
		low, high := s.dynamicRange()
		rng := fmt.Sprintf("%d:%d", low, high)
		for _, proto := range []string{"tcp", "udp"} {
			add(rng, proto, eph, false) // host network mode
		}
		add("", "", eph, true) // bridge mode (DNAT to the bridge of the client)
	}
	for _, e := range s.Extra {
		add(e.Port, e.Proto, e.Sources, false)
	}
	if len(s.HostDNSSources) > 0 {
		add("53", "udp", s.HostDNSSources, false)
		add("53", "tcp", s.HostDNSSources, false)
	}
	return rules
}

// federationRules are the rules of a server for FederationCIDRs: RPC, Serf
// (tcp and udp) and the bus leaf port, each source once. A rule that is in
// have already (a source of the cluster that is also one of the federation)
// is not added again.
func (s Spec) federationRules(have []Rule) []Rule {
	if len(s.FederationCIDRs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(have))
	for _, r := range have {
		seen[r.ID()] = true
	}
	type port struct {
		port  int
		proto string
	}
	ports := []port{{s.Ports.RPC, "tcp"}, {s.Ports.Serf, "tcp"}, {s.Ports.Serf, "udp"}, {s.Ports.BusLeafNode, "tcp"}}
	var rules []Rule
	for _, p := range ports {
		if p.port == 0 {
			continue
		}
		for _, src := range s.FederationCIDRs {
			r := Rule{Port: strconv.Itoa(p.port), Proto: p.proto, Source: src}
			if seen[r.ID()] {
				continue
			}
			seen[r.ID()] = true
			rules = append(rules, r)
		}
	}
	return rules
}

func (s Spec) dynamicRange() (int, int) {
	if s.DynamicMin > 0 && s.DynamicMax > 0 {
		return s.DynamicMin, s.DynamicMax
	}
	return dynamicLow, dynamicHigh
}

// Result reports what was done, for the apply output.
type Result struct {
	Backend  string
	Warnings []string
}

// Configure applies the spec on a Linux node.
func Configure(conn connector.Connector, s Spec) (*Result, error) {
	detected, warning := detectSSHPorts(conn)
	s.SSHPorts = mergePorts(s.SSHPorts, detected)
	res, err := configure(conn, s)
	if res != nil && warning != "" {
		res.Warnings = append(res.Warnings, warning)
	}
	return res, err
}

// configure chooses the backend: an active ufw, a running firewalld,
// nftables (nft), with default_deny an installed ufw that it enables, else
// iptables, else none. With another backend than nftables the deployer's
// table becomes the bridge filter where that backend denies incoming traffic
// (ufw, firewalld), and is removed elsewhere (configureBridgeFilter).
func configure(conn connector.Connector, s Spec) (*Result, error) {
	var res *Result
	var err error
	// denies says whether the backend denies incoming traffic: the bridge
	// filter is wanted only then, as everything else is open anyway (the
	// policy of plain iptables stays accept).
	denies := false
	switch {
	case active(conn, "ufw status", "Status: active"):
		res, err = configureUFW(conn, s, false)
		denies = s.DefaultDeny || ufwDeniesIncoming(conn)
	case active(conn, "firewall-cmd --state", "running"):
		res, err = configureFirewalld(conn, s)
		denies = true
	default:
		if nft, ok := lookPath(conn, "nft"); ok {
			return configureNFTables(conn, s, nft)
		}
		switch {
		case s.DefaultDeny && installed(conn, "ufw"):
			res, err = configureUFW(conn, s, true)
			denies = true
		case s.DefaultDeny:
			return nil, fmt.Errorf("default_deny needs nftables (nft), ufw or a running firewalld (install nftables with host_packages)")
		case installed(conn, "iptables"):
			res, err = configureIPTables(conn, s)
		default:
			return &Result{Backend: "none", Warnings: []string{"no ufw, firewalld, nft or iptables found: no firewall rules applied"}}, nil
		}
	}
	if err != nil {
		return res, err
	}
	configureBridgeFilter(conn, s, res, denies)
	return res, nil
}

// ufwDeniesIncoming says whether the default incoming policy of ufw is deny
// or reject (ufw status verbose: "Default: deny (incoming), ...").
func ufwDeniesIncoming(conn connector.Connector) bool {
	out, err := conn.ExecuteCommand("ufw status verbose")
	return err == nil && (strings.Contains(out, "deny (incoming)") || strings.Contains(out, "reject (incoming)"))
}

func active(conn connector.Connector, cmd, marker string) bool {
	bin := strings.Fields(cmd)[0]
	out, err := conn.ExecuteCommand("command -v " + bin + " >/dev/null && " + cmd)
	return err == nil && strings.Contains(out, marker)
}

func installed(conn connector.Connector, bin string) bool {
	_, err := conn.ExecuteCommand("command -v " + bin + " >/dev/null")
	return err == nil
}

// lookPath returns the path of a command of the node; a command found
// without an absolute path (a fake node) is in /usr/sbin.
func lookPath(conn connector.Connector, bin string) (string, bool) {
	out, err := conn.ExecuteCommand("command -v " + bin)
	if err != nil {
		return "", false
	}
	p := strings.TrimSpace(out)
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, " \t\n") {
		p = "/usr/sbin/" + bin
	}
	return p, true
}

// sshPortsCommand lists the TCP ports sshd listens on: with ss when the
// node has it; else (busybox, a minimal image) the port lines of sshd -T and
// the sockets of /proc/net/tcp and tcp6 (a node without IPv6 has no tcp6:
// what tcp holds still counts).
const sshPortsCommand = `if command -v ss >/dev/null 2>&1; then echo ss; ss -Htlnp 2>/dev/null | grep '"sshd"' || true; ` +
	`else echo proc; sshd -T 2>/dev/null | awk '$1 == "port" { print "port " $2 }'; cat /proc/net/tcp /proc/net/tcp6 2>/dev/null || true; fi`

// detectSSHPorts returns the TCP ports sshd listens on. Without ss it takes
// port 22 and the ports of sshd -T that a socket listens on; when it finds
// none, or the listing fails, it returns port 22 and a warning: with
// default_deny no SSH port would lock the deployer out of the node.
func detectSSHPorts(conn connector.Connector) ([]int, string) {
	out, err := conn.ExecuteCommand(sshPortsCommand)
	if err != nil {
		return []int{22}, fmt.Sprintf("the ports of sshd could not be listed (%v): port 22 is assumed", err)
	}
	if first, rest, _ := strings.Cut(out, "\n"); strings.TrimSpace(first) == "proc" {
		if ports := listeningSSHPorts(rest); len(ports) > 0 {
			return ports, ""
		}
		return []int{22}, "the ports of sshd could not be found (no ss, no listening socket of sshd in /proc/net/tcp): port 22 is assumed"
	}
	return parseSS(out), ""
}

// listeningSSHPorts reads the port lines of sshd -T and the lines of
// /proc/net/tcp*: the ports of sshd (22 and those of its configuration)
// that a socket listens on (state 0A).
func listeningSSHPorts(out string) []int {
	candidates := map[int]bool{22: true}
	listening := map[int]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "port" {
			if p, err := strconv.Atoi(f[1]); err == nil {
				candidates[p] = true
			}
			continue
		}
		if len(f) < 4 || f[3] != "0A" {
			continue
		}
		if i := strings.LastIndex(f[1], ":"); i >= 0 {
			if p, err := strconv.ParseInt(f[1][i+1:], 16, 32); err == nil {
				listening[int(p)] = true
			}
		}
	}
	var ports []int
	for p := range candidates {
		if listening[p] {
			ports = append(ports, p)
		}
	}
	sort.Ints(ports)
	return ports
}

// parseSS reads the lines of ss -Htlnp of sshd.
func parseSS(out string) []int {
	var ports []int
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		local := f[3]
		if _, after, ok := strings.CutLast(local, ":"); ok {
			if p, err := strconv.Atoi(after); err == nil {
				ports = append(ports, p)
			}
		}
	}
	return ports
}

func mergePorts(a, b []int) []int {
	set := map[int]bool{}
	var res []int
	for _, p := range append(append([]int{}, a...), b...) {
		if p > 0 && !set[p] {
			set[p] = true
			res = append(res, p)
		}
	}
	sort.Ints(res)
	return res
}

func (res *Result) run(conn connector.Connector, cmd string) {
	if out, err := conn.ExecuteCommand(cmd); err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%s: %s", cmd, strings.TrimSpace(out)))
	}
}

// ---------------------------------------------------------------------------
// ufw
// ---------------------------------------------------------------------------

// ufwSpec is the rule in the form `ufw show added` prints it, without the
// comment.
func ufwSpec(r Rule) string {
	src := ufwSource(r.Source)
	if r.Forward {
		if src == "" {
			return "route allow out on " + r.Bridge
		}
		return "route allow out on " + r.Bridge + " from " + src
	}
	if src == "" {
		return "allow " + r.Port + "/" + r.Proto
	}
	return "allow from " + src + " to any port " + r.Port + " proto " + r.Proto
}

// ufwSource writes a source the way ufw stores and prints it: a single host
// without /32 or /128, a network with its host bits zeroed, IPv6 in its
// short form. A source that is not an address is left as it is.
func ufwSource(src string) string {
	if p, err := netip.ParsePrefix(src); err == nil {
		if p.IsSingleIP() {
			return p.Addr().String()
		}
		return p.Masked().String()
	}
	if a, err := netip.ParseAddr(src); err == nil {
		return a.String()
	}
	return src
}

// normalizeUFWSpec writes a rule the way `ufw show added` prints it: the
// source as ufwSource does, and no source at all for 0.0.0.0/0 or ::/0,
// which ufw stores as "anywhere" of that family. The comparison with the
// wanted rules then does not depend on whether ufw rewrote the rule.
func normalizeUFWSpec(spec string) string {
	f := strings.Fields(spec)
	for i := 1; i < len(f); i++ {
		if f[i-1] == "from" {
			f[i] = ufwSource(f[i])
		}
	}
	switch {
	case len(f) == 9 && f[0] == "allow" && f[1] == "from" && isAnySource(f[2]) &&
		f[3] == "to" && f[4] == "any" && f[5] == "port" && f[7] == "proto":
		return "allow " + f[6] + "/" + f[8]
	case len(f) == 7 && f[0] == "route" && f[5] == "from" && isAnySource(f[6]):
		return strings.Join(f[:5], " ")
	}
	return strings.Join(f, " ")
}

// isAnySource says whether a source is every address of a family
// (0.0.0.0/0 or ::/0).
func isAnySource(src string) bool {
	p, err := netip.ParsePrefix(src)
	return err == nil && p.Bits() == 0
}

// ufwFamilies are the address families a ufw rule is stored for: a rule
// without a source is stored for both, one with a source for the family of
// the source.
type ufwFamilies uint8

const (
	ufwV4 ufwFamilies = 1 << iota
	ufwV6
	ufwBoth = ufwV4 | ufwV6
)

// ruleFamilies returns the families ufw stores a rule from src for.
func ruleFamilies(src string) ufwFamilies {
	switch {
	case src == "":
		return ufwBoth
	case strings.Contains(src, ":"):
		return ufwV6
	}
	return ufwV4
}

// ufwFamilySpec writes a rule that `ufw show added` prints without a source
// ("allow 4646/tcp", "route allow out on nomad") for one family only, with
// anySource 0.0.0.0/0 or ::/0, so that deleting it leaves the rule of the
// other family alone. Other rules give "".
func ufwFamilySpec(printed, anySource string) string {
	f := strings.Fields(printed)
	switch {
	case len(f) == 5 && f[0] == "route" && f[1] == "allow":
		return printed + " from " + anySource
	case len(f) == 2 && f[0] == "allow":
		port, proto, ok := strings.Cut(f[1], "/")
		if ok {
			return "allow from " + anySource + " to any port " + port + " proto " + proto
		}
	}
	return ""
}

// ufwEgress lets allocations in bridge mode reach the network.
func ufwEgress(bridge string) string { return "route allow in on " + bridge }

func configureUFW(conn connector.Connector, s Spec, enable bool) (*Result, error) {
	res := &Result{Backend: "ufw"}

	// The rules as they are, before anything is added: the deployer's own
	// (with an identifier) and the others.
	out, _ := conn.ExecuteCommand("ufw show added")
	type addedRule struct{ spec, comment string }
	var existing []addedRule
	foreign := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		spec, comment, ok := splitUFWLine(strings.TrimSpace(line))
		if !ok {
			continue
		}
		existing = append(existing, addedRule{spec, comment})
		if !ownComment(comment) {
			foreign[normalizeUFWSpec(spec)] = true
		}
	}

	// want holds the wanted rules as `ufw show added` prints them, with the
	// families they are wanted for; wantIDs the comments they get.
	want := map[string]ufwFamilies{}
	wantIDs := map[string]bool{}
	allow := func(spec, id string, families ufwFamilies) {
		printed := normalizeUFWSpec(spec)
		want[printed] |= families
		wantIDs[id] = true
		// The same rule of the administrator already allows it; adding it
		// with a comment would rewrite the administrator's comment, and the
		// rule would be deleted as the deployer's later.
		if !foreign[printed] {
			res.run(conn, "ufw "+spec+" comment "+connector.ShellQuote(id))
		}
	}
	for _, r := range s.Rules() {
		allow(ufwSpec(r), r.ID(), ruleFamilies(r.Source))
	}
	if s.Client {
		allow(ufwEgress(s.bridge()), idPrefix+"cni-egress", ufwBoth)
	}
	// ufw stays on with deny incoming when default_deny is turned off (the
	// deployer does not turn it off), so the SSH rules it made for
	// default_deny stay too; without them every new SSH connection would be
	// refused.
	for _, p := range s.SSHPorts {
		want[ufwSpec(Rule{Port: strconv.Itoa(p), Proto: "tcp"})] |= ufwBoth
	}

	// Remove the deployer's rules the plan no longer asks for.
	deleted := map[string]bool{}
	remove := func(spec string) {
		if deleted[spec] {
			return
		}
		deleted[spec] = true
		if after, ok := strings.CutPrefix(spec, "route "); ok {
			res.run(conn, "ufw route delete "+after)
		} else {
			res.run(conn, "ufw delete "+spec)
		}
	}
	for _, r := range existing {
		if !ownComment(r.comment) {
			continue
		}
		printed := normalizeUFWSpec(r.spec)
		families, wanted := want[printed]
		switch {
		case !wanted:
			remove(r.spec)
		case families != ufwBoth && !wantIDs[r.comment]:
			// ufw prints a rule without a source alike for IPv4, IPv6 and
			// both; a comment the plan does not give is that of a rule the
			// plan no longer asks for in one family (the add rewrote the
			// comment of the rule it wants). Delete the other family by its
			// own form, never the rule the plan keeps.
			if families&ufwV4 == 0 {
				if spec := ufwFamilySpec(printed, "0.0.0.0/0"); spec != "" {
					remove(spec)
				}
			}
			if families&ufwV6 == 0 {
				if spec := ufwFamilySpec(printed, "::/0"); spec != "" {
					remove(spec)
				}
			}
		}
	}

	if policy, _ := conn.ExecuteCommand(`grep -s '^DEFAULT_FORWARD_POLICY=' /etc/default/ufw`); strings.Contains(policy, "ACCEPT") {
		res.Warnings = append(res.Warnings, "DEFAULT_FORWARD_POLICY is ACCEPT in /etc/default/ufw (set by an earlier deployer version?): "+
			"ufw does not filter forwarded traffic, so its route rules restrict nothing; set it back to DROP. "+
			"ephemeral_cidrs limits allocations in bridge mode through the nftables table "+NFTTable+", not through this policy")
	}

	if enable || s.DefaultDeny {
		res.run(conn, "ufw default deny incoming")
		// The outgoing policy of a ufw that was already active is the
		// administrator's.
		if enable {
			res.run(conn, "ufw default allow outgoing")
		}
		res.run(conn, "ufw --force enable")
	} else {
		res.run(conn, "ufw reload")
	}
	return res, nil
}

// ownComment says whether a ufw comment marks a rule of the deployer (of this
// or an earlier version).
func ownComment(comment string) bool {
	return strings.HasPrefix(comment, idPrefix) || strings.HasPrefix(comment, legacyPrefix)
}

// splitUFWLine splits a line of `ufw show added` ("ufw allow ... comment
// 'x'") into the rule and the comment.
func splitUFWLine(line string) (spec, comment string, ok bool) {
	if !strings.HasPrefix(line, "ufw ") {
		return "", "", false
	}
	spec = strings.TrimPrefix(line, "ufw ")
	if i := strings.Index(spec, " comment "); i >= 0 {
		comment = strings.Trim(spec[i+len(" comment "):], `'"`)
		spec = spec[:i]
	}
	return spec, comment, true
}

// ---------------------------------------------------------------------------
// firewalld
// ---------------------------------------------------------------------------

func firewalldRich(r Rule) string {
	family := "ipv4"
	if strings.Contains(r.Source, ":") {
		family = "ipv6"
	}
	return fmt.Sprintf(`rule family="%s" source address="%s" port port="%s" protocol="%s" accept`,
		family, r.Source, strings.Replace(r.Port, ":", "-", 1), r.Proto)
}

func configureFirewalld(conn connector.Connector, s Spec) (*Result, error) {
	res := &Result{Backend: "firewalld"}
	wantPorts := map[string]bool{}
	wantRich := map[string]bool{}
	managed := map[string]bool{} // ports the deployer owns
	for _, p := range []int{s.Ports.HTTP, s.Ports.RPC, s.Ports.Serf, s.Ports.Bus, s.Ports.BusCluster, s.Ports.BusLeafNode} {
		if p != 0 {
			managed[strconv.Itoa(p)] = true
		}
	}
	// The default range and the configured one, so that a changed range
	// replaces the old rule.
	managed[fmt.Sprintf("%d-%d", dynamicLow, dynamicHigh)] = true
	low, high := s.dynamicRange()
	managed[fmt.Sprintf("%d-%d", low, high)] = true
	for _, e := range s.Extra {
		managed[strings.Replace(e.Port, ":", "-", 1)] = true
	}

	for _, r := range s.Rules() {
		if r.Forward {
			// firewalld filters forwarding to the trusted zone of the
			// bridge itself.
			continue
		}
		if r.Source == "" {
			p := strings.Replace(r.Port, ":", "-", 1) + "/" + r.Proto
			wantPorts[p] = true
			res.run(conn, "firewall-cmd --permanent --add-port="+p)
		} else {
			rich := firewalldRich(r)
			wantRich[rich] = true
			res.run(conn, "firewall-cmd --permanent --add-rich-rule="+connector.ShellQuote(rich))
		}
	}
	if s.Client {
		res.run(conn, "firewall-cmd --permanent --zone=trusted --add-interface="+s.bridge())
		// The masquerade of a zone applies to traffic leaving through its
		// interfaces: on the bridge it would hide the source of every
		// connection into an allocation. The CNI bridge masquerades the
		// traffic of the allocations itself (ipMasq); the one earlier
		// deployer versions set here is removed.
		if _, err := conn.ExecuteCommand("firewall-cmd --permanent --zone=trusted --query-masquerade"); err == nil {
			res.run(conn, "firewall-cmd --permanent --zone=trusted --remove-masquerade")
		}
		// The interface earlier deployer versions put there.
		if s.bridge() != staleBridge {
			if _, err := conn.ExecuteCommand("firewall-cmd --permanent --zone=trusted --query-interface=" + staleBridge); err == nil {
				res.run(conn, "firewall-cmd --permanent --zone=trusted --remove-interface="+staleBridge)
			}
		}
	}

	// Remove Norca ports and rich rules the plan no longer asks for: the
	// ports of the plan and those the deployer recorded earlier (an old
	// extra port, an old HTTP port, a replaced range), never an SSH port
	// (firewalld denies by default).
	recPorts, recRich := readFirewalldRecord(conn)
	keep := map[string]bool{}
	for _, p := range s.SSHPorts {
		keep[strconv.Itoa(p)+"/tcp"] = true
	}
	out, _ := conn.ExecuteCommand("firewall-cmd --permanent --list-ports")
	for p := range strings.FieldsSeq(out) {
		port, _, _ := strings.Cut(p, "/")
		if (managed[port] || recPorts[p]) && !wantPorts[p] && !keep[p] {
			res.run(conn, "firewall-cmd --permanent --remove-port="+p)
		}
	}
	out, _ = conn.ExecuteCommand("firewall-cmd --permanent --list-rich-rules")
	for rich := range strings.SplitSeq(out, "\n") {
		rich = strings.TrimSpace(rich)
		if rich == "" || wantRich[rich] {
			continue
		}
		if recRich[rich] {
			res.run(conn, "firewall-cmd --permanent --remove-rich-rule="+connector.ShellQuote(rich))
			continue
		}
		for port := range managed {
			if strings.Contains(rich, `port port="`+port+`"`) {
				res.run(conn, "firewall-cmd --permanent --remove-rich-rule="+connector.ShellQuote(rich))
				break
			}
		}
	}
	writeFirewalldRecord(conn, res, wantPorts, wantRich)
	res.run(conn, "firewall-cmd --reload")
	return res, nil
}

// readFirewalldRecord reads the ports and rich rules the deployer added to
// firewalld earlier; a node without the record has none.
func readFirewalldRecord(conn connector.Connector) (ports, rich map[string]bool) {
	ports, rich = map[string]bool{}, map[string]bool{}
	data, err := conn.ReadFile(FirewalldRecord)
	if err != nil {
		return ports, rich
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		kind, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch kind {
		case "port":
			ports[value] = true
		case "rich":
			rich[value] = true
		}
	}
	return ports, rich
}

// writeFirewalldRecord records the ports and rich rules the plan asks for,
// for the cleanup of a later apply; a failure is a warning.
func writeFirewalldRecord(conn connector.Connector, res *Result, ports, rich map[string]bool) {
	var lines []string
	for p := range ports {
		lines = append(lines, "port "+p)
	}
	for r := range rich {
		lines = append(lines, "rich "+r)
	}
	sort.Strings(lines)
	content := strings.Join(lines, "\n")
	if content != "" {
		content += "\n"
	}
	err := conn.MkdirAll(path.Dir(FirewalldRecord), 0o700)
	if err == nil {
		_, err = connector.SyncFile(conn, FirewalldRecord, []byte(content), 0o600)
	}
	if err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("the record of the firewalld rules (%s) was not written: %v; "+
			"a port the plan drops later may stay open", FirewalldRecord, err))
	}
}

// ---------------------------------------------------------------------------
// iptables (fallback; rules are not persisted across reboots)
// ---------------------------------------------------------------------------

func iptablesRule(r Rule) string {
	src := ""
	if r.Source != "" {
		src = " -s " + r.Source
	}
	if r.Forward {
		return fmt.Sprintf("FORWARD -o %s%s -m comment --comment %s -j ACCEPT", r.Bridge, src, r.ID())
	}
	return fmt.Sprintf("INPUT%s -p %s --dport %s -m comment --comment %s -j ACCEPT", src, r.Proto, r.Port, r.ID())
}

// legacyIPTables are the untagged rules of earlier deployer versions.
func legacyIPTables(p Ports) []string {
	rng := fmt.Sprintf("%d:%d", dynamicLow, dynamicHigh)
	return []string{
		fmt.Sprintf("INPUT -p tcp --dport %d -j ACCEPT", p.HTTP),
		fmt.Sprintf("INPUT -p tcp --dport %d -j ACCEPT", p.RPC),
		fmt.Sprintf("INPUT -p tcp --dport %d -j ACCEPT", p.Serf),
		fmt.Sprintf("INPUT -p udp --dport %d -j ACCEPT", p.Serf),
		"INPUT -p tcp --dport " + rng + " -j ACCEPT",
		"INPUT -p udp --dport " + rng + " -j ACCEPT",
	}
}

func configureIPTables(conn connector.Connector, s Spec) (*Result, error) {
	res := &Result{Backend: "iptables"}
	// IPv6 traffic goes through ip6tables: a rule with an IPv6 source is
	// for ip6tables only, a rule for any source is for both. A kernel
	// without IPv6 (ipv6.disable=1) has the binary but no table: ip6tables
	// fails there, so it is used only when it can list its INPUT chain.
	tools := []string{"iptables"}
	if installed(conn, "ip6tables") {
		if _, err := conn.ExecuteCommand("ip6tables -S INPUT"); err == nil {
			tools = append(tools, "ip6tables")
		}
	}
	want := map[string]map[string]bool{}
	for _, tool := range tools {
		want[tool] = map[string]bool{}
	}
	ensure := func(tool, id, rule string) {
		want[tool][id] = true
		res.run(conn, tool+" -C "+rule+" 2>/dev/null || "+tool+" -I "+rule)
	}
	var noIP6 []string
	for _, r := range s.Rules() {
		v6 := strings.Contains(r.Source, ":")
		if v6 && len(tools) == 1 {
			noIP6 = append(noIP6, r.ID())
			continue
		}
		for _, tool := range tools {
			if r.Source == "" || v6 == (tool == "ip6tables") {
				ensure(tool, r.ID(), iptablesRule(r))
			}
		}
	}
	if len(noIP6) > 0 {
		res.Warnings = append(res.Warnings, "no ip6tables on the node, or no IPv6 in its kernel: the rules with an IPv6 source are not applied ("+
			strings.Join(noIP6, ", ")+")")
	}
	if s.Client {
		id := idPrefix + "cni-egress"
		for _, tool := range tools {
			ensure(tool, id, "FORWARD -i "+s.bridge()+" -m comment --comment "+id+" -j ACCEPT")
		}
	}

	// Remove tagged rules the plan no longer asks for, and legacy rules.
	for _, tool := range tools {
		for _, chain := range []string{"INPUT", "FORWARD"} {
			out, _ := conn.ExecuteCommand(tool + " -S " + chain)
			for line := range strings.SplitSeq(out, "\n") {
				line = strings.TrimSpace(line)
				i := strings.Index(line, "--comment ")
				if !strings.HasPrefix(line, "-A ") || i < 0 {
					continue
				}
				id := strings.Trim(strings.Fields(line[i+len("--comment "):])[0], `"`)
				// A rule of an earlier deployer version for the wrong bridge
				// has the identifier of the rule that replaces it.
				isStale := s.bridge() != staleBridge &&
					(strings.Contains(line, " -o "+staleBridge+" ") || strings.Contains(line, " -i "+staleBridge+" "))
				if strings.HasPrefix(id, idPrefix) && (!want[tool][id] || isStale) {
					res.run(conn, tool+" -D "+strings.TrimPrefix(line, "-A "))
				}
			}
		}
	}
	for _, rule := range legacyIPTables(s.Ports) {
		res.run(conn, "while iptables -C "+rule+" 2>/dev/null; do iptables -D "+rule+"; done")
	}
	for _, rule := range []string{"FORWARD -i cni0 -j ACCEPT", "FORWARD -o cni0 -j ACCEPT"} {
		res.run(conn, "while iptables -C "+rule+" 2>/dev/null; do iptables -D "+rule+"; done")
	}

	if out, _ := conn.ExecuteCommand("iptables -S INPUT | head -1"); strings.Contains(out, "-P INPUT ACCEPT") {
		res.Warnings = append(res.Warnings, "the iptables INPUT policy is ACCEPT, so these rules restrict nothing; "+
			"install nftables (nft) or ufw and set tuning.firewall.default_deny to filter traffic")
	}
	return res, nil
}
