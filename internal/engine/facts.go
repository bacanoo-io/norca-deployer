// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// openNode connects to a node and finds out what it is, before anything is
// changed there: the probe of its facts (as the SSH user), the overrides of
// host_facts, the escalation of the commands that follow, and the check
// that the deployer can drive the node.
func (r *Runner) openNode(node *config.NodeConfig) (connector.Connector, *host.Facts, error) {
	conn, err := r.openConn(node)
	if err != nil {
		return nil, nil, fmt.Errorf("connection error: %w", err)
	}
	facts, overrides, err := host.Probe(conn, node)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	become := node.Connection.Become && !strings.EqualFold(node.Connection.Mode, "local")
	if err := facts.ChooseEscalation(become, node.Connection.BecomeMethod); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if err := connector.SetEscalation(conn, connector.Escalation(facts.Escalation)); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	r.printf("    -> [%s] Host: %s\n", node.Host, facts)
	for _, l := range overrides {
		r.printf("    -> [%s] %s\n", node.Host, l)
	}
	for _, w := range facts.Warnings() {
		r.printf("    [WARN] [%s] %s\n", node.Host, w)
	}
	if facts.Arch != "" && node.Arch != "" && facts.Arch != node.Arch {
		r.printf("    [WARN] [%s] the node is %s, the plan says arch %s (the plan is used)\n", node.Host, facts.Arch, node.Arch)
	}
	if err := facts.Check(); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, facts, nil
}

// openTarget connects a target of the apply, unless it is connected.
func (r *Runner) openTarget(t *target) error {
	if t.conn != nil {
		return nil
	}
	r.printf("    -> [%s] Connecting (%s mode)...\n", t.node.Host, t.node.Connection.Mode)
	conn, facts, err := r.openNode(t.node)
	if err != nil {
		return err
	}
	drivers, err := platform.For(facts)
	if err != nil {
		_ = conn.Close()
		return err
	}
	t.conn, t.facts, t.drivers = conn, facts, drivers
	return nil
}

// probeAll connects every node of the apply and collects its facts, in
// parallel, before the first change on any node. A node that cannot be
// reached or driven gets its error; the plan checks that need the facts of
// every node follow (checkFacts).
//
// The nodes behind a forwarded port come after the others. Such a port may
// lead to another node of the plan by mistake, and it has to be this node
// that is refused then (ForwardedHostKeyCallback), not the one that is right.
func (r *Runner) probeAll(ctx context.Context, ts []*target) {
	r.eachForwardedLast(ts, func(t *target) {
		if ctx.Err() != nil {
			t.err = interrupted(ctx, "the connection to the node")
			return
		}
		if t.leaves != nil {
			r.openLeaving(t)
			return
		}
		if t.err = r.openTarget(t); t.err == nil {
			t.err = probeLibvirtRecord(t)
		}
		if t.err == nil {
			t.storageErr = r.readStorage(t)
			t.err = t.storageErr
		}
		if t.err == nil {
			t.err = r.readVM(t)
		}
	})
}

// eachForwardedLast is eachNode for the first connection of the nodes, in the order that
// probeAll needs.
func (r *Runner) eachForwardedLast(ts []*target, do func(*target)) {
	var others, forwarded []*target
	for _, t := range ts {
		if t.node.Connection.ForwardPort != 0 {
			forwarded = append(forwarded, t)
		} else {
			others = append(others, t)
		}
	}
	r.eachNode(others, do)
	r.eachNode(forwarded, do)
}

// probeLibvirtRecord reads the libvirt record of a Linux node, whatever
// the plan selects (section 8 of the design): the plan cannot tell which
// nodes an earlier plan made VM hosts. One file test, and a read when the
// record is there.
func probeLibvirtRecord(t *target) error {
	if t.isWindows() || t.facts != nil && t.facts.Platform == "windows" {
		return nil
	}
	rec, ok, err := libvirt.ReadRecord(t.conn)
	if err != nil {
		return fmt.Errorf("%w; fix it, or remove %s after removing by hand what the deployer set up for libvirt (nothing was changed)",
			err, libvirt.RecordPath)
	}
	t.libvirtRecord = nil
	if ok {
		t.libvirtRecord = rec
	}
	return nil
}

// checkFacts runs the checks of the plan that need the facts of the nodes,
// after the probes and before the first change: an error is an error of the
// plan, and nothing is changed on any node.
func (r *Runner) checkFacts(ts []*target) error {
	var problems []string
	for _, t := range ts {
		if t.facts == nil {
			continue
		}
		err := r.checkNodeFacts(t)
		if err == nil {
			continue
		}
		errs := []error{err}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			errs = joined.Unwrap()
		}
		for _, e := range errs {
			problems = append(problems, fmt.Sprintf("node [%s]: %v", t.node.Host, e))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("the plan does not fit the nodes (nothing was changed):\n - %s", strings.Join(problems, "\n - "))
	}
	return nil
}

// checkNodeFacts checks the plan against the facts of one node: the block
// of host_packages of its package manager, consul.dns_forwarding on OpenRC,
// the package of release.source host-package, the static preflight of the
// libvirt block, and the interpreters of its scripts.
func (r *Runner) checkNodeFacts(t *target) error {
	f := t.facts
	if f.Platform == "windows" {
		return nil
	}
	var errs []error
	// The node takes only the block of its package manager. A block of
	// another manager that selects packages for it, while its own manager
	// has no block, is a block the plan forgot.
	own, hasOwn := packages.Block(r.plan.HostPackages, f.PackageManager, t.node, t.isMaster)
	if !hasOwn {
		var others []string
		for _, m := range packages.BlockManagers {
			if sel, _ := packages.Block(r.plan.HostPackages, m, t.node, t.isMaster); m != f.PackageManager && !sel.Empty() {
				others = append(others, m)
			}
		}
		if len(others) > 0 {
			errs = append(errs, fmt.Errorf("the node uses %s, but host_packages has packages for its roles only in %s",
				f.PackageManager, strings.Join(others, ", ")))
		}
	}
	// OpenRC has dnsmasq but no systemd-resolved: what only systemd-resolved
	// does is refused before anything is changed.
	if f.Init == host.InitOpenRC && r.plan.Consul.DNSForwardingNeedsResolved() {
		fwd := r.plan.Consul.DNSForwarding
		if fwd.Method == config.DNSMethodResolved {
			errs = append(errs, fmt.Errorf("consul.dns_forwarding.method %s needs systemd, but the node runs OpenRC, which has no systemd-resolved: "+
				"use method %s or %s for a plan with Alpine nodes", config.DNSMethodResolved, config.DNSMethodAuto, config.DNSMethodDnsmasq))
		}
		if fwd.Docker {
			errs = append(errs, errors.New("consul.dns_forwarding.docker needs systemd-resolved (DNSStubListenerExtra=), but the node runs OpenRC: "+
				"set consul.dns_forwarding.docker = false for a plan with Alpine nodes"))
		}
	}
	if r.plan.Release.Source == config.ReleaseHostPackage && !own.Installs(r.plan.Release.Package) {
		errs = append(errs, fmt.Errorf("release.source host-package: the block of host_packages of the node's package manager (%s) does not install %q on it",
			f.PackageManager, r.plan.Release.Package))
	}
	errs = append(errs, r.checkLibvirtFacts(t)...)
	if !f.HasBash {
		for _, phase := range []string{config.PhasePreInstall, config.PhasePostPackages, config.PhasePostInstall} {
			for _, s := range scripts.Select(r.plan.Scripts, phase, t.scriptTarget(r.out())) {
				// bash installed by host_packages is there for the
				// scripts after the packages.
				installed := phase != config.PhasePreInstall && own.Installs("bash")
				if config.ScriptInterpreter(s, false) == config.InterpreterBash && !installed {
					errs = append(errs, fmt.Errorf("script %q runs with bash, which the node does not have: install bash with host_packages (for a script after pre_install) or set interpreter: sh",
						s.Name))
				}
			}
		}
	}
	return errors.Join(errs...)
}
