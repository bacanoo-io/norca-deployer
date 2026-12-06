// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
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
	if err := r.pendingLibvirtRestart(t); err != nil {
		return err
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
	if w := libvirt.KVMWarning(t.conn); w != "" {
		fmt.Printf("    [WARN] [%s] libvirt: %s\n", t.node.Host, w)
	}
	return r.libvirtVersions(t)
}

// libvirtVersions reads the libvirt and QEMU versions of a node the block
// selects, with migration on, for warnLibvirtVersions. A node whose
// versions cannot be read is warned about and left out of the comparison.
func (r *Runner) libvirtVersions(t *target) error {
	if !r.libvirtSelects(t) || !r.plan.Libvirt.MigrationOn() {
		return nil
	}
	p, err := libvirt.ProfileFor(t.facts)
	if err != nil {
		return err
	}
	lv, q, err := libvirt.Versions(t.conn, p)
	if err != nil {
		fmt.Printf("    [WARN] [%s] libvirt: versions not read, not compared: %v\n", t.node.Host, err)
		return nil
	}
	t.libvirtVer = [2]string{lv, q}
	return nil
}

// warnLibvirtVersions prints once the warning about libvirt/QEMU versions
// that differ between the VM hosts (section 7 of the design), after every
// node is prepared. Only with migration on.
func (r *Runner) warnLibvirtVersions(ts []*target) {
	if r.plan.Libvirt == nil || !r.plan.Libvirt.MigrationOn() {
		return
	}
	v := map[string][2]string{}
	for _, t := range ts {
		if t.libvirtVer != [2]string{} {
			v[t.node.Host] = t.libvirtVer
		}
	}
	if w := libvirt.VersionWarning(v); w != "" {
		fmt.Printf("    [WARN] libvirt: %s\n", w)
	}
}

// restartLibvirt restarts the libvirt daemons that read the files the
// block changed (section 6.4 of the design), unless a migration runs: then
// it writes the marker libvirt.RestartMarker, warns and returns nil, and
// the next apply restarts. It never touches a migration. The units are the
// server service of the node's profile (libvirtd, or virtproxyd on the
// modular RHEL family, which reads the TLS files and the allowed DN list)
// and with migration on the modular family also virtqemud (qemu.conf).
// reason says why, for the log. It does not mark the node changed: the
// libvirt step never asks for the agent's restart.
func (r *Runner) restartLibvirt(t *target, reason string) error {
	p, err := libvirt.ProfileFor(t.facts)
	if err != nil {
		return err
	}
	p, err = libvirt.DetectMonolithic(t.conn, p)
	if err != nil {
		return err
	}
	units := []string{p.ServerService}
	if p.Modular && r.plan.Libvirt.MigrationOn() {
		units = []string{"virtqemud.service", p.ServerService}
	}
	// Written ahead: the marker stays until the restart succeeded, so a
	// failed or interrupted restart is retried by the next apply.
	if err := t.conn.MkdirAll(cliStateDir, 0o700); err != nil {
		return fmt.Errorf("libvirt restart marker: %w", err)
	}
	note := "written by norca-deployer: a libvirt restart (" + reason + ") is not done yet\n"
	if err := t.conn.CopyFile(strings.NewReader(note), libvirt.RestartMarker, 0o600); err != nil {
		return fmt.Errorf("libvirt restart marker: %w", err)
	}
	svc := strings.Join(units, " ")
	busy, unknown := libvirt.MigrationsRunning(t.conn)
	if len(busy) > 0 {
		fmt.Printf("    [WARN] [%s] %s\n", t.node.Host, libvirt.RestartMarkerNote(busy, svc))
		return nil
	}
	if unknown && !libvirtDaemonDown(t, p, units) {
		fmt.Printf("    [WARN] [%s] %s\n", t.node.Host, libvirt.RestartUnknownNote(svc))
		return nil
	}
	quoted := make([]string, len(units))
	for i, u := range units {
		quoted[i] = connector.ShellQuote(u)
	}
	cmd := "systemctl restart " + strings.Join(quoted, " ")
	if p.OpenRC {
		cmd = "rc-service " + quoted[0] + " restart"
	}
	if out, err := t.conn.ExecuteCommand(cmd); err != nil {
		return fmt.Errorf("libvirt: restart of %s (%s): %w (output: %s)", svc, reason, err, strings.TrimSpace(out))
	}
	fmt.Printf("    -> [%s] libvirt: %s restarted (%s)\n", t.node.Host, svc, reason)
	if out, err := t.conn.ExecuteCommand("rm -f " + connector.ShellQuote(libvirt.RestartMarker)); err != nil {
		return fmt.Errorf("libvirt restart marker: %w (output: %s)", err, strings.TrimSpace(out))
	}
	return nil
}

// libvirtDaemonDown reports whether every daemon unit is certainly not
// running: then no migration can run through it and a restart is safe
// although virsh did not answer. An unclear answer (an active unit, an
// empty or unexpected output, a failed check) is "not down".
func libvirtDaemonDown(t *target, p *libvirt.Profile, units []string) bool {
	for _, u := range units {
		var cmd string
		if p.OpenRC {
			cmd = "rc-service " + connector.ShellQuote(u) + " status >/dev/null 2>&1 && echo active || echo inactive"
		} else {
			cmd = "systemctl is-active " + connector.ShellQuote(u) + " 2>/dev/null || true"
		}
		out, err := t.conn.ExecuteCommand(cmd)
		if err != nil {
			return false
		}
		switch strings.TrimSpace(out) {
		case "inactive", "failed":
		default:
			return false
		}
	}
	return true
}

// pendingLibvirtRestart carries out a restart an earlier apply deferred
// (or could not finish): the marker is there, so the daemons restart now
// unless a migration runs still.
func (r *Runner) pendingLibvirtRestart(t *target) error {
	ok, err := t.conn.FileExists(libvirt.RestartMarker)
	if err != nil {
		return fmt.Errorf("libvirt restart marker: %w", err)
	}
	if !ok {
		return nil
	}
	return r.restartLibvirt(t, "deferred by an earlier apply")
}
