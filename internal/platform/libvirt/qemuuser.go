// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The user of the QEMU processes. Debian and the RHEL family build libvirt with one. The
// package of Alpine makes the account, but QEMU runs as root there until qemu.conf names it,
// and no security driver holds a guest either: this user is all that is between a guest and
// its host.

// QEMUUserKeys are the keys that give QEMU its user and group, per file: none where the
// package of the distribution does it (Profile.QEMUUser).
func QEMUUserKeys(p *Profile) map[string][]Key {
	if p.QEMUUser == "" {
		return nil
	}
	return map[string][]Key{qemuConf: {
		{Name: "user", Value: quoteConf(p.QEMUUser)},
		{Name: "group", Value: quoteConf(p.QEMUGroup)},
	}}
}

// qemuUserRisk says why the deployer does not go on with the user or the group that the operator
// gave QEMU, "" for a conflict of any other key.
func (e *ConflictError) qemuUserRisk() string {
	if e.File != qemuConf || e.Key != "user" && e.Key != "group" {
		return ""
	}
	v := strings.TrimPrefix(unquote(e.Value), "+")
	if v != "root" && v != "0" {
		return "an account that is not the one of the QEMU package can lack the rights to /dev/kvm and to the keys of a live migration"
	}
	if e.Key == "user" {
		return "a guest that breaks out of its VM is then root on this node"
	}
	return "a guest that breaks out of its VM then has the rights of the group root on this node"
}

// SplitQEMUUser returns the lines of the record that give QEMU its user, and the record
// without them, which is the migration setup. The two go at different times: the user stays
// as long as the deployer sets the daemon up.
func (r *Record) SplitQEMUUser() (migration *Record, user []RecordedKey) {
	rest := *r
	rest.Keys = nil
	for _, k := range r.Keys {
		if k.File == qemuConf && (k.Key == "user" || k.Key == "group") {
			user = append(user, k)
		} else {
			rest.Keys = append(rest.Keys, k)
		}
	}
	return &rest, user
}

// SetupName says for a text what a removal of the record takes away.
func (r *Record) SetupName() string {
	const migration, qemuUser = "migration setup", "user of QEMU"
	rest, user := r.SplitQEMUUser()
	switch {
	case r.Empty():
		return "setup"
	case len(user) == 0:
		return migration
	case !rest.Removable():
		return qemuUser
	}
	return migration + " and the " + qemuUser
}

// MissingQEMUAccounts names the accounts of QEMUUserKeys that the node does not have.
// libvirtd does not start with a name in qemu.conf that it cannot look up, so an answer that
// is not clear is an error.
func MissingQEMUAccounts(conn connector.Connector, p *Profile) ([]string, error) {
	q := connector.ShellQuote
	cmd := "id -u " + q(p.QEMUUser) + " >/dev/null 2>&1 && echo user yes || echo user no; " +
		"grep -q " + q("^"+p.QEMUGroup+":") + " /etc/group && echo group yes || echo group no"
	out, err := connector.QueryStdout(conn, probe+"sh -c "+q(cmd))
	if err != nil {
		return nil, fmt.Errorf("the accounts of QEMU: %w", err)
	}
	var missing []string
	for _, a := range [][2]string{{"user", p.QEMUUser}, {"group", p.QEMUGroup}} {
		switch {
		case strings.Contains(out, a[0]+" yes"):
		case strings.Contains(out, a[0]+" no"):
			missing = append(missing, "the "+a[0]+" "+a[1])
		default:
			return nil, fmt.Errorf("the accounts of QEMU: no answer of the node for the %s %s", a[0], a[1])
		}
	}
	return missing, nil
}

// domainsAsRoot prints the domains whose QEMU process has the effective user root. libvirt
// has a file with the number of the process for each domain that runs. After a crash such a
// file can be left, so the name of the program counts too.
const domainsAsRoot = `for f in /run/libvirt/qemu/*.pid; do
  p=$(cat "$f" 2>/dev/null) && [ -n "$p" ] || continue
  case $(cat "/proc/$p/comm" 2>/dev/null) in qemu*) ;; *) continue ;; esac
  [ "$(awk '/^Uid:/ {print $3}' "/proc/$p/status" 2>/dev/null)" = 0 ] || continue
  f=${f##*/}; echo "${f%.pid}"
done`

// DomainsAsRoot are the domains that run as root, by the processes of the node. It does not
// ask libvirt, which a preview must not do. A question that fails names none.
func DomainsAsRoot(conn connector.Connector) []string {
	out, err := connector.QueryStdout(conn, probe+"sh -c "+connector.ShellQuote(domainsAsRoot))
	if err != nil {
		return nil
	}
	var names []string
	for line := range strings.Lines(out) {
		if n := strings.TrimSpace(line); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// KVMGroupWarning warns when the user of QEMUUserKeys cannot open /dev/kvm by the group of the
// device: libvirt starts QEMU with the groups of the user. The package puts the user into the
// group, but a person who made the account may not have. "" when KVMWarning has something to say
// about the device, when everybody can open it, and without a clear answer.
func KVMGroupWarning(conn connector.Connector, p *Profile) string {
	if p.QEMUUser == "" {
		return ""
	}
	out, err := connector.QueryStdout(conn, probe+"id -nG "+connector.ShellQuote(p.QEMUUser))
	groups := strings.Fields(out)
	if err != nil || len(groups) == 0 || slices.Contains(groups, "kvm") {
		return ""
	}
	if mode, group, ok := kvmDevice(conn); !ok || group != "kvm" || mode == "666" {
		return ""
	}
	return fmt.Sprintf("the user %s is not in the group kvm, so a VM that uses KVM does not start: "+
		"run 'addgroup %s kvm' on the node, then restart libvirtd", p.QEMUUser, p.QEMUUser)
}
