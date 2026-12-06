// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The libvirt block on the nodes it selects: its packages in the install
// transaction of host_packages, the static preflight and the CRB
// repository of the RHEL family.

// libvirtSelects reports whether the libvirt block prepares the node: a
// Linux node it selects, with its facts.
func (r *Runner) libvirtSelects(t *target) bool {
	return t.facts != nil && !t.isWindows() && r.plan.LibvirtSelects(t.node, t.isMaster)
}

// libvirtPackages merges the packages of the libvirt block into the
// selection of host_packages of a node it selects, and returns the
// packages that must have a candidate and the names the block added. A
// name host_packages has keeps its entry (version, hold, repository,
// file) and its candidate names no repository: host_packages may take it
// from its own. The block adds the others without a version; their hold
// stays the operator's (packages.Context.Added).
func (r *Runner) libvirtPackages(t *target, sel *packages.Selection) (*packages.Selection, []packages.Candidate, []string) {
	if !r.libvirtSelects(t) {
		return sel, nil, nil
	}
	table := libvirt.Packages(t.facts, libvirt.OptionsOf(r.plan.Libvirt))
	if len(table) == 0 {
		return sel, nil, nil
	}
	merged := *sel
	merged.Packages = slices.Clone(sel.Packages)
	cands := make([]packages.Candidate, 0, len(table))
	var added []string
	for _, p := range table {
		repo := p.Repository
		if sel.Installs(p.Name) {
			repo = ""
		} else {
			merged.Packages = append(merged.Packages, config.HostPackage{Name: p.Name})
			added = append(added, p.Name)
		}
		cands = append(cands, packages.Candidate{Name: p.Name, Repository: repo})
	}
	return &merged, cands, added
}

// checkLibvirtFacts is the static preflight of the libvirt block on a node
// it selects: what the facts tell without a change (section 6.1 of the
// design). A refusal is an error of the plan; an untested architecture or
// distribution is a warning.
func (r *Runner) checkLibvirtFacts(t *target) []error {
	if !r.libvirtSelects(t) {
		return nil
	}
	f := t.facts
	if _, err := libvirt.ProfileFor(f); err != nil {
		return []error{err}
	}
	if f.PackageManager == "" || f.PackageManager == config.PackageManagerNone {
		return []error{errors.New("libvirt: the node has no package manager (host_facts.package_manager none): libvirt is installed with the package manager of the node")}
	}
	if r.plan.Libvirt.MigrationOn() && t.conn != nil {
		if err := r.libvirtConfigConflict(t); err != nil {
			return []error{err}
		}
	}
	for _, w := range []string{libvirt.ArchWarning(f), libvirt.UntestedWarning(f)} {
		if w != "" {
			fmt.Printf("    [WARN] [%s] %s\n", t.node.Host, w)
		}
	}
	return nil
}

// libvirtWantedKeys (a method: the ports come from the plan) are the managed keys of the configuration files the
// migration sets, per file, with the values known from the plan. Task 7
// replaces the body with MigrationKeys, which adds tls_allowed_dn_list and
// the migration address and host.
func (r *Runner) libvirtWantedKeys(t *target) map[string][]libvirt.Key {
	lo, hi := r.plan.Libvirt.MigrationPorts()
	return map[string][]libvirt.Key{
		"/etc/libvirt/qemu.conf": {
			{Name: "migrate_tls_x509_cert_dir", Value: `"/etc/pki/qemu"`},
			{Name: "migrate_tls_x509_verify", Value: "1"},
			{Name: "migrate_tls_force", Value: "1"},
			{Name: "migration_port_min", Value: strconv.Itoa(lo)},
			{Name: "migration_port_max", Value: strconv.Itoa(hi)},
		},
	}
}

// libvirtConfigConflict reads the configuration files that exist on the
// node and refuses a managed key with a third value (section 6.1).
func (r *Runner) libvirtConfigConflict(t *target) error {
	p, err := libvirt.ProfileFor(t.facts)
	if err != nil {
		return err
	}
	defaults := libvirt.ShippedDefaults(p)
	prior, _, err := libvirt.ReadRecord(t.conn)
	if err != nil {
		return err
	}
	wanted := r.libvirtWantedKeys(t)
	for _, file := range slices.Sorted(maps.Keys(wanted)) {
		keys := wanted[file]
		ok, err := t.conn.FileExists(file)
		if err != nil {
			return fmt.Errorf("libvirt: %s: %w", file, err)
		}
		if !ok {
			continue
		}
		data, err := t.conn.ReadFile(file)
		if err != nil {
			return fmt.Errorf("libvirt: %s: %w", file, err)
		}
		if _, _, err := libvirt.EditKeys(data, file, keys, defaults, prior.Keys); err != nil {
			return fmt.Errorf("libvirt: %w", err)
		}
	}
	return nil
}

// libvirtCRB enables the CRB repository before the install transaction on
// a node of the RHEL family when the block has development and enable_crb
// (Fedora has no CRB), and records right after that the deployer enabled
// it. A CRB that was enabled already is not the deployer's: the step
// changes nothing and nothing is recorded, so removal never disables it.
func (r *Runner) libvirtCRB(t *target) error {
	c := r.plan.Libvirt
	if !r.libvirtSelects(t) || !c.Development || !c.EnableCRB ||
		t.facts.Family != host.FamilyRHEL || t.facts.OSID == "fedora" {
		return nil
	}
	ex := &step.Executor{Conn: t.conn, Host: t.node.Host}
	crb := libvirt.CRBStep(t.facts)
	res, err := ex.Run(r.abortCtx(), &crb)
	if err != nil {
		return fmt.Errorf("host packages: %w", err)
	}
	t.wrote = t.wrote || res.Changed
	if !res.Changed {
		return nil
	}
	rec, _, err := libvirt.ReadRecord(t.conn)
	if err != nil {
		return fmt.Errorf("host packages: %w", err)
	}
	if rec.CRB {
		return nil
	}
	rec.CRB = true
	return r.runSteps(t, "host packages", []step.Step{rec.Step()})
}

// libvirtStep is the libvirt step of a node the block selects with the
// daemon (section 6.4 of the design): the units of the node's daemon
// enabled and started, libvirt-guests disabled, the default network
// reported. A node of the RHEL family whose operator enabled the
// monolithic libvirtd keeps it. The step never asks for the agent's
// restart: the driver notices libvirt by its fingerprint.
func (r *Runner) libvirtStep(t *target) error {
	c := r.plan.Libvirt
	if !r.libvirtSelects(t) || !c.DaemonOn() {
		return nil
	}
	p, err := libvirt.ProfileFor(t.facts)
	if err != nil {
		return err
	}
	daemon, err := libvirt.DetectMonolithic(t.conn, p)
	if err != nil {
		return err
	}
	if p.Modular && !daemon.Modular {
		fmt.Printf("    -> [%s] %s\n", t.node.Host, libvirt.MonolithicNote)
	}
	changed := t.changed
	err = r.runSteps(t, "libvirt", libvirt.DaemonSteps(daemon, c))
	t.changed = changed
	if err != nil {
		return err
	}
	if note := libvirt.DefaultNetworkNote(t.conn); note != "" {
		fmt.Printf("    -> [%s] %s\n", t.node.Host, note)
	}
	return nil
}
