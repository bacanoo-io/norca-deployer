// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// The removal (section 8 of the design): what the deployer added for live
// migration goes, by the record and only what it names, and the user of QEMU
// with the block (SplitQEMUUser). The packages, the daemon, libvirt-guests and
// every domain stay; so does an enabled CRB.

// ConfFile is a configuration file the record names, as the node has it.
type ConfFile struct {
	Content []byte
	Mode    os.FileMode
}

// ConfPaths are the configuration files whose lines the record names (its
// keys and tokens), sorted, each once.
func (r *Record) ConfPaths() []string {
	var res []string
	for _, k := range r.Keys {
		res = append(res, k.File)
	}
	for _, t := range r.Tokens {
		res = append(res, t.File)
	}
	slices.Sort(res)
	return slices.Compact(res)
}

// Removable reports whether the record names something the removal takes
// away: anything but CRB, which stays enabled.
func (r *Record) Removable() bool {
	return len(r.Files) > 0 || len(r.Adopted) > 0 || len(r.Keys) > 0 || len(r.Tokens) > 0 ||
		len(r.Units) > 0 || r.TLS || len(r.Peers) > 0 || r.Address != "" || len(r.Ports) > 0 || len(r.CIDRs) > 0
}

// ListenerPending reports whether the record still has the TLS listener:
// a removal that waits for its restart keeps it, and the firewall keeps
// the node's migration rules meanwhile.
func (r *Record) ListenerPending() bool { return r.TLS || len(r.Units) > 0 }

// Empty reports whether the record names nothing any more: the removal deletes
// it after its restart. One with CRB stays.
func (r *Record) Empty() bool { return !r.CRB && !r.Removable() }

// DropRestored takes out of the record what the restore of the
// configuration settled: the lines (restored, or the operator's now) and
// the adopted CA copies (never deleted, only no longer the record's).
func (r *Record) DropRestored() {
	r.Adopted, r.Keys, r.Tokens = nil, nil, nil
}

// DropFiles takes out the files, after they were removed.
func (r *Record) DropFiles() { r.Files = nil }

// DropTLS takes out the TLS listener, the peers, the migration address,
// ports and cidrs, after the listener was stopped and the daemon restarted.
func (r *Record) DropTLS() {
	r.Units, r.TLS, r.Peers, r.Address, r.Ports, r.CIDRs = nil, false, nil, "", nil, nil
}

// restoreConf restores the lines the record names in the configuration
// files (RestoreKeys, RemoveToken): the files that change, and the notes of
// the lines the operator changed since and of the files the node lacks.
func restoreConf(rec *Record, conf map[string]ConfFile) (map[string]ConfFile, []string) {
	out := map[string]ConfFile{}
	var notes []string
	for _, file := range rec.ConfPaths() {
		c, ok := conf[file]
		if !ok {
			notes = append(notes, fmt.Sprintf("%s is missing; the lines norca-deployer set in it were not restored", file))
			continue
		}
		var keys []RecordedKey
		for _, k := range rec.Keys {
			if k.File == file {
				keys = append(keys, k)
			}
		}
		content, n := RestoreKeys(c.Content, keys)
		notes = append(notes, n...)
		for _, t := range rec.Tokens {
			if t.File != file {
				continue
			}
			var note string
			content, note = RemoveToken(content, t)
			if note != "" {
				notes = append(notes, note)
			}
		}
		if !bytes.Equal(content, c.Content) {
			out[file] = ConfFile{Content: content, Mode: c.Mode}
		}
	}
	return out, notes
}

// RemovalSteps returns the steps that remove what the record names, in two
// groups. restore restores the configuration lines it set (conf holds the
// files of rec.ConfPaths as the node has them; a line the operator changed
// since stays, and a note says so), on OpenRC the --listen token with
// them: it may run at once, since the daemons read their configuration
// only at start. withRestart goes together with the daemon restart, and is
// deferred with it while a migration runs: the files it wrote removed
// (Files; an adopted CA copy only when Files names it too), since a
// post-copy recovery reads the certificates again and a daemon started by
// its socket needs the CA, then the TLS units it enabled disabled and
// stopped (ListenerOffStep). Nothing is uninstalled. notes are for the
// operator.
func RemovalSteps(rec *Record, conf map[string]ConfFile) (restore, withRestart []step.Step, notes []string) {
	restored, notes := restoreConf(rec, conf)
	for _, file := range rec.ConfPaths() {
		if c, ok := restored[file]; ok {
			restore = append(restore, step.Step{
				Name:  "libvirt configuration " + file + " restored",
				Files: []step.File{{Path: file, Mode: c.Mode, Content: c.Content}},
			})
		}
	}
	if len(rec.Files) > 0 {
		withRestart = append(withRestart, step.Step{Name: "libvirt TLS files", Remove: slices.Clone(rec.Files)})
	}
	if s := ListenerOffStep(rec); s.Name != "" {
		withRestart = append(withRestart, s)
	}
	return restore, withRestart, notes
}

// ListenerOffStep disables and stops the TLS units the record names (the
// ones the deployer enabled): the zero Step when there are none (OpenRC,
// or a unit the operator had enabled).
func ListenerOffStep(rec *Record) step.Step {
	if len(rec.Units) == 0 {
		return step.Step{}
	}
	var check, apply []string
	for _, u := range rec.Units {
		q := connector.ShellQuote(u)
		check = append(check, "! systemctl is-enabled --quiet "+q+" && ! systemctl is-active --quiet "+q)
		apply = append(apply, "systemctl disable --now "+q, "log "+connector.ShellQuote(u+" disabled and stopped"))
	}
	return step.Step{
		Name:  "libvirt TLS listener off",
		Check: strings.Join(check, " && "),
		Apply: strings.Join(apply, "\n"),
	}
}

// RestartUnits are the libvirt daemons a restart takes, for the profile of
// the daemon the node runs: the server service (libvirtd, or virtproxyd,
// which reads the TLS files and the allowed DN list), and with qemu on the
// modular family virtqemud too (qemu.conf, the QEMU TLS files).
func RestartUnits(p *Profile, qemu bool) []string {
	if p.Modular && qemu {
		return []string{"virtqemud.service", p.ServerService}
	}
	return []string{p.ServerService}
}

// UninstallScript is the removal as a POSIX fragment for the uninstall
// script of a decommissioned node (nodeHost names it in the warning),
// which runs it before it removes /var/lib/norca-deployer (the record). It
// follows the rules of RemovalSteps: only the recorded files, the lines
// restored when they are unchanged, only the recorded units. The lines are
// restored in every case. When no domain is active (none can be migrating
// then) the TLS units stop, the recorded files go and the running daemons
// restart. Otherwise nothing is stopped and the files stay: the units are
// only disabled, and the warning names the daemons to restart and every
// file to remove afterwards, since the record goes with the state
// directory. "" when the record names nothing to remove.
func UninstallScript(p *Profile, rec *Record, conf map[string]ConfFile, nodeHost string) (script string, notes []string) {
	if !rec.Removable() {
		return "", nil
	}
	q := connector.ShellQuote
	var b strings.Builder
	b.WriteString("# libvirt: what norca-deployer set up there (its record)\n")
	restored, notes := restoreConf(rec, conf)
	for _, file := range rec.ConfPaths() {
		if c, ok := restored[file]; ok {
			b.WriteString("printf '%s' " + q(string(c.Content)) + " >" + q(file) + "\n")
		}
	}
	units := RestartUnits(p, true)
	quoted := make([]string, len(units))
	for i, u := range units {
		quoted[i] = q(u)
	}
	restart := "systemctl try-restart " + strings.Join(quoted, " ")
	if p.OpenRC {
		restart = "rc-service --ifstarted " + quoted[0] + " restart"
	}
	b.WriteString(`if out=$(` + virshSystem + `list --name 2>/dev/null) && [ -z "$(printf '%s' "$out" | tr -d '[:space:]')" ]; then` + "\n")
	for _, u := range rec.Units {
		b.WriteString("  systemctl disable --now " + q(u) + "\n")
	}
	if len(rec.Files) > 0 {
		files := make([]string, len(rec.Files))
		for i, f := range rec.Files {
			files[i] = q(f)
		}
		b.WriteString("  rm -f " + strings.Join(files, " ") + "\n")
	}
	b.WriteString("  " + restart + "\n")
	b.WriteString("  log " + q("libvirt: the "+rec.SetupName()+" removed; "+strings.Join(units, " ")+" restarted when running") + "\n")
	b.WriteString("else\n")
	for _, u := range rec.Units {
		b.WriteString("  systemctl disable " + q(u) + "\n")
	}
	// The TLS socket stops first: it would start the restarted daemon
	// without the removed CA. Stopping a socket touches neither the running
	// daemon nor a migration in flight.
	warn := "libvirt: domains are running on " + nodeHost + " (or virsh did not answer); after they are stopped or migrated, "
	if len(rec.Units) > 0 {
		warn += "stop " + strings.Join(rec.Units, " ") + ", "
	}
	warn += "restart " + strings.Join(units, " ")
	if len(rec.Files) > 0 {
		warn += ", then remove these files: " + strings.Join(rec.Files, " ")
	}
	b.WriteString("  warn " + q(warn) + "\n")
	b.WriteString("fi\n")
	return b.String(), notes
}
