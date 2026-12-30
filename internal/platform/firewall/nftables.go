// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The nftables backend: a table of its own, inet norca, that the deployer
// owns. Every apply writes the whole table into NFTRulesetPath and loads
// it with one nft -f, an atomic transaction: the file deletes the table it
// replaces, so no rule of an earlier plan stays and no other table is
// touched. A boot unit (NFTUnitPath, systemd hosts) or an OpenRC service
// of the boot runlevel (NFTInitScriptPath, Alpine) loads the file again at
// boot.
//
// The input chain holds the rules of the spec; with default_deny its
// policy is drop and it lets in what a host needs (loopback, replies, ICMP,
// DHCP replies) and the SSH ports. The forward chain filters only new
// connections into the bridge of the client (its policy stays accept, so
// the forwarding of Docker and other bridges is left alone): with
// default_deny they come from the sources of the bridge mode rules only.
// A packet must pass every table of a hook, so the policy drop of this
// table filters traffic that other tables accept.
//
// With ufw or firewalld the same table, file and boot unit or service hold
// the bridge filter (RenderNFTablesBridgeFilter): the forward chain alone.
const (
	// NFTTable is the table of the deployer.
	NFTTable = "inet norca"
	// NFTRulesetPath is the ruleset the deployer writes and loads.
	NFTRulesetPath = "/etc/nftables.d/norca.nft"
	// NFTUnitPath loads NFTRulesetPath at boot.
	NFTUnitPath = "/etc/systemd/system/" + nftUnit
	nftUnit     = "norca-nftables.service"
	// NFTInitScriptPath loads NFTRulesetPath at boot on OpenRC hosts; it is
	// a service of the boot runlevel.
	NFTInitScriptPath = "/etc/init.d/" + nftService
	nftService        = "norca-nftables"
	nftDir            = "/etc/nftables.d"
)

var (
	// nftPortRe is a port or a range ("4222" or "4222:4223").
	nftPortRe = regexp.MustCompile(`^[0-9]{1,5}(:[0-9]{1,5})?$`)
	// nftSourceRe is an address or a prefix of IPv4 or IPv6.
	nftSourceRe = regexp.MustCompile(`^[0-9A-Fa-f.:]+(/[0-9]{1,3})?$`)
	// nftIfaceRe is the name of a network interface.
	nftIfaceRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,15}$`)
)

// RenderNFTables renders the ruleset of a spec: the table inet norca,
// written whole. The words of the rules are checked, so that a value of
// the plan cannot change the ruleset.
func RenderNFTables(s Spec) (string, error) {
	return renderNFTables(s, false)
}

// RenderNFTablesBridgeFilter renders the bridge filter of the ufw and
// firewalld backends: the table inet norca, written whole, with the forward
// chain of RenderNFTables only. It drops new connections into the bridge of
// the client from other sources than those of the bridge mode rules, with
// or without default_deny: it is loaded only where the backend denies
// incoming traffic. ufw and firewalld filter the input side, so the table
// has no input chain. The client's CNI chain accepts every source into the
// bridge before the forward rules of ufw and firewalld are looked at, and a
// drop of one table is final whatever another one accepts.
func RenderNFTablesBridgeFilter(s Spec) (string, error) {
	return renderNFTables(s, true)
}

func renderNFTables(s Spec, bridgeOnly bool) (string, error) {
	bridge := s.bridge()
	if !nftIfaceRe.MatchString(bridge) {
		return "", fmt.Errorf("the bridge %q is no interface name", bridge)
	}
	var input, forward []string
	for _, r := range s.Rules() {
		if bridgeOnly && !r.Forward {
			continue
		}
		match, err := nftSource(r.Source, r.ID())
		if err != nil {
			return "", err
		}
		comment := ` comment "` + r.ID() + `"`
		if r.Forward {
			forward = append(forward, `oifname "`+bridge+`" `+match+"accept"+comment)
			continue
		}
		if !nftPortRe.MatchString(r.Port) || (r.Proto != "tcp" && r.Proto != "udp") {
			return "", fmt.Errorf("rule %s has no port and protocol nftables takes", r.ID())
		}
		input = append(input, match+r.Proto+" dport "+strings.Replace(r.Port, ":", "-", 1)+" accept"+comment)
	}
	// A static port of extra_ports may be mapped into the bridge (a
	// workload in bridge mode): its sources reach it through the bridge
	// filter, at the port the connection was made to, before the mapping
	// changed it, and no other port of the bridge.
	if s.Client {
		for _, e := range s.Extra {
			if !nftPortRe.MatchString(e.Port) || (e.Proto != "tcp" && e.Proto != "udp") {
				return "", fmt.Errorf("extra port %s/%s has no port and protocol nftables takes", e.Port, e.Proto)
			}
			for _, src := range sources(e.Sources) {
				id := Rule{Port: e.Port, Proto: e.Proto, Source: src}.ID()
				id = idPrefix + "fwd:" + strings.TrimPrefix(id, idPrefix)
				match, err := nftSource(src, id)
				if err != nil {
					return "", err
				}
				forward = append(forward, `oifname "`+bridge+`" `+match+"meta l4proto "+e.Proto+" ct original proto-dst "+
					strings.Replace(e.Port, ":", "-", 1)+` accept comment "`+id+`"`)
			}
		}
	}

	var b strings.Builder
	b.WriteString("# Managed by norca-deployer. Do not edit: the deployer writes the table\n")
	b.WriteString("# " + NFTTable + " whole on every apply, and loads this file at boot.\n")
	if bridgeOnly {
		b.WriteString("# The filter of bridge mode only: ufw or firewalld filter the input side.\n")
	}
	// Declaring the table first makes the delete work when it does not
	// exist yet: the file is one transaction either way.
	b.WriteString("table " + NFTTable + "\n")
	b.WriteString("delete table " + NFTTable + "\n")
	b.WriteString("table " + NFTTable + " {\n")
	if !bridgeOnly {
		writeInputChain(&b, input, s.DefaultDeny)
	}
	if s.Client {
		writeForwardChain(&b, bridge, forward, s.DefaultDeny || bridgeOnly)
	}
	b.WriteString("}\n")
	return b.String(), nil
}

// nftSource is the match of the source src of the rule id: "" for any
// source, else "ip saddr <src> " or "ip6 saddr <src> ".
func nftSource(src, id string) (string, error) {
	if src == "" {
		return "", nil
	}
	if !nftSourceRe.MatchString(src) {
		return "", fmt.Errorf("source %q of rule %s is no address or prefix", src, id)
	}
	family := "ip"
	if strings.Contains(src, ":") {
		family = "ip6"
	}
	return family + " saddr " + src + " ", nil
}

// writeInputChain writes the input chain: with deny its policy is drop and
// it lets in what a host needs before the rules.
func writeInputChain(b *strings.Builder, rules []string, deny bool) {
	policy := "accept"
	if deny {
		policy = "drop"
	}
	b.WriteString("\tchain input {\n")
	b.WriteString("\t\ttype filter hook input priority filter; policy " + policy + ";\n")
	if deny {
		// icmpv6 and not ipv6-icmp: nft has that name itself. The other one it
		// looks up in /etc/protocols, which a minimal Debian does not have.
		for _, l := range []string{
			`iifname "lo" accept`,
			"ct state established,related accept",
			"ct state invalid drop",
			"meta l4proto { icmp, icmpv6 } accept",
			"udp sport 67 udp dport 68 accept",
			"udp sport 547 udp dport 546 accept",
		} {
			b.WriteString("\t\t" + l + "\n")
		}
	}
	for _, l := range rules {
		b.WriteString("\t\t" + l + "\n")
	}
	b.WriteString("\t}\n")
}

// writeForwardChain writes the forward chain of the bridge: its policy stays
// accept (Docker and other bridges are left alone); with filter, new
// connections into the bridge from other sources than those of the rules
// are dropped, while replies and traffic between allocations pass.
func writeForwardChain(b *strings.Builder, bridge string, rules []string, filter bool) {
	b.WriteString("\tchain forward {\n")
	b.WriteString("\t\ttype filter hook forward priority filter; policy accept;\n")
	if filter {
		b.WriteString("\t\t" + `oifname "` + bridge + `" ct state established,related accept` + "\n")
		b.WriteString("\t\t" + `oifname "` + bridge + `" iifname "` + bridge + `" accept` + "\n")
	}
	for _, l := range rules {
		b.WriteString("\t\t" + l + "\n")
	}
	if filter {
		b.WriteString("\t\t" + `oifname "` + bridge + `" ct state new drop` + "\n")
	}
	b.WriteString("\t}\n")
}

// nftUnitFile is the boot unit of the ruleset. It runs early, before the
// network, and after nftables.service, whose ruleset may start with flush
// ruleset, and after the firewalls next to which the bridge filter is
// loaded (firewalld, ufw), so that it comes last. After= only orders: it
// pulls none of them in, and a unit that is not installed is ignored.
func nftUnitFile(nft string) string {
	return `# Managed by norca-deployer. Do not edit.
[Unit]
Description=Norca firewall rules (nftables table ` + NFTTable + `)
Wants=network-pre.target
Before=network-pre.target shutdown.target
After=nftables.service firewalld.service ufw.service
Conflicts=shutdown.target
DefaultDependencies=no

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=` + nft + ` -f ` + NFTRulesetPath + `

[Install]
WantedBy=sysinit.target
`
}

// NFTInitScript is the OpenRC service that loads the ruleset at boot:
// before the network, and after the nftables service, whose ruleset starts
// with flush ruleset, and after the firewalld and ufw services (after only
// orders; a service that is not installed is ignored). The deployer does
// not enable the nftables service of
// Alpine: its default ruleset drops what it does not list, SSH included.
func NFTInitScript(nft string) string {
	return `#!/sbin/openrc-run
# Managed by norca-deployer. Do not edit.
description="Norca firewall rules (nftables table ` + NFTTable + `)"

depend() {
	need localmount
	after nftables iptables ip6tables firewalld ufw
	before net
}

start() {
	ebegin "Loading the nftables table ` + NFTTable + `"
	` + nft + ` -f ` + NFTRulesetPath + `
	eend $?
}
`
}

// configureNFTables writes and loads the table of the spec and makes the
// boot unit (systemd) or the boot service (OpenRC) load it again. A ruleset
// that cannot be loaded fails the node with default_deny and is a warning
// otherwise.
func configureNFTables(conn connector.Connector, s Spec, nft string) (*Result, error) {
	res := &Result{Backend: "nftables"}
	ruleset, err := RenderNFTables(s)
	if err != nil {
		return nil, err
	}
	if err := installNFTables(conn, res, ruleset, nft, s.NFTLines); err != nil {
		if _, refused := errors.AsType[*nftLoadError](err); !refused {
			return nil, err
		}
		if s.DefaultDeny {
			return nil, fmt.Errorf("default_deny: %w", err)
		}
		res.Warnings = append(res.Warnings, err.Error())
		return res, nil
	}
	if !s.DefaultDeny {
		res.Warnings = append(res.Warnings, "the input policy of the nftables table "+NFTTable+" is accept, so its rules restrict nothing; "+
			"set tuning.firewall.default_deny to filter traffic")
	}
	return res, nil
}

// nftLoadError is a ruleset nft refused to load.
type nftLoadError struct{ msg string }

func (e *nftLoadError) Error() string { return e.msg }

// nftBootError is a loaded ruleset whose boot unit or service could not be
// set up: the table works until the next reboot.
type nftBootError struct{ err error }

func (e *nftBootError) Error() string { return e.err.Error() }
func (e *nftBootError) Unwrap() error { return e.err }

// installNFTables writes the ruleset to NFTRulesetPath, loads it, and makes
// the boot unit (systemd) or the boot service (OpenRC) load it again. A
// ruleset nft refuses is an *nftLoadError, and nothing is set up for the
// boot; a loaded ruleset whose boot unit or service could not be written is
// an *nftBootError; another error is a file written before the load.
func installNFTables(conn connector.Connector, res *Result, ruleset, nft string, known *NFTLines) error {
	if err := conn.MkdirAll(nftDir, 0o755); err != nil {
		return fmt.Errorf("failed to create %s: %w", nftDir, err)
	}
	written, err := connector.SyncFile(conn, NFTRulesetPath, []byte(ruleset), 0o644)
	if err != nil {
		return err
	}
	// The table is loaded on every apply: it may have been flushed (a
	// restart of nftables.service) since the file was written.
	if _, ok := conn.(*connector.PreviewConn); ok {
		// The changed file says already that the table is loaded.
		if !written {
			res.reloadNFTables(conn, ruleset, known)
		}
	} else if out, err := connector.Change(conn, "the nftables table "+NFTTable+" is loaded", "nft -f "+NFTRulesetPath); err != nil {
		return &nftLoadError{msg: fmt.Sprintf("nft -f %s failed: %s", NFTRulesetPath, strings.TrimSpace(out))}
	}
	if _, err := connector.Query(conn, "[ -d /run/systemd/system ] && command -v systemctl >/dev/null"); err == nil {
		changed, err := connector.SyncFile(conn, NFTUnitPath, []byte(nftUnitFile(nft)), 0o644)
		if err != nil {
			return &nftBootError{err}
		}
		if changed {
			res.run(conn, change{what: "systemd reads its units again"}, "systemctl daemon-reload")
		}
		enabled := "systemctl is-enabled --quiet " + nftUnit
		res.run(conn, change{what: nftUnit + " starts at boot", needed: lacks(conn, enabled)}, enabled+" || systemctl enable --quiet "+nftUnit)
	} else if _, err := connector.Query(conn, "[ -d /run/openrc ] && command -v rc-update >/dev/null"); err == nil {
		if _, err := connector.SyncFile(conn, NFTInitScriptPath, []byte(NFTInitScript(nft)), 0o755); err != nil {
			return &nftBootError{err}
		}
		enabled := "[ -e /etc/runlevels/boot/" + nftService + " ]"
		res.run(conn, change{what: nftService + " starts at boot", needed: lacks(conn, enabled)}, enabled+" || rc-update add "+nftService+" boot >/dev/null")
	} else {
		res.Warnings = append(res.Warnings, "neither systemd nor OpenRC runs: "+NFTRulesetPath+" is not loaded at boot by the deployer")
	}
	return nil
}

// bridgeFilterRemedy ends the warnings of a node whose bridge mode is not
// filtered.
const bridgeFilterRemedy = "install nftables with host_packages"

// configureBridgeFilter loads the bridge filter (RenderNFTablesBridgeFilter)
// for ufw and firewalld, whose own forward rules the client's CNI chain
// overrides: when the backend denies incoming traffic and not every source may
// reach bridge mode. With default_deny that is so as well when the plan opens
// no allocation ports: then only the sources of the extra ports come in.
// Without default_deny such a plan asks for no filter. The rules stay as they
// are, and a warning says what is open, as the policy of ufw or firewalld lets
// a person believe that it is closed.
//
// Where the filter is not wanted the table of an earlier nftables apply is
// removed, whose input chain would filter what the backend lets in; the bridge
// filter, when it is wanted, replaces that table whole.
//
// A node without nft, or one whose nft refuses the table, is not filtered:
// a warning names the gap (and, without nft, the remedy), and the node does
// not fail, as ufw or firewalld filter the input side anyway. A table that
// is loaded but not set up for the boot stays loaded, with a warning.
func configureBridgeFilter(conn connector.Connector, s Spec, res *Result, denies bool) {
	reached := fmt.Sprintf("the client's CNI chain accepts them on the bridge %s before %s filters", s.bridge(), res.Backend)
	switch {
	case !denies, !s.Client, s.anySourceToBridge():
		removeNFTables(conn, res)
		return
	case !s.DefaultDeny && !s.OpenEphemeral:
		low, high := s.dynamicRange()
		res.Warnings = append(res.Warnings, fmt.Sprintf("every source reaches the mapped ports of allocations in bridge mode "+
			"(%d-%d and the static ports of the jobs), although %s denies incoming traffic: %s; "+
			"set tuning.firewall.default_deny to close them", low, high, res.Backend, reached))
		removeNFTables(conn, res)
		return
	}
	gap := "ephemeral_cidrs does not limit"
	if !s.OpenEphemeral {
		gap = "default_deny does not close"
	}
	gap += " allocations in bridge mode: every source reaches their mapped ports (" + reached + ")"
	nft, ok := lookPath(conn, "nft")
	if !ok {
		res.Warnings = append(res.Warnings, "no nft on the node: "+gap+"; "+bridgeFilterRemedy)
		removeNFTables(conn, res)
		return
	}
	ruleset, err := RenderNFTablesBridgeFilter(s)
	if err == nil {
		err = installNFTables(conn, res, ruleset, nft, s.NFTLines)
		if _, ok := conn.(*connector.PreviewConn); ok {
			res.fail(err) // the node could not be read: nothing was tried on it
			return
		}
	}
	if _, boot := errors.AsType[*nftBootError](err); boot {
		res.Warnings = append(res.Warnings, "the bridge filter (nftables table "+NFTTable+") is loaded, but not loaded at boot: "+err.Error()+
			"; after a reboot "+gap+", until the next apply")
		return
	}
	if err != nil {
		res.Warnings = append(res.Warnings, "the bridge filter (nftables table "+NFTTable+") was not loaded: "+err.Error()+"; "+gap)
		removeNFTables(conn, res)
	}
}

// anySourceToBridge says whether the rules let every source into the bridge of the
// client: the allocation ports are open, and no list limits them.
func (s Spec) anySourceToBridge() bool {
	return slices.ContainsFunc(s.Rules(), func(r Rule) bool { return r.Forward && r.Source == "" })
}

// nftHasTable is the condition that the table of the deployer is loaded.
const nftHasTable = `command -v nft >/dev/null 2>&1 && nft list table ` + NFTTable + ` >/dev/null 2>&1`

// RemoveNFTablesCommand removes the table, the ruleset and the boot unit or
// service of the nftables backend; it prints "removed" when there was
// something.
const RemoveNFTablesCommand = `if ` + nftHasTable + `; then
  nft delete table ` + NFTTable + `
  echo removed
fi
if [ -e ` + NFTUnitPath + ` ]; then
  systemctl disable --quiet ` + nftUnit + ` >/dev/null 2>&1 || true
  rm -f ` + NFTUnitPath + `
  systemctl daemon-reload >/dev/null 2>&1 || true
  echo removed
fi
if [ -e ` + NFTInitScriptPath + ` ]; then
  rc-update del ` + nftService + ` boot >/dev/null 2>&1 || true
  rm -f ` + NFTInitScriptPath + `
  echo removed
fi
if [ -e ` + NFTRulesetPath + ` ]; then
  rm -f ` + NFTRulesetPath + `
  echo removed
fi`

// removeNFTables removes what the nftables backend left when another
// backend filters the node: its table with a policy drop would still
// filter what the other one lets in.
func removeNFTables(conn connector.Connector, res *Result) {
	if p, ok := conn.(*connector.PreviewConn); ok {
		c := gone("the nftables table " + NFTTable)
		c.needed = func() (bool, error) { return connector.Holds(conn, nftHasTable) }
		res.run(conn, c, "")
		for _, f := range []string{NFTUnitPath, NFTInitScriptPath, NFTRulesetPath} {
			res.fail(p.RemoveFile(f))
		}
		return
	}
	out, err := connector.Change(conn, "the nftables table "+NFTTable+" and its files are removed", RemoveNFTablesCommand)
	switch {
	case err != nil:
		res.Warnings = append(res.Warnings, "the nftables table "+NFTTable+" of an earlier apply could not be removed: "+strings.TrimSpace(out))
	case strings.Contains(out, "removed"):
		res.Warnings = append(res.Warnings, "the nftables table "+NFTTable+" of an earlier apply was removed: "+res.Backend+" filters the node now")
	}
}
