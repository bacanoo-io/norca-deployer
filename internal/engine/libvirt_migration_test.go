// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// migHost is a VM host for the migration steps: its interfaces answer
// `ip -o addr`, its checks answer done, a file write can be made to fail,
// and the writes are kept in order with the record at each.
type migHost struct {
	*connector.FakeConnector
	// addrs are the addresses (CIDR) per interface.
	addrs map[string][]string
	// done answers the checks of the steps: the state is as wanted.
	done bool
	// writes are the paths written, in order; records the record after
	// each write of it.
	writes  []string
	records []libvirt.Record
	// fail, when set, fails the write it returns true for (n counts the
	// writes from 0).
	fail func(dest string, n int) bool
	// groups are the owner groups of the files: root when written, then
	// what chgrp set.
	groups map[string]string
	// listening is what the port check prints; tlsActive answers
	// systemctl is-active of a TLS unit.
	listening string
	tlsActive bool
	// busy: a domain with a migration job runs (virsh answers so).
	busy bool
	// inactive are the sockets of the daemon that are not active (their
	// service runs); a guarded start (SocketsStartCommand) makes the ones
	// it names active.
	inactive []string
	// noAccount are the accounts of QEMU that the node lacks: user, group. With
	// "answer" the question for them gets none.
	noAccount []string
	// asRoot are the domains whose QEMU process runs as root.
	asRoot []string
}

// tlsStartRe is the start of a TLS socket; the fake makes it active.
var tlsStartRe = regexp.MustCompile(`systemctl start '[a-z]+-tls[.]socket'`)

// socketsStartRe is the socket start of SocketsStartCommand.
var socketsStartRe = regexp.MustCompile(`^i=0; until systemctl stop [^&]+ && systemctl start ((?:'[^']+' ?)+);`)

var (
	chgrpRe  = regexp.MustCompile(`chgrp '([^']+)' '([^']+)'`)
	quotedRe = regexp.MustCompile(`'([^']+)'`)
)

func newMigHost(addrs map[string][]string) *migHost {
	h := &migHost{FakeConnector: connector.NewFakeConnector(), addrs: addrs, groups: map[string]string{}}
	h.Handler = func(cmd string) (string, error, bool) {
		for _, m := range chgrpRe.FindAllStringSubmatch(cmd, -1) {
			if !strings.HasPrefix(cmd, "# check:") {
				h.groups[m[2]] = m[1]
			}
		}
		if !strings.HasPrefix(cmd, "# check:") && tlsStartRe.MatchString(cmd) {
			h.tlsActive = true
		}
		if m := socketsStartRe.FindStringSubmatch(cmd); m != nil {
			for _, q := range quotedRe.FindAllStringSubmatch(m[1], -1) {
				h.inactive = slices.DeleteFunc(h.inactive, func(s string) bool { return s == q[1] })
			}
		}
		switch {
		case strings.Contains(cmd, "/etc/group"):
			if slices.Contains(h.noAccount, "answer") {
				return "", nil, true
			}
			var b strings.Builder
			for _, a := range []string{"user", "group"} {
				b.WriteString(a + map[bool]string{false: " yes\n", true: " no\n"}[slices.Contains(h.noAccount, a)])
			}
			return b.String(), nil, true
		case strings.Contains(cmd, "/run/libvirt/qemu/*.pid"):
			return strings.Join(h.asRoot, "\n"), nil, true
		case strings.HasPrefix(cmd, "for s in "):
			var b strings.Builder
			for _, s := range h.inactive {
				b.WriteString(s + "\n")
			}
			return b.String(), nil, true
		case h.busy && strings.HasPrefix(cmd, "timeout 20 virsh -c qemu:///system list "):
			return "vm1\n", nil, true
		case h.busy && strings.HasPrefix(cmd, "timeout 20 virsh -c qemu:///system domjobinfo "):
			return "Job type:         Unbounded\n", nil, true
		case strings.HasPrefix(cmd, "stat -c '%n %G %a' "):
			var b strings.Builder
			for _, m := range quotedRe.FindAllStringSubmatch(strings.TrimPrefix(cmd, "stat -c '%n %G %a' "), -1) {
				if _, ok := h.Files[m[1]]; ok {
					fmt.Fprintf(&b, "%s %s %o\n", m[1], h.groups[m[1]], h.Modes[m[1]].Perm())
				}
			}
			return b.String(), nil, true
		case strings.HasPrefix(cmd, "if command -v ss "):
			return h.listening, nil, true
		case strings.HasPrefix(cmd, "systemctl is-active --quiet "):
			if h.tlsActive {
				return "active\n", nil, true
			}
			return "", nil, true
		case strings.HasPrefix(cmd, "# check:"):
			if h.done {
				return "norca-step yes\n", nil, true
			}
			return "norca-step no\n", nil, true
		case strings.HasPrefix(cmd, "# when:"):
			return "norca-step no\n", nil, true
		case strings.HasPrefix(cmd, "ip -4 -o addr show"):
			return h.ipOutput(cmd), nil, true
		case strings.HasPrefix(cmd, "# find: "):
			// step.FindCommand: the quoted paths that exist.
			var b strings.Builder
			for _, m := range quotedRe.FindAllStringSubmatch(cmd, -1) {
				if _, ok := h.Files[m[1]]; ok {
					b.WriteString("norca-found " + m[1] + "\n")
				}
			}
			return b.String(), nil, true
		case strings.HasPrefix(cmd, "# remove: "):
			// step.RemoveCommand: the quoted paths that exist go.
			var b strings.Builder
			for _, m := range quotedRe.FindAllStringSubmatch(cmd, -1) {
				if _, ok := h.Files[m[1]]; ok {
					delete(h.Files, m[1])
					b.WriteString("norca-removed " + m[1] + "\n")
				}
			}
			return b.String(), nil, true
		case strings.HasPrefix(cmd, "rm -f "):
			delete(h.Files, strings.Trim(strings.TrimPrefix(cmd, "rm -f "), "'"))
			return "", nil, true
		}
		return "", nil, false
	}
	return h
}

var ipDevRe = regexp.MustCompile(` dev '([^']+)'`)

// ipOutput is what `ip -4 -o addr show [dev <if>]` prints.
func (h *migHost) ipOutput(cmd string) string {
	var b strings.Builder
	only := ""
	if m := ipDevRe.FindStringSubmatch(cmd); m != nil {
		only = m[1]
	}
	for _, dev := range slices.Sorted(maps.Keys(h.addrs)) {
		if only != "" && dev != only {
			continue
		}
		for _, a := range h.addrs[dev] {
			fmt.Fprintf(&b, "3: %s    inet %s brd 10.255.255.255 scope global %s\\       valid_lft forever preferred_lft forever\n", dev, a, dev)
		}
	}
	return b.String()
}

func (h *migHost) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	if h.fail != nil && h.fail(dest, len(h.writes)) {
		return errors.New("ssh: connection reset")
	}
	if err := h.FakeConnector.CopyFile(src, dest, mode); err != nil {
		return err
	}
	h.groups[dest] = "root"
	h.writes = append(h.writes, dest)
	var rec libvirt.Record
	if dest == libvirt.RecordPath {
		if err := json.Unmarshal(h.Files[dest], &rec); err != nil {
			return err
		}
	}
	h.records = append(h.records, rec)
	return nil
}

// record is the record on the node.
func (h *migHost) record(t *testing.T) *libvirt.Record {
	t.Helper()
	rec, _, err := libvirt.ReadRecord(h)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

const migrationPlanInterfaces = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
libvirt:
  migration: {enabled: true, interface: ens5}
inventory:
  masters:
    - host: 10.0.0.1
  clients:
    - host: 10.0.0.11
      hostname: vm-01
      libvirt: {migration_address: 10.30.0.11}
    - host: 10.0.0.12
      hostname: vm-02
      libvirt: {migration_interface: ens6}
    - host: 10.0.0.13
      hostname: vm-03
`

const migrationPlanStatic = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
libvirt:
  migration: {enabled: true}
inventory:
  masters:
    - host: 10.0.0.1
  clients:
    - host: 10.0.0.11
      hostname: vm-01
    - host: 10.0.0.12
      hostname: vm-02
      cluster_address: 10.1.0.12
    - host: 10.0.0.13
`

// migTargets are the targets of a plan, Debian 12, each on a migHost with
// the addresses given per host.
func migTargets(plan *config.DeploymentPlan, addrs map[string]map[string][]string) []*target {
	var ts []*target
	add := func(nodes []config.NodeConfig, master bool) {
		for i := range nodes {
			n := &nodes[i]
			ts = append(ts, &target{node: n, isMaster: master, facts: libvirtFacts("debian", "12", "amd64"),
				conn: newMigHost(addrs[n.Host]), paths: storage.ResolveNodePaths(n, plan)})
		}
	}
	add(plan.Inventory.Masters, true)
	add(plan.Inventory.Clients, false)
	return ts
}

func TestResolveMigrationAddressesPrecedence(t *testing.T) {
	addrs := map[string]map[string][]string{
		"10.0.0.11": {"ens5": {"10.30.0.111/24"}, "ens7": {"10.30.0.11/24"}},
		"10.0.0.12": {"ens5": {"10.30.0.12/24"}, "ens6": {"10.31.0.12/24", "10.31.0.99/24"}},
		"10.0.0.13": {"ens5": {"10.30.0.13/24"}},
	}
	plan := loadPlan(t, migrationPlanInterfaces)
	r := storeRunner(plan, nil)
	if err := r.resolveMigrationAddresses(migTargets(plan, addrs)); err != nil {
		t.Fatal(err)
	}
	// node migration_address > node migration_interface > block interface.
	want := map[string]string{"vm-01": "10.30.0.11", "vm-02": "10.31.0.12", "vm-03": "10.30.0.13"}
	if !maps.Equal(r.libvirtAddrs, want) {
		t.Fatalf("addresses %v, want %v", r.libvirtAddrs, want)
	}

	// Without an interface: the cluster address, else the host.
	plan = loadPlan(t, migrationPlanStatic)
	r = storeRunner(plan, nil)
	if err := r.resolveMigrationAddresses(migTargets(plan, nil)); err != nil {
		t.Fatal(err)
	}
	want = map[string]string{"vm-01": "10.0.0.11", "vm-02": "10.1.0.12", "10.0.0.13": "10.0.0.13"}
	if !maps.Equal(r.libvirtAddrs, want) {
		t.Fatalf("addresses %v, want %v", r.libvirtAddrs, want)
	}

	// A migration_address the node does not have.
	plan = loadPlan(t, migrationPlanInterfaces)
	r = storeRunner(plan, nil)
	addrs["10.0.0.11"] = map[string][]string{"ens5": {"10.30.0.111/24"}}
	err := r.resolveMigrationAddresses(migTargets(plan, addrs))
	if err == nil || !strings.Contains(err.Error(), "node [10.0.0.11]: libvirt migration_address 10.30.0.11 is not an address of the node (nothing was changed)") {
		t.Fatalf("error %v", err)
	}
	// The first address of an interface that is the one of a machine.
	addrs["10.0.0.11"] = map[string][]string{"ens7": {"10.30.0.11/24"}}
	addrs["10.0.0.12"]["ens6"] = []string{"0.0.0.0/8", "127.0.0.5/8", "224.0.0.1/4", "10.31.0.12/24"}
	if err := r.resolveMigrationAddresses(migTargets(plan, addrs)); err != nil || r.libvirtAddrs["vm-02"] != "10.31.0.12" {
		t.Errorf("address %s, error %v", r.libvirtAddrs["vm-02"], err)
	}
	addrs["10.0.0.12"]["ens6"] = []string{"0.0.0.0/8"}
	err = r.resolveMigrationAddresses(migTargets(plan, addrs))
	if err == nil || !strings.Contains(err.Error(), "node [10.0.0.12]: libvirt migration interface ens6 has no IPv4 address (nothing was changed)") {
		t.Errorf("error %v", err)
	}
	// Two VM hosts with a cable between them can have such addresses.
	addrs["10.0.0.12"]["ens6"] = []string{"169.254.7.7/16"}
	if err := r.resolveMigrationAddresses(migTargets(plan, addrs)); err != nil || r.libvirtAddrs["vm-02"] != "169.254.7.7" {
		t.Errorf("address %s, error %v", r.libvirtAddrs["vm-02"], err)
	}
	// An interface without an IPv4 address.
	addrs["10.0.0.11"] = map[string][]string{"ens7": {"10.30.0.11/24"}}
	delete(addrs["10.0.0.12"], "ens6")
	err = r.resolveMigrationAddresses(migTargets(plan, addrs))
	if err == nil || !strings.Contains(err.Error(), "node [10.0.0.12]: libvirt migration interface ens6 has no IPv4 address (nothing was changed)") {
		t.Fatalf("error %v", err)
	}
	// Migration off: nothing is resolved.
	plan.Libvirt.Migration.Enabled = false
	r = storeRunner(plan, nil)
	if err := r.resolveMigrationAddresses(migTargets(plan, addrs)); err != nil || len(r.libvirtAddrs) != 0 {
		t.Fatalf("migration off: %v %v", r.libvirtAddrs, err)
	}
}

// A host given by name has no address to migrate on unless the plan says
// one.
func TestResolveMigrationAddressHostName(t *testing.T) {
	// A plan may give a host by name when the agent's address comes from
	// network.interface_prefix or bind_address.
	plan := loadPlan(t, migrationPlanStatic)
	plan.Inventory.Clients[2].Host = "vm-03.example"
	r := storeRunner(plan, nil)
	err := r.resolveMigrationAddresses(migTargets(plan, nil))
	if err == nil || !strings.Contains(err.Error(), "node [vm-03.example]: libvirt migration needs an IP address") {
		t.Fatalf("error %v", err)
	}
}

func TestLibvirtFirewallExtras(t *testing.T) {
	plan := loadPlan(t, migrationPlanStatic)
	r := storeRunner(plan, nil)
	ts := migTargets(plan, nil)
	if err := r.resolveMigrationAddresses(ts); err != nil {
		t.Fatal(err)
	}
	peers := []string{"10.0.0.11/32", "10.0.0.13/32"}
	want := []firewall.Extra{
		{Port: "16514", Proto: "tcp", Sources: peers},
		{Port: "49152:49215", Proto: "tcp", Sources: peers},
	}
	if got := r.libvirtFirewallExtras(ts[2]); !slices.EqualFunc(got, want, extraEqual) {
		t.Fatalf("second VM host: %v", got)
	}
	if got := r.libvirtFirewallExtras(ts[0]); got != nil {
		t.Fatalf("the master (not selected): %v", got)
	}
	plan.Libvirt.Migration.CIDRs = []string{"10.30.0.0/24"}
	plan.Libvirt.Migration.PortMin, plan.Libvirt.Migration.PortMax = 50000, 50063
	want = []firewall.Extra{
		{Port: "16514", Proto: "tcp", Sources: []string{"10.30.0.0/24"}},
		{Port: "50000:50063", Proto: "tcp", Sources: []string{"10.30.0.0/24"}},
	}
	if got := r.libvirtFirewallExtras(ts[2]); !slices.EqualFunc(got, want, extraEqual) {
		t.Fatalf("with cidrs: %v", got)
	}
	// A single VM host without cidrs opens nothing: empty sources would
	// mean any.
	plan.Libvirt.Migration.CIDRs = nil
	plan.Libvirt.Hosts = []string{"vm-01"}
	r = storeRunner(plan, nil)
	if err := r.resolveMigrationAddresses(ts); err != nil {
		t.Fatal(err)
	}
	if got := r.libvirtFirewallExtras(ts[1]); got != nil {
		t.Fatalf("a single VM host: %v", got)
	}
	plan.Libvirt.Hosts = nil
	plan.Libvirt.Migration.Enabled = false
	if got := r.libvirtFirewallExtras(ts[2]); got != nil {
		t.Fatalf("migration off: %v", got)
	}
}

func extraEqual(a, b firewall.Extra) bool {
	return a.Port == b.Port && a.Proto == b.Proto && slices.Equal(a.Sources, b.Sources)
}

// Review Focus 2: a VM host whose migration address changed gets a new
// certificate, and its peers' firewall sources follow in the same apply.
func TestMigrationAddressChangeReissuesAndUpdatesPeers(t *testing.T) {
	plan := loadPlan(t, migrationPlanStatic)
	r := libvirtRunner(t, plan, nil)
	ts := migTargets(plan, nil)
	if err := r.resolveMigrationAddresses(ts); err != nil {
		t.Fatal(err)
	}
	vm2 := ts[2]
	old := r.libvirtAddrs["vm-02"]
	if old != "10.1.0.12" {
		t.Fatalf("old address %s", old)
	}
	// The first apply: the step writes the certificate and the keys.
	h := vm2.conn.(*migHost)
	p, err := libvirt.ProfileFor(vm2.facts)
	if err != nil {
		t.Fatal(err)
	}
	shippedConf(h, p)
	captureStdout(t, func() {
		if err := r.libvirtStep(vm2); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(string(h.Files["/etc/libvirt/qemu.conf"]), `migration_address = "10.1.0.12"`) {
		t.Fatalf("qemu.conf:\n%s", h.Files["/etc/libvirt/qemu.conf"])
	}

	// The override is edited: vm-02 migrates on 10.30.0.22 now.
	plan.Inventory.Clients[1].Libvirt = &config.NodeLibvirt{MigrationAddress: "10.30.0.22"}
	h.addrs = map[string][]string{"ens5": {"10.1.0.12/16"}, "ens6": {"10.30.0.22/24"}}
	r2 := libvirtRunner(t, plan, nil)
	if err := r2.resolveMigrationAddresses(ts); err != nil {
		t.Fatal(err)
	}
	cert, key, reissued, err := r2.libvirtHostCert(vm2, r2.libvirtAddrs["vm-02"])
	if err != nil || !reissued || key == nil {
		t.Fatalf("reissued=%t key=%d err=%v", reissued, len(key), err)
	}
	if ips := parseCertPEM(t, cert).IPAddresses; !slices.ContainsFunc(ips, func(ip net.IP) bool { return ip.String() == "10.30.0.22" }) {
		t.Fatalf("SANs %v lack the new address", ips)
	}
	for _, peer := range []*target{ts[1], ts[3]} {
		for _, e := range r2.libvirtFirewallExtras(peer) {
			if !slices.Contains(e.Sources, "10.30.0.22/32") || slices.Contains(e.Sources, old+"/32") {
				t.Errorf("peer %s: %v", peer.node.Host, e)
			}
		}
	}
	// The step of the same apply writes the new certificate and replaces
	// its own earlier line in qemu.conf.
	h.writes = nil
	captureStdout(t, func() {
		if err := r2.libvirtStep(vm2); err != nil {
			t.Fatal(err)
		}
	})
	conf := string(h.Files["/etc/libvirt/qemu.conf"])
	if !strings.Contains(conf, `migration_address = "10.30.0.22"`) || strings.Contains(conf, old) {
		t.Fatalf("qemu.conf:\n%s", conf)
	}
	if !slices.Contains(h.writes, "/etc/pki/libvirt/servercert.pem") {
		t.Errorf("the new certificate was not written: %v", h.writes)
	}
	if ips := parseCertPEM(t, h.Files["/etc/pki/libvirt/servercert.pem"]).IPAddresses; !slices.ContainsFunc(ips, func(ip net.IP) bool { return ip.String() == "10.30.0.22" }) {
		t.Errorf("the certificate on the node lacks the new address: %v", ips)
	}
	// One entry for the line, still an appended one: removal deletes it.
	var entries []libvirt.RecordedKey
	for _, k := range h.record(t).Keys {
		if k.Key == "migration_address" {
			entries = append(entries, k)
		}
	}
	if len(entries) != 1 || entries[0].HadActive || entries[0].Written != `migration_address = "10.30.0.22"` {
		t.Errorf("record entries %+v", entries)
	}
}

// shippedConf are the configuration files as the packages ship them: the
// managed keys commented out.
func shippedConf(h *migHost, p *libvirt.Profile) {
	h.Files["/etc/libvirt/qemu.conf"] = []byte("# qemu.conf\n#migration_address = \"0.0.0.0\"\n#migrate_tls_force = 0\n#migration_port_min = 49152\n")
	h.Files[p.ServerConf] = []byte("# server\n#listen_tls = 0\n#listen_tcp = 1\n#tls_allowed_dn_list = [\"DN1\", \"DN2\"]\n")
	if p.OpenRC {
		h.Files[libvirt.ConfDLibvirtd] = []byte("#LIBVIRTD_OPTS=\"--listen\"\nrc_need=\"virtlogd\"\n")
	}
}

// migStepTarget is a Debian 12 VM host of migrationPlanStatic, resolved,
// with the shipped configuration files.
func migStepTarget(t *testing.T, facts *host.Facts) (*Runner, *target, *migHost) {
	t.Helper()
	plan := loadPlan(t, migrationPlanStatic)
	r := libvirtRunner(t, plan, nil)
	ts := migTargets(plan, nil)
	tg := ts[1]
	tg.facts = facts
	if err := r.resolveMigrationAddresses(ts); err != nil {
		t.Fatal(err)
	}
	p, err := libvirt.ProfileFor(facts)
	if err != nil {
		t.Fatal(err)
	}
	h := tg.conn.(*migHost)
	shippedConf(h, p)
	return r, tg, h
}

// The migration part of the libvirt step: the TLS files, the keys, the
// listener and one restart; a second apply changes nothing.
func TestLibvirtMigrationStep(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	out := captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if tg.changed {
		t.Fatal("the libvirt step asks for the agent's restart")
	}
	for _, p := range slices.Concat(libvirtHostCertCopies, libvirtHostKeyCopies, []string{libvirtHostCAPath, "/etc/pki/qemu/ca-cert.pem"}) {
		if _, ok := h.Files[p]; !ok {
			t.Errorf("%s not written", p)
		}
	}
	qemu := string(h.Files["/etc/libvirt/qemu.conf"])
	for _, line := range []string{`migrate_tls_x509_cert_dir = "/etc/pki/qemu"`, "migrate_tls_force = 1", `migration_address = "10.0.0.11"`,
		`migration_host = "10.0.0.11"`, "migration_port_min = 49152", "migration_port_max = 49215"} {
		if !strings.Contains(qemu, line) {
			t.Errorf("qemu.conf lacks %q:\n%s", line, qemu)
		}
	}
	server := string(h.Files["/etc/libvirt/libvirtd.conf"])
	if !strings.Contains(server, `tls_allowed_dn_list = ["O=prod,OU=libvirt-eu,CN=*"]`+"\n") || strings.Contains(server, "\nlisten_tls") {
		t.Errorf("libvirtd.conf:\n%s", server)
	}
	cmds := strings.Join(h.Commands, "\n")
	if !strings.Contains(cmds, "systemctl enable 'libvirtd-tls.socket'") || strings.Contains(cmds, "--now 'libvirtd-tls.socket'") ||
		strings.Contains(cmds, "tcp.socket") {
		t.Errorf("listener: %s", cmds)
	}
	// The TLS socket starts while libvirtd is stopped, then the restart
	// starts libvirtd with it.
	stop := strings.Index(cmds, "systemctl stop 'libvirtd.service'")
	start := strings.Index(cmds, "systemctl start 'libvirtd-tls.socket'")
	restart := strings.Index(cmds, "systemctl restart 'libvirtd.service'")
	if stop < 0 || start < stop || restart < start || !h.tlsActive {
		t.Errorf("order stop %d, start %d, restart %d, active %t:\n%s", stop, start, restart, h.tlsActive, cmds)
	}
	if n := len(h.CommandsWithPrefix("systemctl restart ")); n != 1 || !strings.Contains(out, "restarted") {
		t.Errorf("%d restarts, output %q", n, out)
	}
	// The reason names what the restart does, not a failure.
	if !strings.Contains(out, "start libvirtd-tls.socket)") || strings.Contains(out, "not started") {
		t.Errorf("restart reason: %q", out)
	}
	rec := h.record(t)
	if !rec.TLS || !slices.Contains(rec.Units, "libvirtd-tls.socket") || len(rec.Files) != 10 || len(rec.Keys) != 8 {
		t.Errorf("record %+v", rec)
	}
	if _, ok := h.Files[libvirt.RestartMarker]; ok {
		t.Error("the restart marker stays")
	}

	// The second apply: nothing written, no restart, the record kept.
	h.writes, h.Commands, h.done = nil, nil, true
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if len(h.writes) != 0 || len(h.CommandsWithPrefix("systemctl restart ")) != 0 {
		t.Fatalf("second apply: writes %v, commands %v", h.writes, h.Commands)
	}
	if again := h.record(t); !slices.Equal(again.Files, rec.Files) || !slices.Equal(again.Keys, rec.Keys) {
		t.Fatalf("the record changed: %+v", again)
	}
}

// The default network is reported when the step sets the daemon up, not on
// every apply, and the check reads its definition: asking virsh would
// start the daemon through its socket on every apply.
func TestLibvirtDefaultNetworkReportedOnce(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	h.Files[libvirt.DefaultNetworkFile] = []byte("<network><name>default</name></network>\n")
	apply := func() string {
		return captureStdout(t, func() {
			if err := r.libvirtStep(tg); err != nil {
				t.Fatal(err)
			}
		})
	}
	if out := apply(); !strings.Contains(out, libvirt.DefaultNetworkMessage) {
		t.Fatalf("first apply: no note in %q", out)
	}
	h.writes, h.Commands, h.done = nil, nil, true
	if out := apply(); strings.Contains(out, libvirt.DefaultNetworkMessage) {
		t.Fatalf("second apply: the note again in %q", out)
	}
	if n := len(h.CommandsWithPrefix("timeout 30 virsh")); n != 0 {
		t.Fatalf("virsh asked %d times: %v", n, h.Commands)
	}
}

// On Alpine the listener is libvirtd's own: the --listen token and
// listen_tls; no unit is enabled.
func TestLibvirtMigrationStepOpenRC(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("alpine", "3.22", "amd64"))
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if opts := string(h.Files[libvirt.ConfDLibvirtd]); !strings.Contains(opts, `LIBVIRTD_OPTS="--listen"`) || !strings.Contains(opts, `rc_need="virtlogd"`) {
		t.Errorf("conf.d:\n%s", opts)
	}
	server := string(h.Files["/etc/libvirt/libvirtd.conf"])
	if !strings.Contains(server, "listen_tls = 1") || !strings.Contains(server, "listen_tcp = 0") {
		t.Errorf("libvirtd.conf:\n%s", server)
	}
	if cmds := strings.Join(h.Commands, "\n"); strings.Contains(cmds, "systemctl") || !strings.Contains(cmds, "rc-service 'libvirtd' restart") {
		t.Errorf("commands:\n%s", cmds)
	}
	if rec := h.record(t); len(rec.Tokens) != 1 || rec.Tokens[0].Token != "--listen" || len(rec.Units) != 0 {
		t.Errorf("record %+v", rec)
	}
	// A second apply keeps the token.
	h.writes, h.done = nil, true
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if len(h.writes) != 0 || len(h.record(t).Tokens) != 1 {
		t.Fatalf("second apply: %v %+v", h.writes, h.record(t))
	}
}

// A configuration file the daemon package did not install is not made by
// the deployer.
func TestLibvirtMigrationStepMissingConf(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	delete(h.Files, "/etc/libvirt/qemu.conf")
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err == nil || !strings.Contains(err.Error(), "/etc/libvirt/qemu.conf") {
			t.Fatalf("error %v", err)
		}
	})
	if _, ok := h.Files["/etc/libvirt/qemu.conf"]; ok {
		t.Fatal("qemu.conf was made")
	}
}

// Review Focus 4: the record names every TLS file and every edited key
// before it is written, and an apply cut off after the first file leaves a
// record that names exactly that file.
func TestRecordWrittenBeforeEachChange(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	names := func(rec libvirt.Record, p string) bool {
		return slices.Contains(rec.Files, p) ||
			slices.ContainsFunc(rec.Keys, func(k libvirt.RecordedKey) bool { return k.File == p }) ||
			slices.ContainsFunc(rec.Tokens, func(k libvirt.RecordedToken) bool { return k.File == p })
	}
	var last *libvirt.Record
	changes := 0
	for i, p := range h.writes {
		switch p {
		case libvirt.RecordPath:
			last = &h.records[i]
		case libvirt.RestartMarker:
		default:
			changes++
			if last == nil || !names(*last, p) {
				t.Errorf("%s written before a record names it (record %+v)", p, last)
			}
		}
	}
	if changes != 12 { // 10 TLS files, libvirtd.conf, qemu.conf
		t.Fatalf("%d changes: %v", changes, h.writes)
	}

	// Cut off after the first file: the record update that would name the
	// second one fails.
	r, tg, h = migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	first := ""
	h.fail = func(dest string, _ int) bool {
		if first == "" && dest != libvirt.RecordPath && dest != libvirt.RestartMarker {
			first = dest
			return false
		}
		return first != "" && dest == libvirt.RecordPath
	}
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err == nil {
			t.Fatal("no error")
		}
	})
	if rec := h.record(t); !slices.Equal(rec.Files, []string{first}) || len(rec.Keys) != 0 || len(rec.Units) != 0 {
		t.Fatalf("record %+v, the file written %s", rec, first)
	}
	if len(h.CommandsWithPrefix("systemctl restart ")) != 0 {
		t.Fatal("restarted after a failure")
	}

	// Cut off while the second file is written: the record names the
	// first and the one in progress, which is not on the node.
	r, tg, h = migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	var files []string
	h.fail = func(dest string, _ int) bool {
		if dest == libvirt.RecordPath || dest == libvirt.RestartMarker {
			return false
		}
		files = append(files, dest)
		return len(files) == 2
	}
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err == nil {
			t.Fatal("no error")
		}
	})
	if rec := h.record(t); !slices.Equal(rec.Files, files) {
		t.Fatalf("record %+v, files %v", rec, files)
	}
	if _, ok := h.Files[files[1]]; ok {
		t.Fatalf("%s is on the node", files[1])
	}
}

// A file that holds the deployer's content already is adopted: the record
// names it although the apply did not write it.
func TestTLSFileAdopted(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	h.Files[libvirtHostCAPath] = r.libvirtCA.CertPEM
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	// Adopted, not in Files: it may be the operator's, and removal never
	// deletes an adopted path.
	rec := h.record(t)
	if slices.Contains(rec.Files, libvirtHostCAPath) || len(rec.Files) != 9 || !slices.Equal(rec.Adopted, []string{libvirtHostCAPath}) {
		t.Fatalf("record files %v, adopted %v", rec.Files, rec.Adopted)
	}
	if slices.Contains(h.writes, libvirtHostCAPath) {
		t.Fatal("the CA file was written again")
	}
	// A second apply keeps it adopted.
	h.writes, h.done = nil, true
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if again := h.record(t); !slices.Equal(again.Adopted, rec.Adopted) || !slices.Equal(again.Files, rec.Files) || len(h.writes) != 0 {
		t.Fatalf("second apply: %+v, writes %v", again, h.writes)
	}
}

// The conflict check of the preflight wants what the step writes:
// migration_address and the DN list too.
func TestLibvirtWantedKeysAreMigrationKeys(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	h.Files["/etc/libvirt/qemu.conf"] = []byte(`migration_address = "10.9.9.9"` + "\n")
	errs := r.checkLibvirtFacts(tg)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "migration_address") {
		t.Fatalf("errors %v", errs)
	}
	h.Files["/etc/libvirt/qemu.conf"] = []byte(`migration_address = "10.0.0.11"` + "\n")
	h.Files["/etc/libvirt/libvirtd.conf"] = []byte(`tls_allowed_dn_list = ["CN=other"]` + "\n")
	errs = r.checkLibvirtFacts(tg)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "tls_allowed_dn_list") {
		t.Fatalf("errors %v", errs)
	}
}

func TestSELinuxLabelsIncludeLibvirt(t *testing.T) {
	plan := loadPlan(t, migrationPlanStatic)
	r := storeRunner(plan, nil)
	tg := migTargets(plan, nil)[1]
	tg.facts = libvirtFacts("rocky", "9.6", "amd64")
	tg.facts.SELinux = host.SELinuxEnforcing
	tg.wrote = true
	h := tg.conn.(*migHost)
	if err := r.restoreSELinuxLabels(tg); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(h.Commands, "\n")
	for _, p := range []string{"/etc/pki/CA/cacert.pem", "/etc/pki/libvirt", "/etc/pki/qemu", "/etc/libvirt/qemu.conf", "/etc/libvirt/virtproxyd.conf"} {
		if !strings.Contains(cmds, "'"+p+"'") {
			t.Errorf("%s is not restored:\n%s", p, cmds)
		}
	}
	// Migration off: not listed.
	plan.Libvirt.Migration.Enabled = false
	h.Commands = nil
	if err := r.restoreSELinuxLabels(tg); err != nil {
		t.Fatal(err)
	}
	if cmds := strings.Join(h.Commands, "\n"); strings.Contains(cmds, "/etc/pki/qemu") {
		t.Errorf("migration off:\n%s", cmds)
	}
}

// pairOK reports whether every certificate copy and every key copy on the
// node are the same and the key belongs to the certificate.
func pairOK(h *migHost) error {
	cert, key := h.Files[libvirtServerCertPath], h.Files[libvirtServerKeyPath]
	for _, p := range libvirtHostCertCopies {
		if !bytes.Equal(h.Files[p], cert) {
			return fmt.Errorf("%s differs", p)
		}
	}
	for _, p := range libvirtHostKeyCopies {
		if !bytes.Equal(h.Files[p], key) {
			return fmt.Errorf("%s differs", p)
		}
	}
	_, err := tls.X509KeyPair(cert, key)
	return err
}

// I1: a reissue cut off between the certificate copies and the key copies
// leaves new certificates with the old keys; the next apply reissues and
// ends with a matching pair.
func TestInterruptedReissueRepaired(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	run := func() error {
		var err error
		captureStdout(t, func() { err = r.libvirtStep(tg) })
		return err
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	// The address changes: a reissue, cut off before the first key copy.
	r.libvirtAddrs["vm-01"] = "10.0.0.99"
	h.fail = func(dest string, _ int) bool { return dest == libvirtServerKeyPath }
	if err := run(); err == nil {
		t.Fatal("no error")
	}
	if pairOK(h) == nil {
		t.Fatal("the cut-off apply left a matching pair: the test does not cut where it should")
	}
	h.fail = nil
	if _, key, reissued, err := r.libvirtHostCert(tg, "10.0.0.99"); err != nil || !reissued || key == nil {
		t.Fatalf("not reissued: reissued=%t err=%v", reissued, err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := pairOK(h); err != nil {
		t.Fatalf("after the next apply: %v", err)
	}
	if ips := parseCertPEM(t, h.Files[libvirtServerCertPath]).IPAddresses; !slices.ContainsFunc(ips, func(ip net.IP) bool { return ip.String() == "10.0.0.99" }) {
		t.Fatalf("SANs %v", ips)
	}
	// And the apply after that keeps it.
	h.writes, h.done = nil, true
	if err := run(); err != nil || len(h.writes) != 0 {
		t.Fatalf("third apply: %v %v", err, h.writes)
	}
}

// An apply that is cut off after its last change, and before the restart, leaves the restart to
// the next one, which finds nothing to change any more.
func TestLibvirtMigration_CutOffBeforeRestart(t *testing.T) {
	keyPaths := libvirt.HostKeyPaths()
	for _, tt := range []struct {
		name   string
		last   string // the last file that the apply writes
		change func(r *Runner, h *migHost)
	}{
		{"the keys of the configuration", "/etc/libvirt/qemu.conf", func(r *Runner, _ *migHost) {
			r.plan.Libvirt.Migration.PortMin, r.plan.Libvirt.Migration.PortMax = 50000, 50010
		}},
		{"the certificate", keyPaths[len(keyPaths)-1], func(_ *Runner, h *migHost) {
			delete(h.Files, libvirtServerCertPath)
		}},
		{"the listener", libvirt.ConfDLibvirtd, func(_ *Runner, h *migHost) {
			h.Files[libvirt.ConfDLibvirtd] = []byte("LIBVIRTD_OPTS=\"\"\n")
		}},
	} {
		for _, system := range [][3]string{{"debian", "12", "systemctl restart "}, {"alpine", "3.22", alpineRestart}} {
			if system[0] == "debian" && tt.last == libvirt.ConfDLibvirtd {
				continue // systemd has a socket for it, and its state asks for the restart
			}
			t.Run(tt.name+" "+system[0], func(t *testing.T) {
				r, tg, h := migStepTarget(t, libvirtFacts(system[0], system[1], "amd64"))
				mustApplyLibvirt(t, r, tg)
				tt.change(r, h)
				h.Commands, h.done = nil, true
				wrote := false
				h.fail = func(dest string, _ int) bool {
					failed := wrote
					wrote = wrote || dest == tt.last
					return failed
				}
				if _, err := applyLibvirt(t, r, tg); err == nil || !wrote || countCommands(h, system[2]) != 0 {
					t.Fatalf("not cut off where it should: error %v, commands %q", err, h.Commands)
				}
				h.fail, h.writes, h.Commands = nil, nil, nil
				mustApplyLibvirt(t, r, tg)
				if n := countCommands(h, system[2]); n != 1 || slices.Contains(h.writes, tt.last) {
					t.Errorf("%d restarts, writes %q", n, h.writes)
				}
				h.writes, h.Commands = nil, nil
				mustApplyLibvirt(t, r, tg)
				if n := countCommands(h, system[2]); n != 0 || len(h.writes) != 0 {
					t.Errorf("one more apply: %d restarts, writes %q", n, h.writes)
				}
			})
		}
	}
}

// I1: a QEMU key whose group or mode was changed is reissued and written
// whole, which puts the group back.
func TestQEMUKeyGroupRepaired(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	run := func() {
		t.Helper()
		captureStdout(t, func() {
			if err := r.libvirtStep(tg); err != nil {
				t.Fatal(err)
			}
		})
	}
	run()
	const qemuKey = "/etc/pki/qemu/server-key.pem"
	if h.groups[qemuKey] != "libvirt-qemu" {
		t.Fatalf("group %q after the first apply", h.groups[qemuKey])
	}
	h.groups[qemuKey] = "root"
	if _, _, reissued, err := r.libvirtHostCert(tg, "10.0.0.11"); err != nil || !reissued {
		t.Fatalf("a key of group root: reissued=%t err=%v", reissued, err)
	}
	run()
	if h.groups[qemuKey] != "libvirt-qemu" || pairOK(h) != nil {
		t.Fatalf("group %q, pair %v", h.groups[qemuKey], pairOK(h))
	}
	h.Modes["/etc/pki/qemu/client-key.pem"] = 0o644
	if _, _, reissued, err := r.libvirtHostCert(tg, "10.0.0.11"); err != nil || !reissued {
		t.Fatalf("a key of mode 0644: reissued=%t err=%v", reissued, err)
	}
}

// I2: a VM host the apply does not reach keeps its allowance on its peers:
// the address the plan gives, else the one the peers' records keep.
func TestUnreachablePeerKeepsAllowance(t *testing.T) {
	plan := loadPlan(t, migrationPlanStatic)
	r := storeRunner(plan, nil)
	ts := migTargets(plan, nil)
	ts[3].err, ts[3].conn, ts[3].facts = errors.New("ssh: no route to host"), nil, nil
	staticOut := captureStdout(t, func() {
		if err := r.resolveMigrationAddresses(ts); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(staticOut, "[WARN] libvirt: 10.0.0.13 not reached; its plan address 10.0.0.13 is kept in the peers' migration rules") {
		t.Errorf("output %q", staticOut)
	}
	if got := r.libvirtFirewallExtras(ts[1]); len(got) != 2 || !slices.Contains(got[0].Sources, "10.0.0.13/32") {
		t.Fatalf("static address: %v", got)
	}

	// Only an interface tells vm-03's address: the peers' records keep it.
	addrs := map[string]map[string][]string{
		"10.0.0.11": {"ens5": {"10.30.0.11/24"}},
		"10.0.0.12": {"ens6": {"10.31.0.12/24"}},
	}
	plan = loadPlan(t, migrationPlanInterfaces)
	r = storeRunner(plan, nil)
	ts = migTargets(plan, addrs)
	ts[3].err, ts[3].conn, ts[3].facts = errors.New("ssh: no route to host"), nil, nil
	rec, _ := json.Marshal(libvirt.Record{TLS: true, Peers: map[string]string{"vm-02": "10.31.0.12", "vm-03": "10.30.0.13"}})
	ts[1].conn.(*migHost).Files[libvirt.RecordPath] = rec
	out := captureStdout(t, func() {
		if err := r.resolveMigrationAddresses(ts); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "[WARN] libvirt: 10.0.0.13 not reached; its migration rules on the peers are kept") {
		t.Errorf("output %q", out)
	}
	for _, peer := range []*target{ts[1], ts[2]} {
		if got := r.libvirtFirewallExtras(peer); len(got) != 2 || !slices.Contains(got[0].Sources, "10.30.0.13/32") || !slices.Contains(got[1].Sources, "10.30.0.13/32") {
			t.Errorf("peer %s: %v", peer.node.Host, got)
		}
	}
	// The step keeps the peers' addresses in the record of each VM host.
	r.libvirtCA = libvirtRunner(t, plan, nil).libvirtCA
	h := ts[2].conn.(*migHost)
	p, _ := libvirt.ProfileFor(ts[2].facts)
	shippedConf(h, p)
	captureStdout(t, func() {
		if err := r.libvirtStep(ts[2]); err != nil {
			t.Fatal(err)
		}
	})
	if peers := h.record(t).Peers; !maps.Equal(peers, map[string]string{"vm-01": "10.30.0.11", "vm-03": "10.30.0.13"}) {
		t.Errorf("record peers %v", peers)
	}

	// Without a record the address is not known: a warning, no rule.
	delete(ts[1].conn.(*migHost).Files, libvirt.RecordPath)
	delete(h.Files, libvirt.RecordPath)
	r = storeRunner(plan, nil)
	out = captureStdout(t, func() {
		if err := r.resolveMigrationAddresses(ts); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "10.0.0.13 not reached and its migration address is not known") {
		t.Errorf("output %q", out)
	}
	if got := r.libvirtFirewallExtras(ts[1]); len(got) != 2 || !slices.Equal(got[0].Sources, []string{"10.31.0.12/32"}) {
		t.Errorf("unknown address: %v", got)
	}
}

// I3: a TLS file that exists, is not in the record and holds something the
// deployer would not write refuses the node before any change; one with the
// deployer's content is adopted; a recorded one is the deployer's.
func TestTLSFilePreflight(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	const cert = "/etc/pki/libvirt/servercert.pem"
	h.Files[cert] = []byte("the operator's certificate\n")
	h.Files["/etc/pki/qemu/ca-cert.pem"] = []byte("the operator's CA\n")
	err := r.checkFacts([]*target{tg})
	for _, p := range []string{cert, "/etc/pki/qemu/ca-cert.pem"} {
		want := "node [10.0.0.11]: " + p + " exists and was not written by norca-deployer; move it away or remove it (nothing was changed)"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v lacks %q", err, want)
		}
	}
	// Recorded: the deployer's.
	rec, _ := json.Marshal(libvirt.Record{Files: []string{cert, "/etc/pki/qemu/ca-cert.pem"}})
	h.Files[libvirt.RecordPath] = rec
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("recorded: %v", errs)
	}
	delete(h.Files, libvirt.RecordPath)
	delete(h.Files, cert)
	h.Files["/etc/pki/qemu/ca-cert.pem"] = r.libvirtCA.CertPEM
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("the region CA: %v", errs)
	}

	// A complete certificate set of the deployer without the record (lost):
	// adopted, nothing written.
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	delete(h.Files, libvirt.RecordPath)
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("the deployer's set: %v", errs)
	}
	h.writes, h.done = nil, true
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	// The kept certificate and key copies go into Files (a leftover key is
	// a live credential: removal deletes them); the CA copies are adopted.
	if got := h.record(t); len(got.Files) != 8 || !slices.Equal(got.Adopted, libvirt.CACopyPaths()) {
		t.Fatalf("files %v, adopted %v", got.Files, got.Adopted)
	}
	for _, w := range h.writes {
		if w != libvirt.RecordPath {
			t.Errorf("%s written", w)
		}
	}
	// A key copy that is not the deployer's (another pair) is refused, and
	// only it.
	delete(h.Files, libvirt.RecordPath)
	good := h.Files["/etc/pki/qemu/client-key.pem"]
	h.Files["/etc/pki/qemu/client-key.pem"] = []byte("another key\n")
	if errs := r.checkLibvirtFacts(tg); len(errs) != 1 || !strings.Contains(errs[0].Error(), "/etc/pki/qemu/client-key.pem exists") {
		t.Fatalf("an inconsistent set: %v", errs)
	}
	h.Files["/etc/pki/qemu/client-key.pem"] = good

	// A set of this node by the region CA that needs a reissue (another
	// migration address) and whose record was lost is the deployer's: no
	// refusal, reissued and recorded.
	old, err := r.libvirtCA.IssueFor(libvirtIdentity(r.plan, tg.node, "10.0.0.77"), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range libvirtHostCertCopies {
		h.Files[p] = old.CertPEM
	}
	for _, p := range libvirtHostKeyCopies {
		h.Files[p] = old.KeyPEM
	}
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("an old set of this node: %v", errs)
	}
	h.writes = nil
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if got := h.record(t).Files; len(got) != 8 || !slices.Contains(h.writes, libvirtServerCertPath) || pairOK(h) != nil {
		t.Fatalf("reissue: files %v, writes %v, pair %v", got, h.writes, pairOK(h))
	}
	// The same CA for another node (another CN) is foreign.
	delete(h.Files, libvirt.RecordPath)
	otherNode := *tg.node
	otherNode.Hostname = "vm-99"
	foreign, err := r.libvirtCA.IssueFor(libvirtIdentity(r.plan, &otherNode, "10.0.0.11"), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range libvirtHostCertCopies {
		h.Files[p] = foreign.CertPEM
	}
	for _, p := range libvirtHostKeyCopies {
		h.Files[p] = foreign.KeyPEM
	}
	if errs := r.checkLibvirtFacts(tg); len(errs) != 8 {
		t.Fatalf("another node's set: %v", errs)
	}
}

// M1: the TLS port in use by another program refuses the node when the
// deployer would turn the listener on.
func TestTLSPortInUse(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	h.listening = "LISTEN 0      4096         0.0.0.0:16514      0.0.0.0:*\n"
	err := r.checkFacts([]*target{tg})
	if err == nil || !strings.Contains(err.Error(), "node [10.0.0.11]: port 16514 is in use by another program") {
		t.Fatalf("error %v", err)
	}
	// libvirt's own TLS socket, active already.
	h.tlsActive = true
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("own unit: %v", errs)
	}
	// The listener is the deployer's already: the port is not looked at.
	h.tlsActive = false
	rec, _ := json.Marshal(libvirt.Record{Units: []string{"libvirtd-tls.socket"}})
	h.Files[libvirt.RecordPath] = rec
	h.Commands = nil
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 || len(h.CommandsWithPrefix("if command -v ss ")) != 0 {
		t.Fatalf("recorded unit: %v %v", errs, h.Commands)
	}
	// On systemd only the TLS socket unit may hold the port: a libvirtd
	// listening by itself is named like any other program (and refused
	// earlier when its --listen is configured). Programs are named from
	// ss -p or netstat -p.
	delete(h.Files, libvirt.RecordPath)
	for listening, want := range map[string]string{
		`LISTEN 0 4096 0.0.0.0:16514 0.0.0.0:* users:(("libvirtd",pid=812,fd=13))` + "\n":                 "port 16514 is in use by another program (libvirtd)",
		"tcp        0      0 0.0.0.0:16514           0.0.0.0:*               LISTEN      812/libvirtd\n":  "port 16514 is in use by another program (libvirtd)",
		`LISTEN 0 511 0.0.0.0:16514 0.0.0.0:* users:(("nginx",pid=90,fd=6),("nginx",pid=91,fd=6))` + "\n": "port 16514 is in use by another program (nginx)",
		"tcp        0      0 0.0.0.0:16514           0.0.0.0:*               LISTEN      77/stunnel\n":    "port 16514 is in use by another program (stunnel)",
	} {
		h.listening = listening
		errs := r.checkLibvirtFacts(tg)
		switch {
		case want == "" && len(errs) != 0:
			t.Errorf("%q: %v", listening, errs)
		case want != "" && (len(errs) != 1 || errs[0].Error() != want):
			t.Errorf("%q: %v, want %q", listening, errs, want)
		}
	}
	// Nothing listens.
	h.listening = ""
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("free port: %v", errs)
	}

	// OpenRC: libvirtd with --listen already is libvirtd's own listener.
	r, tg, h = migStepTarget(t, libvirtFacts("alpine", "3.22", "amd64"))
	h.listening = "tcp        0      0 0.0.0.0:16514           0.0.0.0:*               LISTEN\n"
	if errs := r.checkLibvirtFacts(tg); len(errs) != 1 || !strings.Contains(errs[0].Error(), "port 16514 is in use") {
		t.Fatalf("openrc: %v", errs)
	}
	h.Files[libvirt.ConfDLibvirtd] = []byte(`LIBVIRTD_OPTS="--listen"` + "\n")
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("openrc with --listen: %v", errs)
	}
}

// M6: a restart deferred by an earlier apply is not done twice when this
// apply restarts anyway; without a new change it is done once.
func TestPendingRestartNotDoubled(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	h.Files[libvirt.RestartMarker] = []byte("deferred\n")
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if n := len(h.CommandsWithPrefix("systemctl restart ")); n != 1 {
		t.Fatalf("%d restarts", n)
	}
	h.Files[libvirt.RestartMarker] = []byte("deferred\n")
	h.Commands, h.done = nil, true
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	if n := len(h.CommandsWithPrefix("systemctl restart ")); n != 1 {
		t.Fatalf("pending only: %d restarts", n)
	}
	if _, ok := h.Files[libvirt.RestartMarker]; ok {
		t.Fatal("the marker stays")
	}
}

// A libvirtd that listens through --listen on a systemd node conflicts
// with the socket activation of libvirtd-tls.socket (libvirtd refuses
// both): the preflight refuses the node, naming where --listen is set.
func TestLibvirtdListenRefused(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	want := func(file string) string {
		return "node [10.0.0.11]: libvirtd runs with --listen (" + file + "); remove it so libvirtd-tls.socket can take over, then apply again (nothing was changed)"
	}
	h.Files["/etc/default/libvirtd"] = []byte("# LIBVIRTD_ARGS=\"--listen\"\nLIBVIRTD_ARGS=\"--timeout 120 --listen\"\n")
	err := r.checkFacts([]*target{tg})
	if err == nil || !strings.Contains(err.Error(), want("/etc/default/libvirtd")) {
		t.Fatalf("error %v", err)
	}
	// Commented out, or without the option: no refusal.
	h.Files["/etc/default/libvirtd"] = []byte("# LIBVIRTD_ARGS=\"--listen\"\nLIBVIRTD_ARGS=\"--timeout 120\"\n")
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("no --listen: %v", errs)
	}
	// In the unit's ExecStart (a drop-in).
	h.Responses["systemctl cat "] = "# /lib/systemd/system/libvirtd.service\n[Service]\nExecStart=/usr/sbin/libvirtd $LIBVIRTD_ARGS\n\n" +
		"# /etc/systemd/system/libvirtd.service.d/listen.conf\n[Service]\nExecStart=\nExecStart=/usr/sbin/libvirtd -l $LIBVIRTD_ARGS\n"
	if errs := r.checkLibvirtFacts(tg); len(errs) != 1 || errs[0].Error() != want("/etc/systemd/system/libvirtd.service.d/listen.conf") {
		t.Fatalf("ExecStart: %v", errs)
	}
	// The ExecStart in effect counts: a drop-in that resets it without
	// --listen.
	h.Responses["systemctl cat "] = "# /lib/systemd/system/libvirtd.service\n[Service]\nExecStart=/usr/sbin/libvirtd --listen\n\n" +
		"# /etc/systemd/system/libvirtd.service.d/nolisten.conf\n[Service]\nExecStart=\nExecStart=/usr/sbin/libvirtd $LIBVIRTD_ARGS\n"
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("reset ExecStart: %v", errs)
	}
	delete(h.Responses, "systemctl cat ")

	// The modular daemons have no --listen; OpenRC listens with it.
	for _, f := range []*host.Facts{libvirtFacts("rocky", "9.6", "amd64"), libvirtFacts("alpine", "3.22", "amd64")} {
		r, tg, h := migStepTarget(t, f)
		h.Files["/etc/sysconfig/libvirtd"] = []byte("LIBVIRTD_ARGS=\"--listen\"\n")
		h.Files["/etc/default/libvirtd"] = []byte("LIBVIRTD_ARGS=\"--listen\"\n")
		if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
			t.Errorf("%s: %v", f.OSID, errs)
		}
	}
	// A RHEL node that kept the monolithic libvirtd is checked.
	r, tg, h = migStepTarget(t, libvirtFacts("rocky", "9.6", "amd64"))
	h.Responses["systemctl is-enabled libvirtd.service"] = "enabled\n"
	h.Files["/etc/sysconfig/libvirtd"] = []byte("LIBVIRTD_ARGS='--listen'\n")
	if errs := r.checkLibvirtFacts(tg); len(errs) != 1 || errs[0].Error() != want("/etc/sysconfig/libvirtd") {
		t.Fatalf("monolithic rocky: %v", errs)
	}
}

// LIBVIRTD_ARGS counts as libvirtd's unit reads it: a comment after the
// value is not part of it, Environment= of a drop-in sets it, an
// EnvironmentFile= the unit names sets it and wins over Environment=, and
// it counts only when the ExecStart in effect passes it.
func TestLibvirtdListenEnvironmentForms(t *testing.T) {
	const (
		unit    = "# /lib/systemd/system/libvirtd.service\n[Service]\nEnvironmentFile=-/etc/default/libvirtd\nExecStart=/usr/sbin/libvirtd $LIBVIRTD_ARGS\n"
		envFile = "/etc/libvirt/libvirtd.env"
		dropIn  = "/etc/systemd/system/libvirtd.service.d/env.conf"
	)
	want := func(file string) string {
		return "node [10.0.0.11]: libvirtd runs with --listen (" + file + "); remove it so libvirtd-tls.socket can take over, then apply again (nothing was changed)"
	}
	for _, tc := range []struct {
		name  string
		unit  string
		files map[string]string
		want  string // the file the refusal names; "" for no refusal
	}{
		{
			name:  "a comment after the value",
			files: map[string]string{"/etc/default/libvirtd": "LIBVIRTD_ARGS=\"--listen\" # note\n"},
			want:  "/etc/default/libvirtd",
		},
		{
			name:  "--listen only in the comment",
			files: map[string]string{"/etc/default/libvirtd": "LIBVIRTD_ARGS=\"--timeout 120\" # not --listen\n"},
		},
		{
			name:  "unquoted with a comment",
			files: map[string]string{"/etc/default/libvirtd": "LIBVIRTD_ARGS=-l # listen\n"},
			want:  "/etc/default/libvirtd",
		},
		{
			name: "Environment= of a drop-in",
			unit: unit + "\n# " + dropIn + "\n[Service]\nEnvironment=\"LIBVIRTD_ARGS=--timeout 120 --listen\" OTHER=1\n",
			want: dropIn,
		},
		{
			name:  "another EnvironmentFile",
			unit:  unit + "\n# /etc/systemd/system/libvirtd.service.d/file.conf\n[Service]\nEnvironmentFile=" + envFile + "\n",
			files: map[string]string{envFile: "LIBVIRTD_ARGS='-l'\n"},
			want:  envFile,
		},
		{
			name:  "an EnvironmentFile wins over Environment=",
			unit:  unit + "\n# " + dropIn + "\n[Service]\nEnvironment=LIBVIRTD_ARGS=--listen\n",
			files: map[string]string{"/etc/default/libvirtd": "LIBVIRTD_ARGS=\"--timeout 120\"\n"},
		},
		{
			name:  "an empty EnvironmentFile= drops the files before it",
			unit:  unit + "\n# /etc/systemd/system/libvirtd.service.d/reset.conf\n[Service]\nEnvironmentFile=\n",
			files: map[string]string{"/etc/default/libvirtd": "LIBVIRTD_ARGS=--listen\n"},
		},
		{
			name:  "an ExecStart without the variable",
			unit:  "# /lib/systemd/system/libvirtd.service\n[Service]\nEnvironmentFile=-/etc/default/libvirtd\nExecStart=/usr/sbin/libvirtd --timeout 120\n",
			files: map[string]string{"/etc/default/libvirtd": "LIBVIRTD_ARGS=--listen\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
			if tc.unit != "" {
				h.Responses["systemctl cat "] = tc.unit
			}
			for f, c := range tc.files {
				h.Files[f] = []byte(c)
			}
			errs := r.checkLibvirtFacts(tg)
			if tc.want == "" {
				if len(errs) != 0 {
					t.Fatalf("refused: %v", errs)
				}
				return
			}
			if len(errs) != 1 || errs[0].Error() != want(tc.want) {
				t.Fatalf("errors %v, want %q", errs, want(tc.want))
			}
		})
	}
}

func TestShellWords(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{`--timeout 120 --listen`, []string{"--timeout", "120", "--listen"}},
		{`"--timeout 120" # --listen`, []string{"--timeout 120"}},
		{`'a # b' c#d`, []string{"a # b", "c#d"}},
		{`"a \"b\"" x\ y`, []string{`a "b"`, "x y"}},
		{`"LIBVIRTD_ARGS=-l" OTHER='1 2'`, []string{"LIBVIRTD_ARGS=-l", "OTHER=1 2"}},
		{`# all of it`, nil},
		{`""`, []string{""}},
	} {
		if got := shellWords(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("shellWords(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEnvFileValue(t *testing.T) {
	data := "# LIBVIRTD_ARGS=--listen\n; LIBVIRTD_ARGS=--listen\nLIBVIRTD_ARGS=\"--timeout 120\"\nexport LIBVIRTD_ARGS='--timeout 60 -l' # last\nOTHER=1\n"
	if v, ok := envFileValue(data, "LIBVIRTD_ARGS"); !ok || v != "--timeout 60 -l" {
		t.Fatalf("got %q %t", v, ok)
	}
	if v, ok := envFileValue("OTHER=1\n", "LIBVIRTD_ARGS"); ok {
		t.Fatalf("not set: got %q", v)
	}
}

// The TLS socket's start stops the server service, so it is guarded like
// the restart: while a migration runs nothing is stopped and the marker
// is written; the next apply, with the socket enabled but inactive,
// completes it.
func TestListenerStartDeferredWhileMigrating(t *testing.T) {
	for _, tc := range []struct {
		facts      *host.Facts
		svc, unit  string
		restartCmd string
	}{
		{libvirtFacts("debian", "12", "amd64"), "libvirtd.service", "libvirtd-tls.socket", "systemctl restart 'libvirtd.service'"},
		{libvirtFacts("rocky", "9.6", "amd64"), "virtproxyd.service", "virtproxyd-tls.socket", "systemctl restart 'virtqemud.service' 'virtproxyd.service'"},
	} {
		t.Run(tc.facts.OSID, func(t *testing.T) {
			r, tg, h := migStepTarget(t, tc.facts)
			h.busy = true
			out := captureStdout(t, func() {
				if err := r.libvirtStep(tg); err != nil {
					t.Fatal(err)
				}
			})
			cmds := strings.Join(h.Commands, "\n")
			if strings.Contains(cmds, "systemctl stop ") || strings.Contains(cmds, "systemctl start '"+tc.unit+"'") ||
				strings.Contains(cmds, "systemctl restart ") || h.tlsActive {
				t.Fatalf("something was stopped or started during a migration:\n%s", cmds)
			}
			if !strings.Contains(cmds, "systemctl enable '"+tc.unit+"'") {
				t.Errorf("the socket is not enabled:\n%s", cmds)
			}
			if _, ok := h.Files[libvirt.RestartMarker]; !ok || !strings.Contains(out, "[WARN]") {
				t.Fatalf("no marker or warning: %q", out)
			}

			// The next apply: nothing else changed, the migration is over.
			h.busy, h.done, h.Commands = false, true, nil
			captureStdout(t, func() {
				if err := r.libvirtStep(tg); err != nil {
					t.Fatal(err)
				}
			})
			cmds = strings.Join(h.Commands, "\n")
			stop := strings.Index(cmds, "systemctl stop '"+tc.svc+"'")
			start := strings.Index(cmds, "systemctl start '"+tc.unit+"'")
			restart := strings.Index(cmds, tc.restartCmd)
			if stop < 0 || start < stop || restart < start || !h.tlsActive {
				t.Fatalf("not completed: stop %d, start %d, restart %d:\n%s", stop, start, restart, cmds)
			}
			if n := len(h.CommandsWithPrefix("systemctl restart ")); n != 1 {
				t.Errorf("%d restarts", n)
			}
			if _, ok := h.Files[libvirt.RestartMarker]; ok {
				t.Error("the marker stays")
			}
			// With the socket active, the apply after does nothing.
			h.Commands = nil
			captureStdout(t, func() {
				if err := r.libvirtStep(tg); err != nil {
					t.Fatal(err)
				}
			})
			if c := strings.Join(h.Commands, "\n"); strings.Contains(c, "systemctl stop ") || strings.Contains(c, "systemctl restart ") {
				t.Fatalf("third apply:\n%s", c)
			}
		})
	}
}

// A VM host set up while the DN list had two entries (both RDN orders)
// carries the deployer's own recorded line: it is replaced by the single
// entry without a conflict, and the record keeps the original line.
func TestAllowedDNUpgradeFromTwoEntries(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	const file = "/etc/libvirt/libvirtd.conf"
	old := `tls_allowed_dn_list = ["CN=*,OU=libvirt-eu,O=prod", "O=prod,OU=libvirt-eu,CN=*"]`
	h.Files[file] = []byte("# server\n#tls_allowed_dn_list = [\"DN1\", \"DN2\"]\n\n" + libvirt.Marker + "\n" + old + "\n")
	rec, _ := json.Marshal(libvirt.Record{TLS: true, Keys: []libvirt.RecordedKey{{File: file, Key: "tls_allowed_dn_list", Written: old}}})
	h.Files[libvirt.RecordPath] = rec
	if errs := r.checkLibvirtFacts(tg); len(errs) != 0 {
		t.Fatalf("preflight: %v", errs)
	}
	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	conf := string(h.Files[file])
	if !strings.Contains(conf, `tls_allowed_dn_list = ["O=prod,OU=libvirt-eu,CN=*"]`+"\n") || strings.Contains(conf, "CN=*,OU=") {
		t.Fatalf("libvirtd.conf:\n%s", conf)
	}
	var entries []libvirt.RecordedKey
	for _, k := range h.record(t).Keys {
		if k.Key == "tls_allowed_dn_list" {
			entries = append(entries, k)
		}
	}
	if len(entries) != 1 || entries[0].HadActive || entries[0].Written != `tls_allowed_dn_list = ["O=prod,OU=libvirt-eu,CN=*"]` {
		t.Fatalf("record %+v", entries)
	}
}

// A daemon socket whose service runs is refused by systemd ("Socket service
// libvirtd.service already active, refusing", found by hand on nt-r1-dc2),
// so it starts inside the guarded restart: the service stopped, the
// sockets started, the service started, then the restart. While a
// migration runs nothing is stopped and the marker is written; the next
// apply completes it, and the apply after does nothing. Without migration.
func TestLibvirtSocketsStartInsideTheRestart(t *testing.T) {
	for _, tc := range []struct {
		facts              *host.Facts
		inactive           []string
		stop, svc, restart string
	}{
		{
			facts:    libvirtFacts("debian", "12", "amd64"),
			inactive: []string{"libvirtd.socket", "libvirtd-ro.socket"},
			stop:     "systemctl stop 'libvirtd.service' && systemctl start 'libvirtd.socket' 'libvirtd-ro.socket'",
			svc:      "systemctl start 'libvirtd.service'",
			restart:  "systemctl restart 'libvirtd.service'",
		},
		{
			facts:    libvirtFacts("rocky", "9.6", "amd64"),
			inactive: []string{"virtqemud-admin.socket", "virtnetworkd.socket"},
			stop:     "systemctl stop 'virtqemud.service' 'virtnetworkd.service' && systemctl start 'virtqemud-admin.socket' 'virtnetworkd.socket'",
			svc:      "systemctl start 'virtqemud.service' 'virtnetworkd.service'",
			restart:  "systemctl restart 'virtproxyd.service'",
		},
	} {
		t.Run(tc.facts.OSID, func(t *testing.T) {
			r, tg, h := migStepTarget(t, tc.facts)
			r.plan.Libvirt.Migration.Enabled = false
			h.inactive = slices.Clone(tc.inactive)
			h.busy = true
			out := captureStdout(t, func() {
				if err := r.libvirtStep(tg); err != nil {
					t.Fatal(err)
				}
			})
			cmds := strings.Join(h.Commands, "\n")
			if strings.Contains(cmds, "systemctl stop ") || strings.Contains(cmds, "systemctl restart ") || len(h.inactive) != len(tc.inactive) {
				t.Fatalf("something was stopped or started during a migration:\n%s", cmds)
			}
			if _, ok := h.Files[libvirt.RestartMarker]; !ok || !strings.Contains(out, "[WARN]") {
				t.Fatalf("no marker or warning: %q", out)
			}

			// The next apply: the step's checks pass, the migration is over.
			h.busy, h.done, h.Commands = false, true, nil
			out = captureStdout(t, func() {
				if err := r.libvirtStep(tg); err != nil {
					t.Fatal(err)
				}
			})
			cmds = strings.Join(h.Commands, "\n")
			stop := strings.Index(cmds, tc.stop)
			svc := strings.Index(cmds, tc.svc)
			restart := strings.Index(cmds, tc.restart)
			if stop < 0 || svc < stop || restart < svc || len(h.inactive) != 0 {
				t.Fatalf("not completed: stop %d, service %d, restart %d, inactive %q:\n%s", stop, svc, restart, h.inactive, cmds)
			}
			if n := len(h.CommandsWithPrefix("systemctl restart ")); n != 1 {
				t.Errorf("%d restarts", n)
			}
			if !strings.Contains(out, "(start "+strings.Join(tc.inactive, " ")+")") {
				t.Errorf("restart reason: %q", out)
			}
			if _, ok := h.Files[libvirt.RestartMarker]; ok {
				t.Error("the marker stays")
			}

			// All sockets active: the apply after stops nothing.
			h.Commands = nil
			captureStdout(t, func() {
				if err := r.libvirtStep(tg); err != nil {
					t.Fatal(err)
				}
			})
			if c := strings.Join(h.Commands, "\n"); strings.Contains(c, "systemctl stop ") || strings.Contains(c, "systemctl restart ") {
				t.Fatalf("third apply:\n%s", c)
			}
		})
	}
}

// The sockets of the daemon and the TLS socket start in one restart, in
// that order, with both reasons.
func TestLibvirtSocketsAndListenerOneRestart(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	h.inactive = []string{"libvirtd.socket", "libvirtd-ro.socket"}
	out := captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	cmds := strings.Join(h.Commands, "\n")
	sockets := strings.Index(cmds, "systemctl start 'libvirtd.socket' 'libvirtd-ro.socket'")
	tls := strings.Index(cmds, "systemctl start 'libvirtd-tls.socket'")
	restart := strings.Index(cmds, "systemctl restart 'libvirtd.service'")
	if sockets < 0 || tls < sockets || restart < tls || len(h.inactive) != 0 || !h.tlsActive {
		t.Fatalf("sockets %d, tls %d, restart %d, inactive %q:\n%s", sockets, tls, restart, h.inactive, cmds)
	}
	if n := len(h.CommandsWithPrefix("systemctl restart ")); n != 1 {
		t.Errorf("%d restarts", n)
	}
	if !strings.Contains(out, "start libvirtd.socket libvirtd-ro.socket") || !strings.Contains(out, "start libvirtd-tls.socket") {
		t.Errorf("restart reason: %q", out)
	}
}

// virtlogd and virtlockd are never stopped: an inactive socket of theirs
// is warned about, nothing is stopped or restarted for it.
func TestLibvirtKeptSocketWarned(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	r.plan.Libvirt.Migration.Enabled = false
	h.inactive, h.done = []string{"virtlogd.socket"}, true
	out := captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	cmds := strings.Join(h.Commands, "\n")
	if strings.Contains(cmds, "systemctl stop ") || strings.Contains(cmds, "systemctl restart ") {
		t.Fatalf("virtlogd stopped or a restart:\n%s", cmds)
	}
	if !strings.Contains(out, "[WARN] [10.0.0.11] libvirt: virtlogd.socket not active and not started") {
		t.Fatalf("no warning: %q", out)
	}
}
