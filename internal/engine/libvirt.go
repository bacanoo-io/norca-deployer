// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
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
// packages that must have a candidate, the names the block added and those
// of them that are optional (packages.Context.Optional). A
// name host_packages has keeps its entry (version, hold, repository,
// file) and its candidate names no repository: host_packages may take it
// from its own. The block adds the others without a version; their hold
// stays the operator's (packages.Context.Added).
func (r *Runner) libvirtPackages(t *target, sel *packages.Selection) (merged *packages.Selection, cands []packages.Candidate, added, optional []string) {
	if !r.libvirtSelects(t) {
		return sel, nil, nil, nil
	}
	table := libvirt.Packages(t.facts, libvirt.OptionsOf(r.plan.Libvirt))
	if len(table) == 0 {
		return sel, nil, nil, nil
	}
	m := *sel
	m.Packages = slices.Clone(sel.Packages)
	cands = make([]packages.Candidate, 0, len(table))
	for _, p := range table {
		repo := p.Repository
		if sel.Installs(p.Name) {
			repo = ""
		} else {
			m.Packages = append(m.Packages, config.HostPackage{Name: p.Name})
			added = append(added, p.Name)
			if p.Optional {
				// Installed when the node's repositories have it.
				optional = append(optional, p.Name)
				continue
			}
		}
		cands = append(cands, packages.Candidate{Name: p.Name, Repository: repo})
	}
	return &m, cands, added, optional
}

// pendingLibvirtPackage returns the recorded change of the first package of the
// libvirt block that a preview finds; see pendingPackage.
func (r *Runner) pendingLibvirtPackage(t *target, versions bool) string {
	table := libvirt.Packages(t.facts, libvirt.OptionsOf(r.plan.Libvirt))
	names := make([]string, 0, len(table))
	for _, p := range table {
		names = append(names, p.Name)
	}
	return pendingPackage(t.preview(), versions, names...)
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
	if r.plan.VMSelects(t.node, t.isMaster) && f.Arch != "amd64" {
		return []error{fmt.Errorf("vm: the VM driver of Norca takes VMs only on amd64, and this node is %[1]s. Name only amd64 nodes in vm.hosts, or set arch: %[1]s on this node, so that vm.node_pools leaves it out", f.Arch)}
	}
	if t.conn != nil {
		if err := r.libvirtUserPreflight(t); err != nil {
			return []error{err}
		}
		if r.plan.Libvirt.MigrationOn() {
			if errs := r.libvirtMigrationPreflight(t); len(errs) > 0 {
				return errs
			}
		}
	}
	for _, w := range []string{libvirt.ArchWarning(f), libvirt.UntestedWarning(f)} {
		if w != "" {
			r.printf("    [WARN] [%s] %s\n", t.node.Host, w)
		}
	}
	return nil
}

// libvirtWantedKeys are the managed keys of the configuration files the
// migration sets on a VM host, per file (libvirt.MigrationKeys): the
// preflight's conflict check and the libvirt step use the same keys. p is
// the profile of the daemon the node runs (DetectMonolithic), addr its
// migration address.
func (r *Runner) libvirtWantedKeys(p *libvirt.Profile, addr string) map[string][]libvirt.Key {
	lo, hi := r.plan.Libvirt.MigrationPorts()
	return libvirt.MigrationKeys(p, AllowedDN(r.plan), addr, lo, hi)
}

// libvirtUserPreflight refuses a node where the operator gave QEMU another
// user than the deployer would (libvirt.QEMUUserKeys). Whether the node has the
// user is asked later, as the packages of this apply can bring it.
func (r *Runner) libvirtUserPreflight(t *target) error {
	p, err := libvirt.ProfileFor(t.facts)
	if err != nil {
		return err
	}
	keys := libvirt.QEMUUserKeys(p)
	if len(keys) == 0 || !r.plan.Libvirt.DaemonOn() {
		return nil
	}
	rec, _, err := libvirt.ReadRecord(t.conn)
	if err != nil {
		return err
	}
	return r.libvirtConfigConflict(t, p, keys, rec)
}

// libvirtMigrationPreflight is the part of the preflight that live
// migration adds on a node that has its connection (section 6.1): the
// managed keys, the TLS files and the TLS port. A node whose migration
// address cannot be resolved is left to resolveMigrationAddresses, which
// refuses it right after the preflight.
func (r *Runner) libvirtMigrationPreflight(t *target) []error {
	p, err := libvirt.ProfileFor(t.facts)
	if err != nil {
		return []error{err}
	}
	p, err = libvirt.DetectMonolithic(t.conn, p)
	if err != nil {
		return []error{err}
	}
	addr, err := r.migrationAddress(t)
	if err != nil {
		return nil // reported by resolveMigrationAddresses
	}
	rec, _, err := libvirt.ReadRecord(t.conn)
	if err != nil {
		return []error{err}
	}
	if err := r.libvirtConfigConflict(t, p, r.libvirtWantedKeys(p, addr), rec); err != nil {
		return []error{err}
	}
	if err := libvirtdListenConflict(t, p); err != nil {
		return []error{err}
	}
	errs := r.libvirtTLSFileConflicts(t, addr, rec)
	if err := r.libvirtPortInUse(t, p, rec); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// libvirtdArgsFiles hold LIBVIRTD_ARGS of the monolithic libvirtd under
// systemd (Debian and Ubuntu; the RHEL family): the environment files of
// the shipped units, read when the node has no unit yet (libvirt is
// installed by this apply).
var libvirtdArgsFiles = []string{"/etc/default/libvirtd", "/etc/sysconfig/libvirtd"}

// libvirtdListenConflict refuses a systemd node whose monolithic libvirtd
// runs with --listen (-l), set in the ExecStart of its unit or in the
// LIBVIRTD_ARGS that ExecStart passes: libvirtd refuses --listen together
// with socket activation, so libvirtd-tls.socket could not take over. The
// modular daemons have no --listen; on OpenRC --listen is how libvirtd
// listens.
func libvirtdListenConflict(t *target, p *libvirt.Profile) error {
	if p.OpenRC || p.ServerService != "libvirtd.service" {
		return nil
	}
	refuse := func(file string) error {
		return fmt.Errorf("node [%s]: libvirtd runs with --listen (%s); remove it so %s can take over, then apply again (nothing was changed)",
			t.node.Host, file, p.TLSUnit)
	}
	out, err := connector.QueryStdout(t.conn, "systemctl cat libvirtd.service 2>/dev/null || true")
	if err != nil {
		return fmt.Errorf("libvirt: the unit of libvirtd: %w", err)
	}
	u := parseLibvirtdUnit(out)
	if hasListen(u.exec) {
		return refuse(u.execFile)
	}
	files := u.envFiles
	if !u.found {
		files = libvirtdArgsFiles
	} else if !u.passesArgs() {
		return nil
	}
	// An environment file wins over Environment=, a later one over an
	// earlier one (systemd.exec).
	args, from := u.args, u.argsFile
	for _, file := range files {
		data, err := t.conn.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("libvirt: %s: %w", file, err)
		}
		if v, ok := envFileValue(string(data), "LIBVIRTD_ARGS"); ok {
			args, from = v, file
		}
	}
	if hasListen(args) {
		return refuse(from)
	}
	return nil
}

// libvirtdUnit is what libvirtd.service sets, read from `systemctl cat`:
// the unit file and its drop-ins in the order systemd reads them, each
// under a "# /path" line.
type libvirtdUnit struct {
	found bool
	// exec is the ExecStart in effect: the last one, after an empty one
	// resets the list (a drop-in).
	exec, execFile string
	// args is LIBVIRTD_ARGS from Environment=, argsFile the file that set
	// it.
	args, argsFile string
	// envFiles are the EnvironmentFile= paths, without the "-" that makes
	// a missing file no error; an empty EnvironmentFile= drops the ones
	// before it.
	envFiles []string
}

// passesArgs reports whether the ExecStart in effect passes LIBVIRTD_ARGS.
func (u *libvirtdUnit) passesArgs() bool {
	return strings.Contains(u.exec, "$LIBVIRTD_ARGS") || strings.Contains(u.exec, "${LIBVIRTD_ARGS}")
}

// parseLibvirtdUnit reads the output of `systemctl cat libvirtd.service`;
// empty output is a node without the unit.
func parseLibvirtdUnit(out string) libvirtdUnit {
	u := libvirtdUnit{found: strings.TrimSpace(out) != ""}
	file := "libvirtd.service"
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if f, ok := strings.CutPrefix(line, "# /"); ok {
			file = "/" + f
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "ExecStart":
			u.exec, u.execFile = value, file
		case "Environment":
			if value == "" {
				u.args, u.argsFile = "", ""
			}
			for _, w := range shellWords(value) {
				if v, ok := strings.CutPrefix(w, "LIBVIRTD_ARGS="); ok {
					u.args, u.argsFile = v, file
				}
			}
		case "EnvironmentFile":
			if value == "" {
				u.envFiles = nil
				continue
			}
			u.envFiles = append(u.envFiles, strings.TrimPrefix(value, "-"))
		}
	}
	return u
}

// envFileValue returns the last value of key in an environment file (as
// systemd's EnvironmentFile= and a shell read it): "#" and ";" lines are
// comments, "export " is allowed, quotes are taken off, and a "#" that
// starts a word outside quotes starts a comment.
func envFileValue(data, key string) (string, bool) {
	var value string
	var found bool
	for line := range strings.Lines(data) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if ok && strings.TrimSpace(k) == key {
			value, found = strings.Join(shellWords(v), " "), true
		}
	}
	return value, found
}

// shellWords splits s into words as a shell does: single quotes keep
// everything, double quotes keep everything but a backslash escape, a
// backslash outside quotes escapes the next byte, and a "#" that starts a
// word ends the input (a comment).
func shellWords(s string) []string {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case c == '#' && !inWord:
			return words
		case c == '\'':
			inWord = true
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				cur.WriteString(s[i+1:])
				i = len(s)
				continue
			}
			cur.WriteString(s[i+1 : i+1+end])
			i += end + 1
		case c == '"':
			inWord = true
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				cur.WriteByte(s[i])
			}
		case c == '\\' && i+1 < len(s):
			inWord = true
			i++
			cur.WriteByte(s[i])
		default:
			inWord = true
			cur.WriteByte(c)
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// hasListen reports whether a libvirtd command line has --listen or -l.
func hasListen(args string) bool {
	return slices.ContainsFunc(strings.Fields(args), func(a string) bool { return a == "--listen" || a == "-l" })
}

// libvirtConfigConflict reads the configuration files that exist on the
// node and refuses a wanted key with a third value (section 6.1).
func (r *Runner) libvirtConfigConflict(t *target, p *libvirt.Profile, wanted map[string][]libvirt.Key, rec *libvirt.Record) error {
	defaults := libvirt.ShippedDefaults(p)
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
		if _, _, err := libvirt.EditKeys(data, file, keys, defaults, rec.Keys); err != nil {
			return fmt.Errorf("libvirt: %w", err)
		}
	}
	return nil
}

// libvirtTLSFileConflicts refuses the TLS files of the node that are not
// the deployer's (section 6.1): a target path of the TLS steps that
// exists, that the record does not name (Files), and that is not what the
// deployer writes. A CA copy is the deployer's when it holds the region CA
// (the step adopts it). A certificate copy is when the region CA signed it
// for this node's identity (CN, O, OU), even when it is to be reissued (a
// set whose record was lost); a key copy is when it belongs to such a
// certificate copy on the node. The step writes them anew or keeps them,
// and records them. Each refusal names its file.
func (r *Runner) libvirtTLSFileConflicts(t *target, addr string, rec *libvirt.Record) []error {
	if r.libvirtCA == nil && !r.newLibvirtCA {
		return nil
	}
	id := libvirtIdentity(r.plan, t.node, addr)
	contents := map[string][]byte{}
	var errs []error
	for _, p := range slices.Concat(libvirt.CACopyPaths(), libvirtHostCertCopies, libvirtHostKeyCopies) {
		if slices.Contains(rec.Files, p) {
			continue
		}
		exists, err := t.conn.FileExists(p)
		if err == nil && exists {
			contents[p], err = t.conn.ReadFile(p)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("libvirt: %s: %w", p, err))
		}
	}
	var ours [][]byte // the certificate copies of this node by the region CA
	for _, p := range libvirtHostCertCopies {
		if data, ok := contents[p]; ok && r.libvirtCertOfNode(data, id) {
			ours = append(ours, data)
		}
	}
	for _, p := range slices.Concat(libvirt.CACopyPaths(), libvirtHostCertCopies, libvirtHostKeyCopies) {
		data, ok := contents[p]
		if !ok {
			continue
		}
		var own bool
		switch {
		case slices.Contains(libvirt.CACopyPaths(), p):
			own = bytes.Equal(data, certPEMOf(r.libvirtCA))
		case slices.Contains(libvirtHostCertCopies, p):
			own = r.libvirtCertOfNode(data, id)
		default:
			own = slices.ContainsFunc(ours, func(cert []byte) bool {
				_, err := tls.X509KeyPair(cert, data)
				return err == nil
			})
		}
		if !own {
			errs = append(errs, fmt.Errorf("node [%s]: %s exists and was not written by norca-deployer; move it away or remove it (nothing was changed)",
				t.node.Host, p))
		}
	}
	return errs
}

// libvirtCertOfNode reports whether a certificate was signed by the
// region's libvirt CA for the identity's CN, O and OU, whatever its names
// and validity: a certificate the deployer issued for this node.
func (r *Runner) libvirtCertOfNode(certPEM []byte, id pki.Identity) bool {
	block, _ := pem.Decode(certPEM)
	if block == nil || r.libvirtCA == nil {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.CheckSignatureFrom(r.libvirtCA.Certificate) != nil {
		return false
	}
	return cert.Subject.CommonName == id.CN && slices.Equal(cert.Subject.Organization, id.Organization) &&
		slices.Equal(cert.Subject.OrganizationalUnit, id.OrganizationalUnit)
}

// libvirtPortCmd prints the listeners of the TLS port: ss, or netstat
// where ss is missing.
var libvirtPortCmd = fmt.Sprintf("if command -v ss >/dev/null 2>&1; then ss -ltnpH 'sport = :%d'; "+
	"else netstat -ltnp 2>/dev/null | awk '$4 ~ /:%d$/'; fi", config.LibvirtTLSPort, config.LibvirtTLSPort)

// portOwnerRes find the programs in the listeners: ss -p prints
// users:(("name",pid=..)), netstat -p ends a line with pid/name.
var portOwnerRes = []*regexp.Regexp{regexp.MustCompile(`\("([^"]+)",pid=`), regexp.MustCompile(`\s\d+/(\S+)\s*$`)}

// portOwners returns the names of the programs that hold the listeners,
// in order, once each; none when the output has no process column.
func portOwners(out string) []string {
	var names []string
	for line := range strings.Lines(out) {
		for _, re := range portOwnerRes {
			for _, m := range re.FindAllStringSubmatch(strings.TrimRight(line, "\r\n"), -1) {
				if !slices.Contains(names, m[1]) {
					names = append(names, m[1])
				}
			}
		}
	}
	return names
}

// libvirtPortInUse refuses a node whose TLS port another program listens
// on, when the deployer would turn the TLS listener on: its TLS unit is not
// in the record (systemd), or LIBVIRTD_OPTS has no --listen yet (OpenRC).
// The TLS unit of the node's own libvirt, active already, is no conflict.
func (r *Runner) libvirtPortInUse(t *target, p *libvirt.Profile, rec *libvirt.Record) error {
	if p.OpenRC {
		data, err := t.conn.ReadFile(libvirt.ConfDLibvirtd)
		if err == nil {
			if _, tok := libvirt.AddToken(data, libvirt.ConfDLibvirtd, "LIBVIRTD_OPTS", libvirt.ListenToken); tok == nil {
				return nil // libvirtd listens by its own options
			}
		}
	} else if slices.Contains(rec.Units, p.TLSUnit) {
		return nil
	}
	out, err := connector.QueryStdout(t.conn, libvirtPortCmd)
	if err != nil {
		return fmt.Errorf("libvirt: the listeners of port %d: %w", config.LibvirtTLSPort, err)
	}
	if strings.TrimSpace(out) == "" {
		return nil
	}
	if !p.OpenRC {
		q := connector.ShellQuote(p.TLSUnit)
		active, err := connector.QueryStdout(t.conn, "systemctl is-active --quiet "+q+" && echo active || true")
		if err == nil && strings.TrimSpace(active) == "active" {
			return nil
		}
	}
	// On OpenRC libvirtd listening by itself is its TLS listener; on
	// systemd only the TLS socket unit may hold the port (a configured
	// --listen is refused by libvirtdListenConflict).
	owners := portOwners(out)
	own := strings.TrimSuffix(p.ServerService, ".service")
	if p.OpenRC && len(owners) > 0 && !slices.ContainsFunc(owners, func(n string) bool { return n != own }) {
		return nil
	}
	if len(owners) > 0 {
		return fmt.Errorf("port %d is in use by another program (%s)", config.LibvirtTLSPort, strings.Join(owners, ", "))
	}
	return fmt.Errorf("port %d is in use by another program", config.LibvirtTLSPort)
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
	ex := &step.Executor{Conn: t.conn, Host: t.node.Host, Out: r.out()}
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
//
// A node whose record names a migration setup that the plan no longer
// wants (the block removed, the node not selected, migration off) gets the
// removal (removeLibvirt) instead of the migration part.
//
// On Alpine the step also gives QEMU a user (libvirtQEMUUser), with and without
// migration.
//
// The sockets of the daemon that the daemon steps could not start (their
// service ran) start inside the one restart of the apply: the migration
// part's or the removal's when it restarts, else one of their own. A new user
// of QEMU goes the same way.
func (r *Runner) libvirtStep(t *target) error {
	c := r.plan.Libvirt
	removes := r.libvirtRemoves(t)
	if !r.libvirtSelects(t) || !c.DaemonOn() {
		if removes {
			_, err := r.removeLibvirt(t, nil)
			return err
		}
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
		r.printf("    -> [%s] %s\n", t.node.Host, libvirt.MonolithicNote)
	}
	changed, wrote := t.changed, t.wrote
	t.wrote = false
	err = r.runSteps(t, "libvirt", libvirt.DaemonSteps(daemon, c))
	// The daemon steps changed the node: it is set up now (the first
	// apply, or a repair). The default network is reported then, not on
	// every apply.
	setUp := t.wrote
	t.wrote = t.wrote || wrote
	var start *libvirtStart
	if err == nil {
		start, err = r.libvirtSocketStart(t, daemon)
	}
	if err == nil {
		start, err = r.libvirtQEMUUser(t, daemon, start)
	}
	restarted := false
	switch {
	case err != nil:
	case removes:
		// The removal restarts the daemon itself, with the marker of an
		// earlier deferral.
		var took bool
		took, err = r.removeLibvirt(t, start)
		restarted = true
		if took {
			start = nil
		}
	default:
		restarted, err = r.libvirtMigration(t, daemon, start)
		if restarted {
			start = nil
		}
	}
	// No other restart took it: it gets one of its own, which also does a
	// restart an earlier apply deferred.
	if err == nil && start != nil {
		restarted = true
		_, err = r.restartLibvirtWith(t, start.reason, c.MigrationOn(), start.before)
	}
	// A restart an earlier apply deferred runs now, unless this apply's
	// own restart (or its deferral) took its place.
	if err == nil && !restarted {
		err = r.pendingLibvirtRestart(t)
	}
	t.changed = changed
	if err != nil {
		return err
	}
	if note := libvirt.DefaultNetworkNote(t.conn); setUp && note != "" {
		r.printf("    -> [%s] %s\n", t.node.Host, note)
	}
	if on := r.pendingLibvirtPackage(t, true); on != "" {
		t.preview().Record(connector.NodeChange{Kind: connector.ChangeRun, What: "libvirt: the checks of /dev/kvm and of the versions",
			EveryTime: true, DependsOn: on})
		return nil
	}
	if w := libvirt.KVMWarning(t.conn, r.plan.VMSelects(t.node, t.isMaster)); w != "" {
		r.printf("    [WARN] [%s] libvirt: %s\n", t.node.Host, w)
	}
	if w := libvirt.KVMGroupWarning(t.conn, daemon); w != "" {
		r.printf("    [WARN] [%s] libvirt: %s\n", t.node.Host, w)
	}
	if daemon.QEMUUser != "" {
		if vms := libvirt.DomainsAsRoot(t.conn); len(vms) > 0 {
			r.printf("    [WARN] [%s] libvirt: QEMU still runs as root for %s: a VM keeps its user until it is stopped and started again\n",
				t.node.Host, strings.Join(vms, ", "))
		}
	}
	return r.libvirtVersions(t)
}

// libvirtQEMUUser sets the user of the QEMU processes on a node whose package
// leaves them root (libvirt.QEMUUserKeys), and returns start with the restart
// that this needs. libvirtd reads the user only when it starts.
//
// The marker of the restart comes before the file (libvirtRecorder.restart).
func (r *Runner) libvirtQEMUUser(t *target, p *libvirt.Profile, start *libvirtStart) (*libvirtStart, error) {
	keys := libvirt.QEMUUserKeys(p)
	if len(keys) == 0 {
		return start, nil
	}
	reason := "QEMU runs as the user " + p.QEMUUser
	reasons, before := withStart(start, []string{reason}, nil)
	restart := &libvirtStart{reason: strings.Join(reasons, "; "), before: before}
	missing, err := libvirt.MissingQEMUAccounts(t.conn, p)
	if err != nil {
		return nil, fmt.Errorf("libvirt: %w", err)
	}
	if len(missing) > 0 && r.pendingLibvirtPackage(t, false) == "" {
		names := strings.Join(missing, " and ")
		if t.leftOpen("libvirt: "+reason, "the node does not have "+names) {
			return restart, nil
		}
		return nil, fmt.Errorf("libvirt: the node does not have %s, which the packages of QEMU make, so QEMU would go on as root: "+
			"make it (a system account without a login, the user in the group kvm) and apply again (the configuration of libvirt was not changed)", names)
	}
	rec, _, err := libvirt.ReadRecord(t.conn)
	if err != nil {
		return nil, err
	}
	w := &libvirtRecorder{r: r, t: t, rec: rec, restart: reason}
	changed, err := w.editKeys(keys, libvirt.ShippedDefaults(p))
	if err != nil || !changed {
		return start, err
	}
	return restart, nil
}

// libvirtStart is something that needs the guarded restart of the libvirt
// daemons: reason names it in the restart's log. before, when not nil, is a
// start of units that stops a daemon, so it runs inside the restart, after the
// migration check.
type libvirtStart struct {
	reason string
	before func() error
}

// libvirtSocketStart returns the start of the daemon's sockets that are not
// active after the daemon steps: their service ran, and systemd refuses to
// start a socket whose service is active ("Socket service libvirtd.service
// already active, refusing"). The start stops those services, so it belongs
// to the guarded restart, as the TLS socket's does. The sockets of virtlogd
// and virtlockd are only warned about: those daemons are never stopped. nil
// when nothing is to start.
func (r *Runner) libvirtSocketStart(t *target, p *libvirt.Profile) (*libvirtStart, error) {
	inactive, err := libvirt.InactiveSockets(t.conn, p)
	if err != nil {
		return nil, err
	}
	stoppable, kept := libvirt.StoppableSockets(inactive)
	if len(kept) > 0 {
		r.printf("    [WARN] [%s] %s\n", t.node.Host, libvirt.KeptSocketsNote(kept))
	}
	if len(stoppable) == 0 {
		return nil, nil
	}
	names := strings.Join(stoppable, " ")
	cmd := libvirt.SocketsStartCommand(stoppable)
	return &libvirtStart{reason: "start " + names, before: func() error {
		if out, err := connector.Change(t.conn, "libvirt: "+names+" started", cmd); err != nil {
			return fmt.Errorf("libvirt: start of %s: %w (output: %s)", names, err, strings.TrimSpace(out))
		}
		return nil
	}}, nil
}

// withStart adds s to a restart: its reason first, and its before ahead of
// before. A nil s leaves both.
func withStart(s *libvirtStart, reasons []string, before func() error) ([]string, func() error) {
	if s == nil {
		return reasons, before
	}
	reasons = append([]string{s.reason}, reasons...)
	switch {
	case before == nil:
		return reasons, s.before
	case s.before == nil:
		return reasons, before
	}
	return reasons, func() error {
		if err := s.before(); err != nil {
			return err
		}
		return before()
	}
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
		r.printf("    [WARN] [%s] libvirt: versions not read, not compared: %v\n", t.node.Host, err)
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
		r.printf("    [WARN] libvirt: %s\n", w)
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
	_, err := r.restartLibvirtWith(t, reason, r.plan.Libvirt.MigrationOn(), nil)
	return err
}

// restartLibvirtWith is restartLibvirt with its choices: qemu adds
// virtqemud on the modular family (it reads qemu.conf and the QEMU TLS
// files), and before, when set, runs after the migration check and right
// before the restart, so that it is deferred with the restart (the removal
// stops the TLS listener there). restarted is false when the restart was
// deferred.
func (r *Runner) restartLibvirtWith(t *target, reason string, qemu bool, before func() error) (restarted bool, err error) {
	return r.restartLibvirtAs(t, reason, qemu, before, false)
}

// restartLibvirtAs is restartLibvirtWith; ifRunning restarts only the
// daemons that run (systemctl try-restart, rc-service --ifstarted), as the
// removal does: a daemon unit removed by hand ("Unit not found") does not
// keep the marker and the record on the node.
func (r *Runner) restartLibvirtAs(t *target, reason string, qemu bool, before func() error, ifRunning bool) (restarted bool, err error) {
	p, err := libvirt.ProfileFor(t.facts)
	if err != nil {
		return false, err
	}
	p, err = libvirt.DetectMonolithic(t.conn, p)
	if err != nil {
		return false, err
	}
	units := libvirt.RestartUnits(p, qemu)
	if pv := t.preview(); pv != nil {
		// No marker, and no question whether a migration runs: virsh would
		// start a daemon through its socket, and at the apply another answer
		// can be true.
		if before != nil {
			if err := before(); err != nil {
				return false, err
			}
		}
		what := "restart"
		if ifRunning {
			what = "restart where they run"
		}
		pv.Record(connector.NodeChange{Kind: connector.ChangeRun, What: fmt.Sprintf(
			"libvirt: %s %s (%s); while a migration runs that waits for the next apply", strings.Join(units, " "), what, reason)})
		return true, nil
	}
	if err := r.markLibvirtRestart(t, reason); err != nil {
		return false, err
	}
	svc := strings.Join(units, " ")
	busy, unknown := libvirt.MigrationsRunning(t.conn)
	if len(busy) > 0 {
		r.printf("    [WARN] [%s] %s\n", t.node.Host, libvirt.RestartMarkerNote(busy, svc))
		return false, nil
	}
	// What before does may stop the daemon a migration runs through
	// (virtqemud, for the start of its socket) although the restart
	// leaves it out: then it is looked at too.
	down := units
	if before != nil {
		down = libvirt.RestartUnits(p, true)
	}
	if unknown && !libvirtDaemonDown(t, p, down) {
		r.printf("    [WARN] [%s] %s\n", t.node.Host, libvirt.RestartUnknownNote(svc))
		return false, nil
	}
	if before != nil {
		if err := before(); err != nil {
			return false, err
		}
	}
	quoted := make([]string, len(units))
	for i, u := range units {
		quoted[i] = connector.ShellQuote(u)
	}
	cmd := "systemctl restart " + strings.Join(quoted, " ")
	if ifRunning {
		cmd = "systemctl try-restart " + strings.Join(quoted, " ")
	}
	if p.OpenRC {
		cmd = "rc-service " + quoted[0] + " restart"
		if ifRunning {
			cmd = "rc-service --ifstarted " + quoted[0] + " restart"
		}
	}
	if out, err := connector.Change(t.conn, "libvirt: "+svc+" restarted", cmd); err != nil {
		return false, fmt.Errorf("libvirt: restart of %s (%s): %w (output: %s)", svc, reason, err, strings.TrimSpace(out))
	}
	r.printf("    -> [%s] libvirt: %s restarted (%s)\n", t.node.Host, svc, reason)
	if out, err := connector.Change(t.conn, "the libvirt restart marker is removed", "rm -f "+connector.ShellQuote(libvirt.RestartMarker)); err != nil {
		return false, fmt.Errorf("libvirt restart marker: %w (output: %s)", err, strings.TrimSpace(out))
	}
	return true, nil
}

// markLibvirtRestart writes the marker of a restart that is due. It is written
// ahead and stays until the restart succeeded, so a failed or interrupted one is
// retried by the next apply. A preview has none.
func (r *Runner) markLibvirtRestart(t *target, reason string) error {
	if t.preview() != nil {
		return nil
	}
	if err := t.conn.MkdirAll(cliStateDir, 0o700); err != nil {
		return fmt.Errorf("libvirt restart marker: %w", err)
	}
	note := "written by norca-deployer: a libvirt restart (" + reason + ") is not done yet\n"
	if err := t.conn.CopyFile(strings.NewReader(note), libvirt.RestartMarker, 0o600); err != nil {
		return fmt.Errorf("libvirt restart marker: %w", err)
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
		out, err := connector.QueryStdout(t.conn, cmd)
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

// resolveMigrationAddresses resolves the migration address of every VM
// host of the apply once, after the preflight and before any node is
// prepared (section 6.1a of the design), into r.libvirtAddrs: the
// certificate of each VM host and the firewall sources of its peers come
// from it, so a node prepared early knows the peers prepared later. Only
// with migration on.
//
// A VM host not reached keeps its allowance on its peers: its address is
// the one the plan gives (migration_address, or the cluster address when
// no interface is to be read), else the last one its reachable peers'
// records name (Record.Peers). The firewall reconciliation is declarative
// (a rule the spec lacks is removed) and its backends have no common way
// to read one rule back, so the record is where the last address is kept.
//
// It also collects r.libvirtPending (with migration on or off): the
// probed records of the nodes whose removal waits for its restart.
//
// The VM hosts that a limited run leaves out come later (resolveLeftOutAddresses).
func (r *Runner) resolveMigrationAddresses(ts []*target) error {
	r.libvirtPending = map[string]*libvirt.Record{}
	for _, t := range ts {
		if rec := t.libvirtRecord; rec != nil && rec.ListenerPending() && rec.Address != "" && r.libvirtRemoves(t) {
			r.libvirtPending[config.NodeKey(t.node)] = rec
		}
	}
	r.libvirtAddrs = map[string]string{}
	if !r.plan.Libvirt.MigrationOn() {
		return nil
	}
	var errs []error
	var unreached []*target
	known := map[string]string{}
	for _, t := range ts {
		if t.leftOut || !r.plan.LibvirtSelects(t.node, t.isMaster) {
			continue
		}
		if addr := r.recorded(t.node).MigrationAddress; addr != "" {
			known[config.NodeKey(t.node)] = addr
		}
		if t.err != nil || t.conn == nil || t.facts == nil {
			unreached = append(unreached, t)
			continue
		}
		addr, err := r.migrationAddress(t)
		if err != nil {
			errs = append(errs, err)
			if r.check != nil { // an apply ends here, a check of the daemon compares the others
				unreached = append(unreached, t)
			}
			continue
		}
		r.libvirtAddrs[config.NodeKey(t.node)] = addr
		rec, _, err := libvirt.ReadRecord(t.conn)
		if err != nil {
			errs = append(errs, fmt.Errorf("node [%s]: %w (nothing was changed)", t.node.Host, err))
			continue
		}
		for k, a := range rec.Peers {
			if _, ok := known[k]; !ok {
				known[k] = a
			}
		}
	}
	for _, t := range unreached {
		key := config.NodeKey(t.node)
		if addr, ok, err := r.plannedMigrationAddress(t.node); err == nil && ok {
			r.libvirtAddrs[key] = addr
			r.printf("    [WARN] libvirt: %s not reached; its plan address %s is kept in the peers' migration rules\n", t.node.Host, addr)
			continue
		}
		if addr, ok := known[key]; ok {
			r.libvirtAddrs[key] = addr
			r.printf("    [WARN] libvirt: %s not reached; its migration rules on the peers are kept\n", t.node.Host)
			continue
		}
		r.printf("    [WARN] libvirt: %s not reached and its migration address is not known; the peers get no migration rules for it\n", t.node.Host)
	}
	return errors.Join(errs...)
}

// plannedMigrationAddress returns the migration address of a node without
// reading it: its migration_address, or its address in the cluster
// (NodeConfig.Address) when no interface is to be read. ok is false when
// only the node tells the address.
func (r *Runner) plannedMigrationAddress(n *config.NodeConfig) (addr string, ok bool, err error) {
	if l := n.Libvirt; l != nil && l.MigrationAddress != "" {
		a, err := netip.ParseAddr(l.MigrationAddress)
		if err != nil {
			return "", false, fmt.Errorf("node [%s]: libvirt migration_address %q is not an IP address (nothing was changed)", n.Host, l.MigrationAddress)
		}
		return a.String(), true, nil
	}
	if r.migrationInterface(n) != "" || r.addrs.unknown[config.NodeKey(n)] {
		return "", false, nil
	}
	a := n.Address()
	ip, err := netip.ParseAddr(a)
	if err != nil {
		return "", false, fmt.Errorf("node [%s]: libvirt migration needs an IP address, and the cluster address of the node is the name %s: "+
			"set its cluster_address, cluster_interface or cluster_network, libvirt.migration.interface, or migration_interface or migration_address in the node's libvirt block (nothing was changed)",
			n.Host, a)
	}
	return ip.String(), true, nil
}

// migrationInterface is the interface whose first IPv4 address is the
// node's migration address: the node's migration_interface, else the
// block's; "" when none applies.
func (r *Runner) migrationInterface(n *config.NodeConfig) string {
	if l := n.Libvirt; l != nil && l.MigrationAddress != "" {
		return ""
	}
	if l := n.Libvirt; l != nil && l.MigrationInterface != "" {
		return l.MigrationInterface
	}
	return r.plan.Libvirt.Migration.Interface
}

// migrationAddress returns the migration address of a VM host by the
// precedence of section 3.2: the node's migration_address (which must be
// an address of the node), the node's migration_interface, the block's
// migration.interface (the first IPv4 address of the interface), the
// cluster address, the host. It reads the node and changes nothing.
func (r *Runner) migrationAddress(t *target) (string, error) {
	n := t.node
	if iface := r.migrationInterface(n); iface != "" {
		have, err := nodeAddresses(t.conn, true, iface)
		if err != nil {
			return "", fmt.Errorf("node [%s]: libvirt migration interface %s: %w (nothing was changed)", n.Host, iface, err)
		}
		// A link-local one stays possible: two VM hosts can have a cable of their own.
		i := slices.IndexFunc(have, isMachine)
		if i < 0 {
			return "", fmt.Errorf("node [%s]: libvirt migration interface %s has no IPv4 address (nothing was changed)", n.Host, iface)
		}
		return have[i].String(), nil
	}
	addr, _, err := r.plannedMigrationAddress(n)
	if err != nil {
		return "", err
	}
	if l := n.Libvirt; l != nil && l.MigrationAddress != "" {
		want := netip.MustParseAddr(addr)
		have, err := nodeAddresses(t.conn, want.Is4(), "")
		if err != nil {
			return "", fmt.Errorf("node [%s]: libvirt migration_address %s: the addresses of the node: %w (nothing was changed)", n.Host, want, err)
		}
		if !slices.Contains(have, want.Unmap()) {
			return "", fmt.Errorf("node [%s]: libvirt migration_address %s is not an address of the node (nothing was changed)", n.Host, want)
		}
	}
	return addr, nil
}

// nodeAddresses returns the addresses of the node (ip -o addr), IPv4 or
// IPv6, of one interface or of all, in the order ip prints them. An
// interface that does not exist has none.
func nodeAddresses(conn connector.Connector, v4 bool, iface string) ([]netip.Addr, error) {
	cmd := "ip -6 -o addr show"
	if v4 {
		cmd = "ip -4 -o addr show"
	}
	if iface != "" {
		cmd += " dev " + connector.ShellQuote(iface) + " 2>/dev/null || true"
	}
	out, err := connector.QueryStdout(conn, cmd)
	if err != nil {
		return nil, err
	}
	var res []netip.Addr
	for _, a := range parseCards(out) {
		res = append(res, a.addr)
	}
	return res, nil
}

// libvirtFirewallExtras are the firewall rules of live migration on a VM
// host (section 7.4): the TLS port and QEMU's migration ports, tcp, from
// migration.cidrs, or else from the migration addresses of the other VM
// hosts of the apply (/32, /128 for IPv6). nil for a node the block does
// not select, with migration off, and when there is no source: empty
// sources would open the ports to anyone.
//
// A removal that waits for its restart (Review Focus 3: a migration runs)
// keeps the rules: the node itself keeps them from the peers its record
// names, with its recorded port range, until the apply that finishes the
// removal; a VM host keeps among its sources the address of each such
// node whose record names it as a peer (r.libvirtPending, as the probe
// found it, so a peer lets go one apply after the removal finished). For a
// node that a limited run leaves out and does not read, the list of
// installed nodes says it (r.libvirtLeaving).
func (r *Runner) libvirtFirewallExtras(t *target) []firewall.Extra {
	if t.isWindows() {
		return nil
	}
	if rec := t.libvirtRecord; rec != nil && rec.ListenerPending() && r.libvirtRemoves(t) {
		return pendingLibvirtExtras(rec)
	}
	c := r.plan.Libvirt
	if !c.MigrationOn() || !r.plan.LibvirtSelects(t.node, t.isMaster) {
		return nil
	}
	sources := slices.Clone(c.Migration.CIDRs)
	add := func(a string) {
		addr, err := netip.ParseAddr(a)
		if err != nil {
			return
		}
		if src := netip.PrefixFrom(addr, addr.BitLen()).String(); !slices.Contains(sources, src) {
			sources = append(sources, src)
		}
	}
	self := config.NodeKey(t.node)
	if len(sources) == 0 {
		for _, n := range r.plan.LibvirtNodes() {
			if key := config.NodeKey(n.Node); key != self {
				add(r.libvirtAddrs[key])
			}
		}
		for _, key := range slices.Sorted(maps.Keys(r.libvirtPending)) {
			if _, peer := r.libvirtPending[key].Peers[self]; peer && key != self {
				add(r.libvirtPending[key].Address)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(r.libvirtLeaving)) {
			if r.libvirtPending[key] == nil { // nobody read its record
				add(r.libvirtLeaving[key])
			}
		}
	}
	if len(sources) == 0 {
		return nil
	}
	lo, hi := c.MigrationPorts()
	return migrationExtras(sources, lo, hi)
}

// pendingLibvirtExtras are the migration rules of a node whose removal
// waits for its restart, with the port range its record names (the
// default range for a record without one): from the recorded
// migration.cidrs, else from the recorded peers' addresses.
func pendingLibvirtExtras(rec *libvirt.Record) []firewall.Extra {
	sources := slices.Clone(rec.CIDRs)
	if len(sources) == 0 {
		for _, a := range rec.Peers {
			if addr, err := netip.ParseAddr(a); err == nil {
				if src := netip.PrefixFrom(addr, addr.BitLen()).String(); !slices.Contains(sources, src) {
					sources = append(sources, src)
				}
			}
		}
		slices.Sort(sources)
	}
	if len(sources) == 0 {
		return nil
	}
	lo, hi := config.DefaultLibvirtMigrationPortMin, config.DefaultLibvirtMigrationPortMax
	if len(rec.Ports) == 2 {
		lo, hi = rec.Ports[0], rec.Ports[1]
	}
	return migrationExtras(sources, lo, hi)
}

// migrationExtras are the two rules of live migration from sources: the TLS
// port and QEMU's port range.
func migrationExtras(sources []string, lo, hi int) []firewall.Extra {
	return []firewall.Extra{
		{Port: strconv.Itoa(config.LibvirtTLSPort), Proto: "tcp", Sources: sources},
		{Port: strconv.Itoa(lo) + ":" + strconv.Itoa(hi), Proto: "tcp", Sources: slices.Clone(sources)},
	}
}

// libvirtMigration is the migration part of the libvirt step on a VM host
// (sections 6.4 and 7.3): the TLS files, the managed keys, the TLS listener
// (on OpenRC the --listen token), then one restart of the daemons when
// something changed, which restartLibvirt defers while a migration runs.
// The record names every file, key, token and unit before it is changed,
// so an apply cut off halfway leaves a record of what may have changed. A
// CA copy that holds the region CA already is adopted (Record.Adopted,
// never removed); kept certificate and key copies go into Files, since a
// leftover key is a live credential of the region; a TLS unit the operator
// enabled is not recorded. The record also keeps the peers' addresses the
// firewall allows, and the node's own address and port range, for the
// firewall while a removal waits.
// p is the profile of the daemon the node runs. start, when not nil, goes
// into the restart when there is one. restarted reports that restartLibvirt
// ran (or deferred), with it.
func (r *Runner) libvirtMigration(t *target, p *libvirt.Profile, start *libvirtStart) (restarted bool, err error) {
	if !r.plan.Libvirt.MigrationOn() {
		return false, nil
	}
	self := config.NodeKey(t.node)
	addr, ok := r.libvirtAddrs[self]
	if !ok {
		return false, errors.New("libvirt: the migration address of the node was not resolved")
	}
	rec, _, err := libvirt.ReadRecord(t.conn)
	if err != nil {
		return false, err
	}
	cert, key, reissued, err := r.libvirtHostCert(t, addr)
	if err != nil {
		return false, err
	}
	w := &libvirtRecorder{r: r, t: t, rec: rec, restart: "migration setup changed"}
	peers := maps.Clone(r.libvirtAddrs)
	delete(peers, self)
	lo, hi := r.plan.Libvirt.MigrationPorts()
	ports := []int{lo, hi}
	cidrs := slices.Clone(r.plan.Libvirt.Migration.CIDRs)
	dirty := !rec.TLS || !maps.Equal(rec.Peers, peers) || rec.Address != addr || !slices.Equal(rec.Ports, ports) || !slices.Equal(rec.CIDRs, cidrs)
	rec.TLS, rec.Peers, rec.Address, rec.Ports, rec.CIDRs = true, peers, addr, ports, cidrs
	if key == nil {
		// The certificate is kept: its copies are the deployer's.
		for _, f := range slices.Concat(libvirtHostCertCopies, libvirtHostKeyCopies) {
			if !slices.Contains(rec.Files, f) {
				rec.Files = append(rec.Files, f)
				dirty = true
			}
		}
	}
	if dirty {
		if err := w.save(); err != nil {
			return false, err
		}
	}
	var why []string
	files := libvirt.TLSFiles{CA: certPEMOf(r.libvirtCA), Cert: cert, Key: key}
	if p := t.preview(); p != nil && r.libvirtCA == nil {
		for _, c := range libvirt.CACopyPaths() {
			p.Explain(c, "made by the first apply")
		}
	}
	if key != nil { // a new certificate, so files change
		if err := w.markRestart(); err != nil {
			return false, err
		}
	}
	tlsChanged := false
	for _, s := range libvirt.TLSSteps(p, files) {
		adopted, err := w.adoptCA(s)
		if err != nil {
			return false, err
		}
		var changed bool
		if adopted {
			changed, err = w.run(s) // its mode at most
		} else {
			changed, err = w.writeFile(s)
		}
		if err != nil {
			return false, err
		}
		tlsChanged = tlsChanged || changed
	}
	if reissued {
		r.printf("    -> [%s] libvirt: host certificate issued (migration address %s)\n", t.node.Host, addr)
	}
	if tlsChanged {
		why = append(why, "TLS files")
	}
	keysChanged, err := w.editKeys(r.libvirtWantedKeys(p, addr), libvirt.ShippedDefaults(p))
	if err != nil {
		return false, err
	}
	if keysChanged {
		why = append(why, "configuration")
	}
	listener, err := w.listener(p)
	if err != nil {
		return false, err
	}
	if listener {
		why = append(why, "TLS listener")
	}
	var reasons []string
	if len(why) > 0 {
		reasons = append(reasons, strings.Join(why, ", ")+" changed")
	}
	// An enabled TLS socket that is not active starts inside the restart:
	// after the migration check, so a running migration defers it with the
	// restart (the marker), and an apply that finds it still inactive
	// restarts for it alone.
	var before func() error
	if start := libvirt.ListenerStartCommand(p); start != "" {
		q := connector.ShellQuote(p.TLSUnit)
		active, err := connector.QueryStdout(t.conn, "systemctl is-active --quiet "+q+" && echo active || true")
		if err != nil {
			return false, fmt.Errorf("libvirt: the state of %s: %w", p.TLSUnit, err)
		}
		if strings.TrimSpace(active) != "active" {
			reasons = append(reasons, "start "+p.TLSUnit)
			before = func() error {
				if out, err := connector.Change(t.conn, "libvirt: "+p.TLSUnit+" started", start); err != nil {
					return fmt.Errorf("libvirt: start of %s: %w (output: %s)", p.TLSUnit, err, strings.TrimSpace(out))
				}
				return nil
			}
		}
	}
	if len(reasons) == 0 {
		return false, nil
	}
	reasons, before = withStart(start, reasons, before)
	_, err = r.restartLibvirtWith(t, strings.Join(reasons, "; "), true, before)
	return true, err
}

// libvirtRecorder writes the libvirt record of a node ahead of each change
// it names.
type libvirtRecorder struct {
	r   *Runner
	t   *target
	rec *libvirt.Record
	// restart, when set, is the reason of the restart that the changes need. Its
	// marker comes before the first of them (markRestart), so an apply that is
	// cut off between a change and the restart leaves the restart to the next
	// one, which finds nothing to change any more.
	restart string
	marked  bool
}

// markRestart writes the marker of the restart, once.
func (w *libvirtRecorder) markRestart() error {
	if w.restart == "" || w.marked {
		return nil
	}
	w.marked = true
	return w.r.markLibvirtRestart(w.t, w.restart)
}

// save writes the record (only when its content changed).
func (w *libvirtRecorder) save() error {
	return w.r.runSteps(w.t, "libvirt", []step.Step{w.rec.Step()})
}

// run runs one step and reports whether it changed the node.
func (w *libvirtRecorder) run(s step.Step) (bool, error) {
	ex := &step.Executor{Conn: w.t.conn, Host: w.t.node.Host, Out: w.r.out()}
	res, err := ex.Run(w.r.abortCtx(), &s)
	if err != nil {
		return false, fmt.Errorf("libvirt: %w", err)
	}
	w.t.wrote = w.t.wrote || res.Changed
	return res.Changed, nil
}

// writeFile runs a step that writes files after the record names them in
// Files (write-ahead). A file the step did not write after all leaves
// Files again: Files names only what the deployer wrote.
func (w *libvirtRecorder) writeFile(s step.Step) (bool, error) {
	var added []string
	for _, p := range s.Paths() {
		if !slices.Contains(w.rec.Files, p) {
			added = append(added, p)
		}
	}
	if len(added) > 0 {
		w.rec.Files = append(w.rec.Files, added...)
		if err := w.save(); err != nil {
			return false, err
		}
	}
	changed, err := w.run(s)
	if err != nil || changed || len(added) == 0 {
		return changed, err
	}
	w.rec.Files = slices.DeleteFunc(w.rec.Files, func(p string) bool { return slices.Contains(added, p) })
	return false, w.save()
}

// adoptCA records a CA copy that the record does not name in Files and
// that holds the region CA already in Adopted, not in Files: it may be the
// operator's, and removal never deletes it. It reports whether the step's
// file is adopted (then the step only syncs its mode).
func (w *libvirtRecorder) adoptCA(s step.Step) (bool, error) {
	paths := s.Paths()
	if len(paths) != 1 || !slices.Contains(libvirt.CACopyPaths(), paths[0]) || slices.Contains(w.rec.Files, paths[0]) {
		return false, nil
	}
	p := paths[0]
	exists, err := w.t.conn.FileExists(p)
	if err != nil || !exists {
		return false, err
	}
	data, err := w.t.conn.ReadFile(p)
	if err != nil {
		return false, fmt.Errorf("libvirt: %s: %w", p, err)
	}
	if !bytes.Equal(data, certPEMOf(w.r.libvirtCA)) {
		return false, nil
	}
	if !slices.Contains(w.rec.Adopted, p) {
		w.rec.Adopted = append(w.rec.Adopted, p)
		if err := w.save(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// editKeys sets the managed keys in the configuration files the packages
// installed, each file after the record names its keys. The stored record
// is the prior of EditKeys, so the deployer's own line of an earlier apply
// with another value is replaced, and the entries are merged, so nothing
// recorded is ever dropped. A missing file is an error: the deployer does
// not make libvirt's configuration.
func (w *libvirtRecorder) editKeys(want map[string][]libvirt.Key, defaults []libvirt.Default) (bool, error) {
	changed := false
	for _, file := range slices.Sorted(maps.Keys(want)) {
		data, err := w.readConf(file)
		if w.confPending(file, err) {
			changed = true
			continue
		}
		if err != nil {
			return changed, err
		}
		out, keys, err := libvirt.EditKeys(data, file, want[file], defaults, w.rec.Keys)
		if err != nil {
			return changed, fmt.Errorf("libvirt: %w", err)
		}
		if len(keys) == 0 {
			continue
		}
		w.rec.Keys = libvirt.MergeRecords(w.rec.Keys, keys)
		if err := w.save(); err != nil {
			return changed, err
		}
		ch, err := w.writeConf(file, out)
		if err != nil {
			return changed, err
		}
		changed = changed || ch
	}
	return changed, nil
}

// listener turns the TLS listener on: the TLS socket of a systemd profile,
// recorded as a unit the deployer enabled when it was not on; on OpenRC
// the --listen token in LIBVIRTD_OPTS, recorded with the original line.
func (w *libvirtRecorder) listener(p *libvirt.Profile) (bool, error) {
	if p.OpenRC {
		data, err := w.readConf(libvirt.ConfDLibvirtd)
		if w.confPending(libvirt.ConfDLibvirtd, err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		out, tok := libvirt.AddToken(data, libvirt.ConfDLibvirtd, "LIBVIRTD_OPTS", libvirt.ListenToken)
		if tok == nil {
			return false, nil // there already; the stored entry stays
		}
		w.rec.Tokens = libvirt.MergeTokens(w.rec.Tokens, []libvirt.RecordedToken{*tok})
		if err := w.save(); err != nil {
			return false, err
		}
		return w.writeConf(libvirt.ConfDLibvirtd, out)
	}
	added := !slices.Contains(w.rec.Units, p.TLSUnit)
	if added {
		w.rec.Units = append(w.rec.Units, p.TLSUnit)
		if err := w.save(); err != nil {
			return false, err
		}
	}
	changed, err := w.run(libvirt.ListenerStep(p))
	if err != nil || changed || !added {
		return changed, err
	}
	w.rec.Units = slices.DeleteFunc(w.rec.Units, func(u string) bool { return u == p.TLSUnit })
	return false, w.save()
}

// errConfMissing is the error of readConf for a file the node does not have.
var errConfMissing = errors.New("is missing")

// confPending says whether readConf found no file (err) because a package of
// this run brings it: a preview records then that the file is edited.
func (w *libvirtRecorder) confPending(file string, err error) bool {
	if !errors.Is(err, errConfMissing) {
		return false
	}
	on := w.r.pendingLibvirtPackage(w.t, false)
	if on == "" {
		return w.t.leftOpen(file, err.Error())
	}
	dependsOn(w.t.preview(), file, on)
	return true
}

// readConf reads a configuration file the libvirt packages install.
func (w *libvirtRecorder) readConf(file string) ([]byte, error) {
	ok, err := w.t.conn.FileExists(file)
	if err != nil {
		return nil, fmt.Errorf("libvirt: %s: %w", file, err)
	}
	if !ok {
		return nil, fmt.Errorf("libvirt: %s %w: the libvirt packages install it, and the deployer does not make it", file, errConfMissing)
	}
	data, err := w.t.conn.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("libvirt: %s: %w", file, err)
	}
	return data, nil
}

// writeConf writes an edited configuration file with the mode it has
// (confMode), after the marker of the restart that it needs.
func (w *libvirtRecorder) writeConf(file string, content []byte) (bool, error) {
	if err := w.markRestart(); err != nil {
		return false, err
	}
	return w.run(step.Step{Name: "libvirt configuration " + file, Files: []step.File{{Path: file, Mode: confMode(w.t.conn, file), Content: content}}})
}

// libvirtRemoves reports whether a node gets the removal (section 8 of the
// design): a Linux node whose probed record names something that the plan no
// longer wants on it. That is all of it without the block, on a node that is
// not selected and with the daemon off, and the migration setup with migration
// off.
func (r *Runner) libvirtRemoves(t *target) bool {
	rec := t.libvirtRecord
	if rec == nil || t.facts == nil || t.isWindows() {
		return false
	}
	if !r.libvirtDaemonOn(t) {
		// An empty record is that of a removal without its restart.
		return rec.Removable() || rec.Empty()
	}
	migration, _ := rec.SplitQEMUUser()
	return !r.plan.Libvirt.MigrationOn() && migration.Removable()
}

// libvirtDaemonOn reports whether the plan wants the libvirt daemon on a node.
func (r *Runner) libvirtDaemonOn(t *target) bool {
	return r.libvirtSelects(t) && r.plan.Libvirt.DaemonOn()
}

// removeLibvirt removes what the deployer added for live migration on a
// node, by its record and only what it names (section 8). The user of QEMU goes
// with it only when the plan does not want the daemon any more. The
// configuration lines are restored at once when they still read what the
// deployer wrote (a changed one stays, with a warning), on OpenRC with the
// --listen token: the daemons read them only at start. The recorded files
// (never an adopted CA copy) and the TLS units it enabled go together with
// the restart of the daemons (restartLibvirtWith), and are deferred with it
// while a migration runs: a post-copy recovery reads the certificates
// again, and a daemon its socket starts needs the CA. The record then
// keeps the files and the listener, the firewall keeps the node's
// migration rules, and the next apply finishes. The record shrinks after
// each part and is deleted at the end, unless CRB or the user of QEMU is left
// in it. The packages, the daemon, libvirt-guests and the domains stay. start,
// when not nil, goes into its restart; restarts reports that the restart ran
// or was deferred, with it.
func (r *Runner) removeLibvirt(t *target, start *libvirtStart) (restarts bool, err error) {
	rec, ok, err := libvirt.ReadRecord(t.conn)
	if err != nil {
		return false, err
	}
	if !ok || !rec.Removable() && !rec.Empty() {
		t.libvirtRecord = nil
		return false, nil
	}
	t.libvirtRecord = rec
	gone, setup := rec, rec.SetupName()
	var kept []libvirt.RecordedKey
	if r.libvirtDaemonOn(t) {
		gone, kept = rec.SplitQEMUUser()
		setup = gone.SetupName()
	}
	conf, err := readLibvirtConf(t.conn, gone)
	if err != nil {
		return false, err
	}
	restore, withRestart, notes := libvirt.RemovalSteps(gone, conf)
	for _, n := range notes {
		r.printf("    [WARN] [%s] libvirt: %s\n", t.node.Host, n)
	}
	w := &libvirtRecorder{r: r, t: t, rec: rec}
	// The files of a migration setup keep the removal open until the restart. The
	// user of QEMU has none, so the marker comes first, as in libvirtQEMUUser.
	if _, user := gone.SplitQEMUUser(); len(user) > 0 && len(restore) > 0 {
		if err := r.markLibvirtRestart(t, setup+" removed"); err != nil {
			return false, err
		}
	}
	changed := false
	for _, s := range restore {
		ch, err := w.run(s)
		if err != nil {
			return false, err
		}
		if ch {
			r.printf("    -> [%s] libvirt: %s restored\n", t.node.Host, s.Files[0].Path)
		}
		changed = changed || ch
	}
	rec.DropRestored()
	rec.Keys = kept
	if err := w.save(); err != nil {
		return false, err
	}
	pending, err := t.conn.FileExists(libvirt.RestartMarker)
	if err != nil {
		return false, fmt.Errorf("libvirt restart marker: %w", err)
	}
	if changed || pending || rec.ListenerPending() || len(rec.Files) > 0 {
		reasons, before := withStart(start, []string{setup + " removed"}, func() error {
			for _, s := range withRestart {
				if _, err := w.run(s); err != nil {
					return err
				}
				if len(s.Remove) > 0 {
					rec.DropFiles()
					if err := w.save(); err != nil {
						return err
					}
				}
			}
			return nil
		})
		restarts = true
		done, err := r.restartLibvirtAs(t, strings.Join(reasons, "; "), true, before, true)
		if err != nil || !done {
			return true, err
		}
	}
	rec.DropTLS()
	if !rec.Empty() {
		if err := w.save(); err != nil {
			return restarts, err
		}
	} else if _, err := w.run(step.Step{Name: "libvirt record", Remove: []string{libvirt.RecordPath}}); err != nil {
		return restarts, err
	}
	t.libvirtRecord = nil
	r.printf("    -> [%s] libvirt: the %s removed (packages, daemon and domains kept)\n", t.node.Host, setup)
	return restarts, nil
}

// readLibvirtConf reads the configuration files the record names lines
// of, with their modes; a file the node lacks is left out (the removal
// notes it).
func readLibvirtConf(conn connector.Connector, rec *libvirt.Record) (map[string]libvirt.ConfFile, error) {
	conf := map[string]libvirt.ConfFile{}
	for _, file := range rec.ConfPaths() {
		ok, err := conn.FileExists(file)
		if err != nil {
			return nil, fmt.Errorf("libvirt: %s: %w", file, err)
		}
		if !ok {
			continue
		}
		data, err := conn.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("libvirt: %s: %w", file, err)
		}
		conf[file] = libvirt.ConfFile{Content: data, Mode: confMode(conn, file)}
	}
	return conf, nil
}

// confMode is the mode of a libvirt configuration file on the node: 0600
// for qemu.conf and 0644 for the others when the node cannot tell.
func confMode(conn connector.Connector, file string) os.FileMode {
	mode := os.FileMode(0o644)
	if file == "/etc/libvirt/qemu.conf" {
		mode = 0o600
	}
	if c, ok := conn.(connector.Chmoder); ok {
		if m, err := c.FileMode(file); err == nil {
			mode = m.Perm()
		}
	}
	return mode
}

// libvirtUninstallFragment is the libvirt removal of a decommissioned
// Linux node (libvirt.UninstallScript), for its uninstall script: "" when
// the node has no record or one with nothing to remove. A node whose
// distribution has no libvirt profile is warned about and keeps what the
// record names.
func (r *Runner) libvirtUninstallFragment(conn connector.Connector, facts *host.Facts, nodeHost string) (string, error) {
	rec, ok, err := libvirt.ReadRecord(conn)
	if err != nil || !ok || !rec.Removable() {
		return "", err
	}
	p, err := libvirt.ProfileFor(facts)
	if err == nil {
		p, err = libvirt.DetectMonolithic(conn, p)
	}
	if err != nil {
		r.printf("    [WARN] [%s] libvirt: the %s is not removed: %v\n", nodeHost, rec.SetupName(), err)
		return "", nil
	}
	conf, err := readLibvirtConf(conn, rec)
	if err != nil {
		return "", err
	}
	script, notes := libvirt.UninstallScript(p, rec, conf, nodeHost)
	for _, n := range notes {
		r.printf("    [WARN] [%s] libvirt: %s\n", nodeHost, n)
	}
	return script, nil
}
