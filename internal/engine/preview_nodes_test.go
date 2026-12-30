// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-pki"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// agreeNodes are a client with a volume and a script of every phase.
const agreeNodes = `  clients:
    - host: 10.0.0.4
      hostname: c1
      client_settings:
        custom_host_volumes:
          - {name: shared, path: /srv/shared, owner: "1000:1000"}
scripts:
  - {name: early, phase: pre_install, interpreter: sh, inline: 'true'}
  - {name: each, phase: post_packages, interpreter: sh, inline: 'true', always: true}
  - {name: late, phase: post_install, interpreter: sh, inline: 'true'}
`

// agreePlan gives a plan of machineScriptPlans a client, a firewall and values
// that the first apply makes.
func agreePlan(plan string) string {
	return strings.Replace(plan, "security: {tls_enabled: true}\ntuning: {apply_sysctl: true,",
		"security: {tls_enabled: true, gossip_encryption_key: AUTO_GENERATE}\ntuning: {apply_sysctl: true, apply_firewall_rules: true,", 1) + agreeNodes
}

// agreeHost answers as a node that is new or set up does, where equivHost gives
// one answer to both.
func agreeHost(h *previewHost) {
	var mu sync.Mutex
	running, owners := false, map[string]string{}
	answer := func(cmd string) (string, error, bool) {
		mu.Lock()
		defer mu.Unlock()
		header, _, _ := strings.Cut(cmd, "\n")
		previewed, isPreview := strings.CutPrefix(header, "# preview: ")
		switch {
		case isPreview:
			// A new node has something to do for each step.
			if h.fresh {
				return "open " + previewed + "\t\n", nil, true
			}
			return "", nil, true
		case strings.HasPrefix(cmd, "$svc = Get-Service"):
			if h.fresh {
				return "changed norca service\r\n", nil, true
			}
			return "", nil, true
		case strings.Contains(cmd, "systemctl restart norca"), strings.Contains(cmd, "rc-service norca restart"), strings.Contains(cmd, "Start-Service -Name norca"):
			running = true
			const exe = `C:\Program Files\norca\bin\norca.exe`
			h.rename(exe+connector.PendingSuffix, exe)
		case !running && (strings.HasPrefix(cmd, "systemctl is-active --quiet norca") || strings.HasPrefix(cmd, "rc-service norca status")):
			return "", errors.New("exit status 3"), true
		case strings.HasPrefix(cmd, "(Get-Service -Name norca") && running:
			return "Running\r\n", nil, true
		case strings.HasPrefix(cmd, "Remove-Item -Force "):
			_, p, _ := strings.Cut(cmd, "-LiteralPath ")
			h.remove(strings.Trim(p, "'"))
		}
		if m := winHashRe.FindStringSubmatch(cmd); m != nil {
			if data, ok := h.file(m[1]); ok {
				return equivDigest(data) + "\r\n", nil, true
			}
		}
		if m := chownRe.FindStringSubmatch(cmd); m != nil {
			owners[m[2]] = m[1]
		}
		if strings.HasPrefix(cmd, "stat -L ") {
			for p, owner := range owners {
				if strings.Contains(cmd, "'"+p+"'") {
					return "UNKNOWN:UNKNOWN:" + owner + "\n", nil, true
				}
			}
		}
		return healthyAgent(cmd)
	}
	h.answer = func(cmd string) (string, error, bool) {
		out, err, ok := answer(cmd)
		if ok {
			h.record(cmd)
		}
		return out, err, ok
	}
}

var (
	winHashRe = regexp.MustCompile(`^if \(Test-Path -LiteralPath '([^']+)'\) \{ \(Get-FileHash `)
	chownRe   = regexp.MustCompile(`^chown '([\d:]+)' '([^']+)'$`)
)

// deployerNote is what the deployer keeps on a node for itself. A plan does not
// name it.
var deployerNote = regexp.MustCompile(`^/var/lib/norca-deployer/(cli-|cni-plugins|libvirt$|restart-pending$|scripts$|scripts/\w+\.(sha256|env)$)|\\norca-deployer\\`)

// besideCert are the files that go with a certificate: its key, and the copies on a VM
// host. A plan names only the certificate that the apply writes.
func besideCert(p string) bool {
	return strings.HasSuffix(p, "/server-key.pem") || strings.HasSuffix(p, "/client-key.pem") ||
		slices.Contains(slices.Concat(libvirtHostCertCopies[1:], libvirtHostKeyCopies), p)
}

type applyCommand struct {
	re   *regexp.Regexp
	what string
}

// applyCommands name the commands of an apply as a plan does, "" for one that a
// plan tells of by the file that it is about, or that reads.
var applyCommands = []applyCommand{
	{regexp.MustCompile(`(?s)^# apply: ([^\n]+)\n`), "$1"},
	{regexp.MustCompile(`(?s)^set -a\n.*/scripts/(\w+)\.env'\n`), "script $1 runs"},
	{chownRe, "the owner of $2 becomes $1"},
	{regexp.MustCompile(`^systemctl daemon-reload$`), "firewall: systemd reads its units again"},
	{regexp.MustCompile(`^systemctl is-enabled --quiet (norca-nftables.service) \|\| systemctl enable`), "firewall: $1 starts at boot"},
	{regexp.MustCompile(`rc-update add (norca-nftables) boot`), "firewall: $1 starts at boot"},
	{regexp.MustCompile(`^\$svc = Get-Service`), "windows service: norca service"},
	{regexp.MustCompile(`systemctl restart norca |rc-service norca restart |Start-Service -Name norca`), "RESTART"},
	{regexp.MustCompile(`^systemctl restart '(libvirtd.service)'$`), "libvirt: $1 restart"},
	{regexp.MustCompile(`^systemctl try-restart '(libvirtd.service)'$`), "libvirt: $1 restart where they run"},
	{regexp.MustCompile(`^i=0; until .* systemctl start '(libvirtd-tls.socket)'; do`), "libvirt: $1 started"},
	{regexp.MustCompile(`^timeout 20 virsh |^for s in ('[\w.-]+' ?)+; do systemctl is-active `), ""},
	{regexp.MustCompile(`^if \(Test-Path -LiteralPath '([^']+\.new)'\) \{ Remove-Item -Force -LiteralPath '([^']+\.new)' \}$`), ""},
	// The commands of healthyAgent.
	{regexp.MustCompile(`/v1/(agent/health|status/)|'operator' 'api'`), ""},
	{regexp.MustCompile(`^(printf 'client |'client ' \+ \(Get-Content )`), ""}, // the IDs of the agent
	{regexp.MustCompile(`^(# check: |# when: |# remove: |sha256sum |mv -f |rm -f |Remove-Item )`), ""},
	{regexp.MustCompile(`^nft -f `), nftLoaded},
	// The rights of the directories of Windows, which have tests of their own
	// (TestPrepareWindowsDirs_Preview).
	{regexp.MustCompile(`^\$ErrorActionPreference='Stop';\$ok=`), ""},
}

const nftLoaded = "firewall: the nftables table inet norca is loaded again"

// What the preview of a new cluster lists is what the apply does, a preview after
// the apply is empty, and it then finds each file that somebody changed: for a
// server and a client of each family.
//
// The fake hosts do not run the scripts. So this does not compare what a step
// with a script of its own tells (Preview) with what it does (Apply): the
// packages, the holds, the DNS. The tests of these steps run both.
func TestPreview_AgreesWithApply(t *testing.T) {
	for _, tt := range []struct{ name, plan, probe string }{
		{"debian", agreePlan(machinePlan(officialRelease, joinMachine)), debianProbe},
		{"rhel", agreePlan(rhelMachinePlan()), rhelProbe},
		{"alpine", agreePlan(alpineMachinePlan()), alpineProbe},
		{"windows", windowsClientPlan, debianProbe},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newReadCluster(t, tt.plan)
			before, asked := map[string]hostState{}, map[string][]string{}
			for host, h := range c.hosts {
				h.probe = tt.probe
				agreeHost(h)
				before[host] = h.state()
			}
			first := c.preview(t)
			for host, h := range c.hosts {
				asked[host], h.cmds = h.cmds, nil
			}
			c.applyKeep(t)
			for _, n := range first {
				h := c.hosts[n.Host]
				if n.Error != "" || !n.Restart || n.Reason != "the agent does not run" {
					t.Errorf("%s: restart %t for %q, error %q", n.Host, n.Restart, n.Reason, n.Error)
				}
				agrees(t, n, before[n.Host], asked[n.Host], h)
			}

			for _, h := range c.hosts {
				h.fresh, h.writes = false, 0
			}
			for _, n := range c.preview(t) {
				if got := counted(n); len(got) != 0 || n.Restart || n.Error != "" {
					t.Errorf("%s after the apply: %q, restart %t (%s), error %q", n.Host, got, n.Restart, n.Reason, n.Error)
				}
			}

			for _, h := range c.hosts {
				for p := range h.files {
					if compared(p) {
						h.files[p] = []byte("# by hand\n")
					}
				}
			}
			for _, n := range c.preview(t) {
				got := counted(n)
				for p := range c.hosts[n.Host].files {
					if compared(p) && !slices.Contains(got, "update "+p) {
						t.Errorf("%s: no change of %s, which somebody changed, in %q", n.Host, p, got)
					}
				}
			}
		})
	}
}

// compared says whether an apply compares a file of the node. The file of a script
// that ran is not looked at again, its digest beside it is.
func compared(p string) bool {
	return !deployerNote.MatchString(p) && !besideCert(p) && !strings.HasSuffix(p, "/scripts/early.sh") && !strings.HasSuffix(p, "/scripts/late.sh")
}

// counted are the differences of a node.
func counted(n NodePlan) []string {
	var res []string
	for _, c := range n.Changes {
		if !c.EveryTime {
			res = append(res, c.Kind+" "+c.What)
		}
	}
	return res
}

// hostState is what a host has at one moment.
type hostState struct {
	files map[string][]byte
	dirs  map[string]bool
	table string
}

func (h *previewHost) state() hostState {
	return hostState{maps.Clone(h.files), maps.Clone(h.dirs), h.table}
}

// since are the files and directories that differ from before, as a plan names them.
func (h *previewHost) since(before hostState) []string {
	var res []string
	for p, data := range h.files {
		old, had := before.files[p]
		switch {
		case deployerNote.MatchString(p) || besideCert(p) || had && slices.Equal(old, data):
		case had:
			res = append(res, "update "+p)
		default:
			res = append(res, "create "+p)
		}
	}
	for p := range before.files {
		if _, ok := h.files[p]; !ok && !deployerNote.MatchString(p) && !strings.HasSuffix(p, connector.PendingSuffix) {
			res = append(res, "delete "+p)
		}
	}
	for p := range h.dirs {
		if !before.dirs[p] && p != cliStateDir && !strings.HasSuffix(p, `\norca-deployer`) && !deployerNote.MatchString(p) {
			res = append(res, "create "+p)
		}
	}
	return res
}

// reasonRe finds what a plan does and why.
var reasonRe = regexp.MustCompile(`^(libvirt: \S+ restart(?: where they run)?|firewall: the nftables table .* is loaded again)(?: \(|, ).*$`)

// told are the files and directories of a plan, and the rest of it.
func told(n NodePlan) (paths, runs []string) {
	for _, c := range n.Changes {
		switch {
		case c.Kind != string(connector.ChangeRun) && (strings.HasPrefix(c.What, "/") || strings.HasPrefix(c.What, `C:\`)):
			paths = append(paths, c.Kind+" "+c.What)
		default:
			runs = append(runs, reasonRe.ReplaceAllString(c.What, "$1"))
		}
	}
	return paths, runs
}

// agrees compares the plan of a new node with what the apply did there: the
// files, the directories and the commands that the preview did not run itself.
func agrees(t *testing.T, n NodePlan, before hostState, asked []string, h *previewHost) {
	t.Helper()
	did := agreesPaths(t, n, before, asked, h)
	_, runs := told(n)
	if n.Restart {
		runs = append(runs, "RESTART")
	}
	runs = append(runs, nftLoaded) // told by its file
	missing(t, n.Host+": the apply runs, and the plan does not tell", did, runs)
}

// agreesPaths is agrees for a node that an apply set up before. The apply runs its steps
// again there, also those that change nothing and that a plan does not name. It returns
// what the apply ran.
func agreesPaths(t *testing.T, n NodePlan, before hostState, asked []string, h *previewHost) []string {
	t.Helper()
	paths, runs := told(n)
	wrote := h.since(before)
	missing(t, n.Host+": the apply does, and the plan does not tell", wrote, paths)
	missing(t, n.Host+": the plan tells, and the apply does not", paths, wrote)

	var did []string
	for _, cmd := range h.cmds {
		if slices.Contains(asked, cmd) {
			continue
		}
		known := false
		for _, k := range applyCommands {
			if m := k.re.FindStringSubmatchIndex(cmd); m != nil {
				known = true
				if k.what != "" {
					did = append(did, string(k.re.ExpandString(nil, k.what, cmd, m)))
				}
				break
			}
		}
		if !known {
			t.Errorf("%s: the apply runs a command that this test does not know: %.300s", n.Host, cmd)
		}
	}
	missing(t, n.Host+": the plan tells, and the apply does not run", runs, did)
	if got := slices.Contains(did, "RESTART"); got != n.Restart {
		t.Errorf("%s: the agent restarted: %t, the plan told %t (%s)", n.Host, got, n.Restart, n.Reason)
	}
	byFile := func(s string) bool { return strings.HasSuffix(s, " "+firewall.NFTRulesetPath) }
	if h.table != before.table && !slices.Contains(runs, nftLoaded) && !slices.ContainsFunc(paths, byFile) {
		t.Errorf("%s: the apply changes the nftables table, and the plan does not tell", n.Host)
	}
	return did
}

func missing(t *testing.T, what string, of, in []string) {
	t.Helper()
	for _, s := range of {
		if !slices.Contains(in, s) {
			t.Errorf("%s %q", what, s)
		}
	}
}

const twoClientsPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security: {tls_enabled: true}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - {host: 10.0.0.2, hostname: c1}
    - {host: 10.0.0.3, hostname: c2}
`

// appliedCluster is a cluster that an apply set up.
func appliedCluster(t *testing.T, text string) *readCluster {
	t.Helper()
	c := newReadCluster(t, text)
	for _, h := range c.hosts {
		agreeHost(h)
	}
	c.apply(t)
	return c
}

// nodeOf is the plan of the node on a host.
func nodeOf(t *testing.T, nodes []NodePlan, host string) NodePlan {
	t.Helper()
	i := slices.IndexFunc(nodes, func(n NodePlan) bool { return n.Host == host })
	if i < 0 {
		t.Fatalf("no node %s in %+v", host, nodes)
	}
	return nodes[i]
}

func setReadLimit(t *testing.T, d time.Duration) {
	old := readLimit
	readLimit = d
	t.Cleanup(func() { readLimit = old })
}

// answerFirst puts an answer before those that a host has.
func answerFirst(h *previewHost, f func(cmd string) (string, error, bool)) {
	next := h.answer
	h.answer = func(cmd string) (string, error, bool) {
		if out, err, ok := f(cmd); ok {
			return out, err, ok
		}
		return next(cmd)
	}
}

// The checks before the first change go through the nodes one after the other.
// Nodes that stop to answer after their probe cost their wait only once, all
// at the same time.
func TestPreviewNodes_HangBeforeChecks(t *testing.T) {
	const limit = 500 * time.Millisecond
	c := appliedCluster(t, twoClientsPlan+"    - {host: 10.0.0.4, hostname: c3}\n")
	setReadLimit(t, limit)
	end := make(chan struct{})
	defer close(end)
	var mu sync.Mutex
	hung := map[string]time.Time{}
	for _, host := range []string{"10.0.0.2", "10.0.0.3", "10.0.0.4"} {
		var probed atomic.Bool
		c.hosts[host].before = func(what string) {
			if what == libvirt.RecordPath { // the last question of the probe
				probed.Store(true)
				return
			}
			if !probed.Load() {
				return
			}
			mu.Lock()
			if hung[host].IsZero() {
				hung[host] = time.Now()
			}
			mu.Unlock()
			<-end
		}
	}
	r := c.runner()
	nodes, err := c.previewWith(t, r)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	times := slices.SortedFunc(maps.Values(hung), time.Time.Compare)
	if len(times) != 3 || times[2].Sub(times[0]) >= limit {
		t.Errorf("the nodes are asked one after the other: %v", times)
	}
	for _, n := range nodes {
		if ok := n.Host == "10.0.0.1"; ok != (n.Error == "") || !ok && !strings.HasSuffix(n.Error, ": the node gave no answer within 500ms") {
			t.Errorf("%s: %q", n.Host, n.Error)
		}
	}
}

// The warnings of a plan are those of the apply, also the one about all nodes
// together. That about the key of the CA is missing: a plan does not open it.
func TestPreviewNodes_Warnings(t *testing.T) {
	c := newReadCluster(t, readOnlyPlan+"    - {host: 10.0.0.5, hostname: vm-02, cluster_address: 10.1.0.5}\n")
	for host, versions := range map[string][2]string{"10.0.0.4": {"9.0", "7.2"}, "10.0.0.5": {"11.10", "10.1"}} {
		answerFirst(c.hosts[host], versionHost(versions[0], versions[1]).Handler)
	}
	c.apply(t)
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	got := r.Notes().Warnings
	var want []string
	for line := range strings.Lines(c.applyKeep(t)) {
		if w, ok := strings.CutPrefix(strings.TrimSpace(line), "[WARN] "); ok && !strings.HasPrefix(w, "The CA key is stored UNENCRYPTED") {
			want = append(want, w)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, slices.Compact(want)) || !slices.ContainsFunc(got, func(w string) bool { return strings.HasPrefix(w, "libvirt: ") && strings.Contains(w, "can fail") }) {
		t.Errorf("warnings of the plan\n%s\nof the apply\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// An apply replaces a certificate that it cannot read, or whose key it cannot
// read. The plan says so, unless the key of the CA is missing: then nobody can
// tell whether one is due.
func TestPreviewNodes_UnreadableCertificate(t *testing.T) {
	const cert, key = "/etc/norca.d/tls/client.pem", "/etc/norca.d/tls/client-key.pem"
	for path, detail := range map[string]string{
		cert: "issued again (cannot be read)",
		key:  "issued again (" + key + " cannot be read)",
	} {
		t.Run(path, func(t *testing.T) {
			c := appliedCluster(t, twoClientsPlan)
			h := c.hosts["10.0.0.2"]
			h.unreadable = path
			n := nodeOf(t, c.preview(t), "10.0.0.2")
			if n.Error != "" || n.Reason != "the certificate changes" || !slices.Equal(counted(n), []string{"update " + cert}) {
				t.Fatalf("%+v", n)
			}
			if d := n.Changes[slices.IndexFunc(n.Changes, func(c PlanChange) bool { return c.What == cert })].Detail; d != detail {
				t.Errorf("detail %q, want %q", d, detail)
			}
			before := h.files[cert]
			c.apply(t)
			if slices.Equal(before, h.files[cert]) {
				t.Error("the apply issues no certificate")
			}

			_, caKey, _ := caPaths(c.plan)
			if err := os.Remove(caKey); err != nil {
				t.Fatal(err)
			}
			n = nodeOf(t, c.preview(t), "10.0.0.2")
			if !strings.HasPrefix(n.Error, "not compared: ") || !strings.Contains(n.Error, path+": sftp: permission denied") || len(counted(n)) != 0 {
				t.Errorf("without the key of the CA: %+v", n)
			}
		})
	}
}

func TestPreviewNodes_Restart(t *testing.T) {
	const conf, marker = "/etc/norca.d/norca.hcl", cliStateDir + "/restart-pending"
	for _, tt := range []struct {
		name   string
		set    func(h *previewHost)
		reason string
		want   []string
	}{
		{"nothing", func(*previewHost) {}, "", nil},
		{"the configuration", func(h *previewHost) { h.files[conf] = []byte("old") }, "the configuration changes", []string{"update " + conf}},
		{"the program and the service", func(h *previewHost) {
			h.files["/usr/local/bin/norca"], h.files["/etc/systemd/system/norca.service"] = []byte("old"), []byte("old")
		}, "the program changes, the service changes", []string{"update /usr/local/bin/norca", "update /etc/systemd/system/norca.service", "run systemd unit"}},
		{"an open restart", func(h *previewHost) { h.files[marker] = []byte("x") }, "an earlier apply left a restart open", nil},
		{"not running", func(h *previewHost) {
			answerFirst(h, func(cmd string) (string, error, bool) {
				return "", errors.New("exit status 3"), strings.HasPrefix(cmd, "systemctl is-active --quiet norca")
			})
		}, "the agent does not run", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedCluster(t, twoClientsPlan)
			r := c.runner()
			tt.set(c.hosts["10.0.0.2"])
			nodes, err := c.previewWith(t, r)
			if err != nil {
				t.Fatal(err)
			}
			n := nodeOf(t, nodes, "10.0.0.2")
			if n.Key != "c1" || n.Role != config.RoleClient || n.Error != "" || n.Restart != (tt.reason != "") || n.Starts != (tt.name == "not running") || n.Reason != tt.reason || !slices.Equal(counted(n), tt.want) {
				t.Errorf("%+v, want %q and %q", n, tt.reason, tt.want)
			}
		})
	}
}

// A certificate that is due is one change with the reason, that of the VM host
// with its five copies too, and the preview makes no key.
func TestPreviewNodes_Certificate(t *testing.T) {
	c := appliedCluster(t, readOnlyPlan)
	const host = "10.0.0.4"
	h := c.hosts[host]
	answerFirst(h, func(cmd string) (string, error, bool) {
		return keyStat("libvirt-qemu"), nil, strings.HasPrefix(cmd, "stat -c '%n %G %a' ")
	})
	r := storeRunner(c.plan, nil)
	r.Out = io.Discard
	if err := r.loadPKI(); err != nil {
		t.Fatal(err)
	}
	if err := r.loadLibvirtCA(); err != nil {
		t.Fatal(err)
	}
	h.files["/etc/norca.d/tls/client.pem"] = shortCert(t, r.ca, h.files["/etc/norca.d/tls/client.pem"], 21*24*time.Hour+time.Hour)
	short := shortCert(t, r.libvirtCA, h.files[libvirtServerCertPath], 5*24*time.Hour+time.Hour)
	for _, p := range libvirtHostCertCopies {
		h.files[p] = short
	}
	nodes := c.preview(t)
	n := nodeOf(t, nodes, host)
	details := map[string]string{}
	for _, ch := range n.Changes {
		if strings.HasSuffix(ch.What, ".pem") {
			details[ch.Kind+" "+ch.What] = ch.Detail
		}
	}
	want := map[string]string{
		"update /etc/norca.d/tls/client.pem": "issued again (ends in 21 days)",
		"update " + libvirtServerCertPath:    "issued again (ends in 5 days)",
	}
	if !maps.Equal(details, want) || n.Reason != "the certificate changes" {
		t.Errorf("certificates %q, restart for %q, want %q", details, n.Reason, want)
	}
	if got := counted(nodeOf(t, nodes, "10.0.0.1")); len(got) != 0 {
		t.Errorf("the server: %q", got)
	}
}

// shortCert is a certificate with the names and the key of another one, which
// ends sooner.
func shortCert(t *testing.T, ca *pki.CertificateAuthority, certPEM []byte, valid time.Duration) []byte {
	t.Helper()
	cert := parseCertPEM(t, certPEM)
	cert.NotAfter = time.Now().Add(valid)
	der, err := x509.CreateCertificate(rand.Reader, cert, ca.Certificate, cert.PublicKey, ca.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// One node that does not answer, one that cannot be compared and one that is not
// reached do not hide the others.
func TestPreviewNodes_BadNodes(t *testing.T) {
	setReadLimit(t, 200*time.Millisecond)
	c := appliedCluster(t, twoClientsPlan+`    - {host: 10.0.0.4, hostname: c3}
    - {host: 10.0.0.5, hostname: c4}
    - {host: 10.0.0.6, hostname: c5}
`)
	const conf = "/etc/norca.d/norca.hcl"
	c.hosts["10.0.0.5"].files[conf] = []byte("old")
	end := make(chan struct{})
	defer close(end)
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "systemctl is-active --quiet norca") {
			<-end
		}
		return "", nil, false
	})
	c.hosts["10.0.0.4"].fail = "# check: norca service enabled"
	c.hosts["10.0.0.4"].files[conf] = []byte("old")
	broken := false
	answerFirst(c.hosts["10.0.0.6"], func(cmd string) (string, error, bool) {
		// The connection breaks where nobody asks for the error.
		if strings.HasPrefix(cmd, "for f in '/etc/norca.d/tls'/backup-") {
			return "", nil, true
		}
		broken = broken || strings.HasPrefix(cmd, "systemctl is-active --quiet norca")
		return "", errors.New("the connection is closed"), broken
	})
	r := c.runner()
	connect := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if n.Host == "10.0.0.3" {
			return nil, errors.New("dial tcp 10.0.0.3:22: i/o timeout")
		}
		return connect(n)
	}
	nodes, err := c.previewWith(t, r)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		host, err string
		changes   []string
	}{
		{"10.0.0.1", "", nil},
		{"10.0.0.2", "not compared: the node gave no answer within 200ms", nil},
		{"10.0.0.3", "not reached: connection error: dial tcp 10.0.0.3:22: i/o timeout", nil},
		{"10.0.0.4", "not compared: service installation error", []string{"update " + conf}},
		{"10.0.0.5", "", []string{"update " + conf}},
		{"10.0.0.6", "not compared: the node does not answer: the connection is closed", nil},
	} {
		n := nodeOf(t, nodes, want.host)
		if (n.Error == "") != (want.err == "") || !strings.HasPrefix(n.Error, want.err) || !slices.Equal(counted(n), want.changes) || n.Error != "" && n.Restart {
			t.Errorf("%s: error %q, changes %q, restart %t, want %q and %q", n.Host, n.Error, counted(n), n.Restart, want.err, want.changes)
		}
		if n.NotReached != (want.host == "10.0.0.3") {
			t.Errorf("%s: not reached is %t", n.Host, n.NotReached)
		}
	}
	if len(nodes) != 6 || len(r.Notes().Refusals) != 0 {
		t.Errorf("%d nodes, refusals %q", len(nodes), r.Notes().Refusals)
	}
}

// An apply refuses without all servers. The clients are compared all the same.
func TestPreviewNodes_ServerNotReached(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	r := c.runner()
	connect := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if n.Host == "10.0.0.1" {
			return nil, errors.New("no route")
		}
		return connect(n)
	}
	nodes, err := c.previewWith(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Notes().Refusals; len(got) != 1 || got[0].Reason != "a server cannot be read, and an apply changes nothing then: \n - node [10.0.0.1]: connection error: no route" {
		t.Errorf("refusals %q", got)
	}
	if n := nodeOf(t, nodes, "10.0.0.2"); n.Error != "" || len(counted(n)) != 0 {
		t.Errorf("a client: %+v", n)
	}
}

// An error at a server is no refusal: a step of the same apply can cure it, and an apply
// may not have it at all. Only a check before the first change refuses.
func TestPreviewNodes_ServerPrepareFails(t *testing.T) {
	const badEnv = "scripts:\n  - {name: s, phase: %s, roles: [master], inline: 'true', env: {A: '!enc:v1:aes-gcm:xx'}}\n"
	for _, tt := range []struct {
		name string
		text string // of the plan
		set  func(c *readCluster, server *previewHost)
		err  string // of the server
		want string // the refusal
	}{
		{"a question fails", "", func(_ *readCluster, h *previewHost) { h.fail = "# check: norca service enabled" }, "not compared: service installation error", ""},
		{"a file that cannot be read", "", func(_ *readCluster, h *previewHost) { h.unreadable = "/etc/norca.d/norca.hcl" }, "not compared: ", ""},
		{"a script before the agent", fmt.Sprintf(badEnv, "pre_install"), nil, "not compared: ", ""},
		{"a script after the restart", fmt.Sprintf(badEnv, "post_install"), nil, "not compared: ", ""},
		{"a check refuses", "", func(c *readCluster, h *previewHost) {
			h.fail = "# check: norca service enabled"
			c.plan.Inventory.Clients = c.plan.Inventory.Clients[1:]
		}, "not compared: service installation error", "installed nodes missing from the plan: c1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedCluster(t, twoClientsPlan)
			if tt.text != "" {
				c.plan.Scripts = loadPlan(t, twoClientsPlan+tt.text).Scripts
			}
			if tt.set != nil {
				tt.set(c, c.hosts["10.0.0.1"])
			}
			r := c.runner()
			nodes, err := c.previewWith(t, r)
			if err != nil {
				t.Fatal(err)
			}
			if n := nodeOf(t, nodes, "10.0.0.1"); !strings.HasPrefix(n.Error, tt.err) {
				t.Errorf("the server: error %q, want %q", n.Error, tt.err)
			}
			got := r.Notes().Refusals
			if tt.want == "" && len(got) > 0 || tt.want != "" && (len(got) != 1 || !strings.HasPrefix(got[0].Reason, tt.want)) {
				t.Errorf("refusals %q, want %q", got, tt.want)
			}
		})
	}
}

// Servers that would start a second cluster beside one that is to be taken down.
func TestPreviewNodes_NoServerReplacement(t *testing.T) {
	c := newReadCluster(t, twoClientsPlan+"  decommission:\n    - {host: 10.0.0.9, hostname: old, role: master, connection: {ssh_user: root}}\n")
	for _, h := range c.hosts {
		agreeHost(h)
	}
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	got := r.Notes().Refusals
	if len(got) != 1 || !strings.Contains(got[0].Reason, "no server of the plan runs") {
		t.Fatalf("refusals %q", got)
	}
	// The apply stops with these words before it changes a node.
	run := c.limitedApply(t, nil)
	if run.err == nil || run.err.Error() != got[0].Reason {
		t.Errorf("the plan refuses %q, and the apply says %v", got[0].Reason, run.err)
	}
	for host, l := range run.logs {
		if got := l.changes(); len(got) > 0 {
			t.Errorf("%s was changed: %q", host, got)
		}
	}
}

// An abort ends the run at once, with a node that does not answer. What was
// compared until then is there.
func TestPreviewNodes_Abort(t *testing.T) {
	for _, way := range []string{"context", "Runner.Abort"} {
		t.Run(way, func(t *testing.T) {
			c := appliedCluster(t, twoClientsPlan)
			r := c.runner()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run := ctx
			if way != "context" {
				run, r.Abort = t.Context(), ctx
			}
			r.ReadAtOnce = 1 // the others are done, or have not begun
			end := make(chan struct{})
			defer close(end)
			var asked atomic.Bool
			answerFirst(c.hosts["10.0.0.3"], func(cmd string) (string, error, bool) {
				if strings.HasPrefix(cmd, "systemctl is-active --quiet norca") {
					asked.Store(true)
					cancel()
					<-end
				}
				return "", nil, false
			})
			start := time.Now()
			nodes, err := r.previewNodes(run)
			if !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second || !asked.Load() {
				t.Fatalf("after %s: %v", time.Since(start), err)
			}
			if n := nodeOf(t, nodes, "10.0.0.3"); n.Error != "not compared: interrupted" {
				t.Errorf("%+v", n)
			}
			for _, n := range nodes {
				if n.Error != "" && n.Error != "not compared: interrupted" {
					t.Errorf("%+v", n)
				}
			}
		})
	}
}

func TestPreviewNodes_AtOnce(t *testing.T) {
	var text strings.Builder
	text.WriteString(twoClientsPlan)
	for i := range 30 {
		fmt.Fprintf(&text, "    - {host: 10.0.1.%d, hostname: n%d}\n", i+1, i+1)
	}
	c := appliedCluster(t, text.String())
	for _, tt := range []struct{ set, want int }{{0, 20}, {5, 5}} {
		var now, most atomic.Int32
		for _, h := range c.hosts {
			next := h.answer
			h.answer = func(cmd string) (string, error, bool) {
				n := now.Add(1)
				defer now.Add(-1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				if strings.HasPrefix(cmd, "systemctl is-active --quiet norca") {
					time.Sleep(20 * time.Millisecond)
				}
				return next(cmd)
			}
		}
		r := c.runner()
		r.ReadAtOnce = tt.set
		if _, err := c.previewWith(t, r); err != nil {
			t.Fatal(err)
		}
		if got := int(most.Load()); got > tt.want || got < 2 {
			t.Errorf("ReadAtOnce %d: %d nodes at the same time, want at most %d", tt.set, got, tt.want)
		}
	}
}

// Nothing that a preview or Notes return has the content of a file. The files
// of the node and those of the plan are full of secrets here.
func TestPreviewNodes_NoContent(t *testing.T) {
	const secret = "hunter2-DO-NOT-SHOW"
	plan := strings.Replace(agreePlan(machinePlan(officialRelease, joinMachine)), "        pin_priority: 600",
		"        pin_priority: 600\n        auth: {username: u, password: "+secret+"}", 1)
	c := newReadCluster(t, plan)
	for _, h := range c.hosts {
		agreeHost(h)
	}
	check := func(what string) {
		t.Helper()
		r := c.runner()
		nodes, err := c.previewWith(t, r)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal([]any{nodes, r.Notes()})
		if err != nil {
			t.Fatal(err)
		}
		text := string(data) + fmt.Sprintf("%+v %#v", nodes, r.Notes())
		secrets := []string{secret, base64.StdEncoding.EncodeToString([]byte(secret)), "BEGIN ", firstApply, issuedByApply}
		if key, err := os.ReadFile(filepath.Join(c.plan.BaseDir(), ".norca-deployer", "gossip.key")); err == nil {
			secrets = append(secrets, strings.TrimSpace(string(key)))
		}
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%s: %q is in the result", what, s)
			}
		}
	}
	check("a new cluster")
	c.apply(t)
	check("after the apply")
	for _, h := range c.hosts {
		for p, data := range h.files {
			if compared(p) {
				h.files[p] = append([]byte(secret+"\n"), data...)
			}
		}
	}
	check("other content on the nodes")
}
