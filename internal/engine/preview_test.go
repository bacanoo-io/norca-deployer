// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// previewHost is an equivHost that answers the questions of a preview: the
// conditions as the checks of the steps, and with its directories. writes
// counts what a preview must not do.
type previewHost struct {
	*equivHost
	dirs   map[string]bool
	writes int
	// unreadable is a file that is there and cannot be read.
	unreadable string
	// before, when set, gets the command or the path of each question first.
	before func(string)
	// table is the table of nftables that nft -f loaded.
	table string
	// answer, when set, answers a command before the host does.
	answer func(cmd string) (string, error, bool)
}

func newPreviewHost(plan *config.DeploymentPlan, arch, probe string) *previewHost {
	debs, versions := equivPackages(plan, arch)
	return &previewHost{dirs: map[string]bool{}, equivHost: &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{},
		debs: debs, versions: versions, probe: probe}}
}

func (h *previewHost) ExecuteCommand(cmd string) (string, error) {
	if h.before != nil {
		h.before(cmd)
	}
	if err := h.refuses(cmd); err != nil {
		return err.Error(), err
	}
	if h.answer != nil {
		if out, err, ok := h.answer(cmd); ok {
			return out, err
		}
	}
	switch {
	case strings.HasPrefix(cmd, "if {\n"):
		if h.fresh {
			return "norca no\n", nil
		}
		return "norca yes\n", nil
	case strings.HasPrefix(cmd, "nft list table "):
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.table, nil
	case cmd == "nft -f "+firewall.NFTRulesetPath:
		h.mu.Lock()
		h.table = string(h.files[firewall.NFTRulesetPath])
		h.mu.Unlock()
	}
	return h.equivHost.ExecuteCommand(cmd)
}

func (h *previewHost) ReadFile(p string) ([]byte, error) {
	if h.before != nil {
		h.before(p)
	}
	if p == h.unreadable {
		return nil, errors.New("sftp: permission denied")
	}
	return h.equivHost.ReadFile(p)
}

func (h *previewHost) FileExists(p string) (bool, error) {
	if h.before != nil {
		h.before(p)
	}
	if p == h.unreadable {
		return false, errors.New("sftp: permission denied")
	}
	h.mu.Lock()
	dir := h.dirs[p]
	h.mu.Unlock()
	if dir {
		return true, nil
	}
	return h.equivHost.FileExists(p)
}

func (h *previewHost) MkdirAll(p string, mode os.FileMode) error {
	h.mu.Lock()
	if p != cliStateDir {
		h.writes++
	}
	h.dirs[p] = true
	h.mu.Unlock()
	return h.equivHost.MkdirAll(p, mode)
}

func (h *previewHost) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	h.mu.Lock()
	if !strings.HasPrefix(dest, cliStateDir+"/cli-") { // the files of a request, which go with it
		h.writes++
	}
	h.mu.Unlock()
	return h.equivHost.CopyFile(src, dest, mode)
}

// changesOf are the changes of a preview that count, each as "kind: what", with
// what it depends on.
func changesOf(p *connector.PreviewConn) []string {
	var res []string
	for _, c := range p.Changes() {
		if c.EveryTime {
			continue
		}
		s := string(c.Kind) + ": " + c.What
		if c.DependsOn != "" {
			s += " [depends on: " + c.DependsOn + "]"
		}
		res = append(res, s)
	}
	return res
}

// previewNode runs prepareNode over a preview, which must leave the host alone.
func previewNode(t *testing.T, r *Runner, tg *target, h *previewHost) (*target, *connector.PreviewConn) {
	t.Helper()
	p := connector.Preview(h)
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return p, nil }
	files, writes := maps.Clone(h.files), h.writes
	t2 := &target{node: tg.node, isMaster: tg.isMaster, paths: tg.paths}
	var err error
	captureStdout(t, func() { err = r.prepareNode(t2) })
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if h.writes != writes || !maps.EqualFunc(files, h.files, slices.Equal[[]byte]) {
		t.Fatalf("the preview wrote on the node: %d writes", h.writes-writes)
	}
	return t2, p
}

func previewRunner(t *testing.T, plan *config.DeploymentPlan) *Runner {
	t.Helper()
	equivArtifacts(t, plan)
	r := storeRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	r.gossipKey = "Z2t0ZXN0a2V5Z2t0ZXN0a2V5Z2t0ZXN0a2V5Z2t0ZXM="
	return r
}

const previewPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
tuning:
  apply_sysctl: true
  apply_firewall_rules: true
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - host: 10.0.0.4
      hostname: c1
      client_settings:
        custom_host_volumes:
          - {name: shared, path: /srv/shared, owner: "1000:1000"}
`

// The whole preparation of a node over a preview: a new node gets everything
// and is not touched, and after an apply nothing is left to do. The markers and
// the notes of the deployer are not named.
func TestPrepareNode_Preview(t *testing.T) {
	plan := loadPlan(t, previewPlan)
	r := previewRunner(t, plan)
	r.store = &state.Store{Dir: t.TempDir()}
	inst, err := r.store.LoadInstalled(plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	r.installed = inst
	for _, tg := range append(r.targets(plan.Inventory.Masters, true), r.targets(plan.Inventory.Clients, false)...) {
		t.Run(tg.node.Host, func(t *testing.T) {
			h := newPreviewHost(plan, tg.node.Arch, debianProbe)
			h.answer = func(cmd string) (string, error, bool) {
				if strings.HasPrefix(cmd, "stat -L ") && !h.fresh {
					return "UNKNOWN:UNKNOWN:1000:1000\n", nil, true
				}
				return "", nil, false
			}
			h.fresh = true
			t2, p := previewNode(t, r, tg, h)
			if e := inst.Nodes[config.NodeKey(tg.node)]; e != nil {
				t.Errorf("the preview put the node into the list of the installed ones: %+v", e)
			}
			got := changesOf(p)
			wants := []string{"create: " + tg.paths.BinDir + "/norca", "create: " + tg.paths.ConfigDir + "/norca.hcl", "create: " + firewall.NFTRulesetPath}
			if !tg.isMaster {
				wants = append(wants, "run: the owner of /srv/shared becomes 1000:1000")
			}
			for _, want := range wants {
				if !slices.Contains(got, want) {
					t.Errorf("no %q in %q", want, got)
				}
			}
			for _, c := range got {
				if strings.Contains(c, "restart-pending") || strings.HasSuffix(c, cliStateDir) {
					t.Errorf("a note of the deployer is in the plan: %q", c)
				}
			}
			if !t2.changed {
				t.Error("the agent of a new node is not started")
			}

			r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
			applied := &target{node: tg.node, isMaster: tg.isMaster, paths: tg.paths}
			captureStdout(t, func() {
				if err := r.prepareNode(applied); err != nil {
					t.Fatal(err)
				}
				r.restartDone(applied)
			})
			h.fresh = false
			t3, p := previewNode(t, r, tg, h)
			if got := changesOf(p); len(got) != 0 || t3.changed {
				t.Errorf("after the apply: changed %v, %q", t3.changed, got)
			}

			// The credentials of Docker go after the restart, which a preview
			// does not have.
			auth, hcl := tg.paths.TLSDir+"/"+dockerAuthFile, tg.paths.ConfigDir+"/norca.hcl"
			h.files[auth], h.files[hcl] = []byte("{}"), []byte("another")
			t4, p := previewNode(t, r, tg, h)
			if got, want := changesOf(p), []string{"update: " + hcl, "delete: " + auth}; !slices.Equal(got, want) || !t4.changed {
				t.Errorf("another configuration: changed %v, %q, want %q", t4.changed, got, want)
			}
		})
	}
}

// Every plan of the tests runs over a preview: no step and no command is left
// that a preview refuses.
func TestPrepareNode_PreviewOfEveryPlan(t *testing.T) {
	plans := machineScriptPlans()
	plans["libvirt migration"], plans["windows"], plans["admission"] = libvirtMigrationPlan, windowsClientPlan, admissionPlan
	for name, yaml := range plans {
		t.Run(name, func(t *testing.T) {
			plan := loadPlan(t, yaml)
			if name == "local" {
				plan.Release.Source = config.ReleaseOfficial // equivArtifacts makes the file
			}
			r := previewRunner(t, plan)
			probe := debianProbe
			switch {
			case strings.HasPrefix(name, "alpine"):
				probe = alpineProbe
			case name == "rhel":
				probe = rhelProbe
			}
			if plan.Libvirt.MigrationOn() {
				captureStdout(t, func() {
					if err := r.loadLibvirtCA(); err != nil {
						t.Fatal(err)
					}
				})
			}
			targets := append(r.targets(plan.Inventory.Masters, true), r.targets(plan.Inventory.Clients, false)...)
			captureStdout(t, func() {
				if err := r.resolveMigrationAddresses(targets); err != nil {
					t.Fatal(err)
				}
			})
			for _, tg := range targets {
				h := newPreviewHost(plan, tg.node.Arch, probe)
				h.fresh = true
				if plan.Libvirt != nil {
					h.answer = func(cmd string) (string, error, bool) {
						return "log package libvirt-daemon-system 9.0 is installed\n", nil, strings.Contains(cmd, "plan_package")
					}
				}
				_, p := previewNode(t, r, tg, h)
				if len(changesOf(p)) == 0 {
					t.Errorf("%s: a new node has no change", tg.node.Host)
				}
				for _, c := range p.Changes() {
					if c.Kind == connector.ChangeUnknown {
						t.Errorf("%s: %q cannot be compared", tg.node.Host, c.What)
					}
				}
			}
		})
	}
}

// A restart marker of an earlier apply counts as a change of the node. A
// preview reads it, does not name it and leaves it.
func TestPreview_RestartMarker(t *testing.T) {
	plan := loadPlan(t, restartPendingPlan)
	r := previewRunner(t, plan)
	tg := r.targets(plan.Inventory.Masters, true)[0]
	h := newPreviewHost(plan, tg.node.Arch, debianProbe)
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
	h.fresh = true
	captureStdout(t, func() {
		if err := r.prepareNode(&target{node: tg.node, isMaster: true, paths: tg.paths}); err != nil {
			t.Fatal(err)
		}
	})
	h.fresh = false
	marker := restartMarker(tg)
	if _, ok := h.files[marker]; !ok {
		t.Fatal("no marker after the apply")
	}
	t2, p := previewNode(t, r, tg, h)
	if got := changesOf(p); !t2.changed || len(got) != 0 {
		t.Errorf("changed %v, changes %q", t2.changed, got)
	}
}

// chown runs only when the owner is another one, in an apply too. What cannot
// be told is another one.
func TestPrepareHostVolumes_Owner(t *testing.T) {
	for _, tt := range []struct {
		owner, stat string
		fits        bool
	}{
		{"app", "app:users:1000:100", true},
		{"app", "root:root:0:0", false},
		{"1000", "app:users:1000:100", true},
		{"app:users", "app:users:1000:100", true},
		{"1000:100", "app:users:1000:100", true},
		{"1000:users", "app:users:1000:100", true},
		{"app:staff", "app:users:1000:100", false},
		{":users", "root:users:0:100", true},
		{":users", "root:root:0:0", false},
		{"app:", "app:users:1000:100", false}, // the login group is not known
		{"1000:1000", "UNKNOWN:UNKNOWN:1000:1000", true},
		{"app", "", false}, // no such directory, no stat
		// A domain account can have a space in its names.
		{`CORP\svc app`, `CORP\svc app:CORP\domain users:1000:100`, true},
		{"1000:100", `CORP\svc app:CORP\domain users:1000:100`, true},
		{"1001", `CORP\svc app:CORP\domain users:1000:100`, false},
	} {
		t.Run(tt.owner+" on "+tt.stat, func(t *testing.T) {
			r := &Runner{}
			tg := &target{node: &config.NodeConfig{Host: "10.0.0.4", Platform: "linux", ClientSettings: &config.ClientSettings{
				CustomHostVolumes: []config.HostVolumeConfig{{Name: "shared", Path: "/srv/my data", Owner: tt.owner}}}}}
			const query = "stat -L -c '%U:%G:%u:%g' '/srv/my data' 2>/dev/null || true"
			chown := "chown '" + tt.owner + "' '/srv/my data'"
			want, change := []string{query, chown}, []string{"run: the owner of /srv/my data becomes " + tt.owner}
			if tt.fits {
				want, change = want[:1], nil
			}
			n := connector.NewFakeConnector()
			n.Dirs["/srv/my data"] = 0o755
			n.Responses["stat"] = tt.stat
			n.Stderr = "sudo: unable to resolve host x"
			tg.conn = n
			if err := r.prepareHostVolumes(tg); err != nil || !slices.Equal(n.Commands, want) {
				t.Errorf("err %v, commands %q, want %q", err, n.Commands, want)
			}
			n.Commands = nil
			p := connector.Preview(n)
			tg.conn = p
			if err := r.prepareHostVolumes(tg); err != nil || !slices.Equal(n.Commands, []string{query}) {
				t.Errorf("a preview: err %v, commands %q", err, n.Commands)
			}
			if got := changesOf(p); !slices.Equal(got, change) {
				t.Errorf("changes %q, want %q", got, change)
			}
		})
	}
	n := connector.NewFakeConnector()
	n.Failures["stat"] = errors.New("the connection broke")
	if _, err := hasOwner(n, "/srv/x", "app"); err == nil {
		t.Error("a broken connection is no answer")
	}
}

// The files that an apply removes from the TLS directory.
func TestPreview_RemovedTLSFiles(t *testing.T) {
	for _, platform := range []string{"linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			plan := loadPlan(t, restartPendingPlan)
			node := &config.NodeConfig{Host: "10.0.0.1", Platform: platform}
			paths := storage.ResolveNodePaths(node, plan)
			file := func(name string) string { return joinPath(paths, paths.TLSDir, name) }
			n := connector.NewFakeConnector()
			for _, name := range []string{"admission-old.pem", "admission-kept.pem", dockerAuthFile} {
				n.Files[file(name)], n.Modes[file(name)] = []byte("kept"), 0o644
			}
			n.Handler = func(cmd string) (string, error, bool) {
				if strings.Contains(cmd, "rm -f") || strings.Contains(cmd, "Remove-Item") {
					t.Errorf("the preview ran %q", cmd)
				}
				return file("admission-kept.pem") + "\r\n" + file("admission-old.pem") + "\r\n", nil, strings.Contains(cmd, "admission-*.pem")
			}
			p := connector.Preview(n)
			if changed, err := syncAdmissionFiles(p, paths, []admissionFile{{name: "admission-kept.pem", content: []byte("kept"), mode: 0o644}}); err != nil || changed {
				t.Errorf("changed %v, err %v", changed, err)
			}
			for range 2 {
				if err := removeDockerAuth(p, paths, node); err != nil {
					t.Error(err)
				}
			}
			if err := removeBackupSigningKey(p, paths, backupSigning{}); err != nil {
				t.Error(err)
			}
			if got, want := changesOf(p), []string{"delete: " + file("admission-old.pem"), "delete: " + file(dockerAuthFile)}; !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

// What a package or a script of the same run brings is not on the node yet.
func TestPendingPackage(t *testing.T) {
	p := connector.Preview(connector.NewFakeConnector())
	for _, what := range []string{"package jq 1.6 becomes 1.7", "package nftables 1.0.6 is installed", "package docker-ce is installed, version known after the repository is added",
		"package norca is installed from the file norca.deb", "package curl is held",
		"package iptables 1.8 may change, version known after the file iptables.deb is copied"} {
		p.Record(connector.NodeChange{Kind: connector.ChangeRun, What: what})
	}
	for name, want := range map[string]string{
		"jq": "", "nftables": "package nftables 1.0.6 is installed", "norca": "package norca is installed from the file norca.deb",
		"docker-ce": "package docker-ce is installed, version known after the repository is added", "curl": "", "nft": "", "iptables": "",
	} {
		if got := pendingPackage(p, false, name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if got := pendingPackage(p, true, "jq"); got != "package jq 1.6 becomes 1.7" {
		t.Errorf("with versions: %q", got)
	}
	if got := pendingPackage(p, true, "iptables"); !strings.Contains(got, "iptables 1.8 may change") {
		t.Errorf("with a version that is not known: %q", got)
	}
	if got := pendingPackage(nil, true, "jq"); got != "" {
		t.Errorf("an apply: %q", got)
	}
	if got := pendingAny(p); got != "the packages and scripts before it" {
		t.Errorf("any: %q", got)
	}
}

// The firewall program comes with the run: the rules depend on its package, and
// that is no error. Without such a package it is one.
func TestConfigureFirewall_PreviewDependsOn(t *testing.T) {
	const always = "script tune runs"
	for name, tt := range map[string]struct {
		pending connector.NodeChange
		dead    bool
		has     string // the firewall program that the node has now
		want    string
		wantErr bool
	}{
		"nothing":  {wantErr: true},
		"nftables": {pending: connector.NodeChange{Kind: connector.ChangeRun, What: "package nftables 1.0.6 is installed"}, want: "run: firewall rules [depends on: package nftables 1.0.6 is installed]"},
		"nftables beside iptables": {has: "iptables", pending: connector.NodeChange{Kind: connector.ChangeRun, What: "package nftables 1.0.6 is installed"},
			want: "run: firewall rules [depends on: package nftables 1.0.6 is installed]"},
		"a script": {pending: connector.NodeChange{Kind: connector.ChangeRun, What: always}, want: "run: firewall rules (now: " + firewall.ErrNoProgram.Error() + ") [depends on: script tune runs]"},
		"a script without default_deny": {has: "no program", pending: connector.NodeChange{Kind: connector.ChangeRun, What: always},
			want: "run: firewall rules (now: no ufw, firewalld, nft or iptables found: no firewall rules applied) [depends on: script tune runs]"},
		"a script as always": {pending: connector.NodeChange{Kind: connector.ChangeRun, What: always, EveryTime: true}, wantErr: true},
		"a dead node":        {pending: connector.NodeChange{Kind: connector.ChangeRun, What: always}, dead: true, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewRunner(loadPlan(t, previewPlan), nil)
			r.plan.Tuning.Firewall = &config.FirewallConfig{DefaultDeny: tt.has == ""}
			tg := r.targets(r.plan.Inventory.Masters, true)[0]
			n := connector.NewFakeConnector()
			n.Handler = func(cmd string) (string, error, bool) {
				if tt.dead || strings.Contains(cmd, "command -v") && (tt.has == "" || !strings.Contains(cmd, tt.has)) {
					return "", errors.New("exit status 1"), true
				}
				return "norca yes\n", nil, asked(cmd)
			}
			p := connector.Preview(n)
			tg.conn = p
			if tt.pending.What != "" {
				p.Record(tt.pending)
			}
			err := r.configureFirewall(tg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err %v", err)
			}
			if tt.wantErr {
				return
			}
			got := changesOf(p)
			if n := len(got); n == 0 || got[n-1] != tt.want {
				t.Errorf("got %q, want %q at the end", got, tt.want)
			}
		})
	}
}

// docker0 comes with Docker, so the forwarding for the containers and its
// firewall rule depend on that package.
func TestConfigureHostDNS_PreviewDependsOn(t *testing.T) {
	r := NewRunner(loadPlan(t, previewPlan), nil)
	r.plan.Consul = &config.ConsulConfig{DNSForwarding: &config.ConsulDNSForwarding{Enabled: true, Docker: true}}
	tg := r.targets(r.plan.Inventory.Masters, true)[0]
	tg.facts = libvirtFacts("debian", "12", "amd64")
	n := newSimpleNFTNode()
	p := connector.Preview(n)
	tg.conn = p
	if err := r.configureHostDNS(tg); err == nil {
		t.Error("no error although nothing brings docker0")
	}
	const docker = "package docker-ce 27.1 is installed"
	p.Record(connector.NodeChange{Kind: connector.ChangeRun, What: docker})
	if err := r.configureHostDNS(tg); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() {
		if err := r.configureFirewall(tg); err != nil {
			t.Fatal(err)
		}
	})
	got := changesOf(p)
	const now = " (now: consul.dns_forwarding: 10.0.0.1 has no docker0 bridge with an IPv4 address)"
	for _, want := range []string{"run: consul.dns_forwarding" + now + " [depends on: " + docker + "]",
		"run: firewall: 53/udp and 53/tcp from the subnet of docker0 [depends on: " + docker + "]"} {
		if !slices.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
}

// A fault that no package cures stays an error of the node, also when the run
// brings one before.
func TestConfigureHostDNS_PreviewFault(t *testing.T) {
	r := NewRunner(loadPlan(t, previewPlan), nil)
	r.plan.Consul = &config.ConsulConfig{DNSForwarding: &config.ConsulDNSForwarding{Enabled: true}}
	tg := r.targets(r.plan.Inventory.Masters, true)[0]
	tg.facts = libvirtFacts("debian", "12", "amd64")
	const fault = "runs a dnsmasq that does not read /etc/dnsmasq.d"
	n := newSimpleNFTNode()
	inner := n.Handler
	n.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "ncd_") {
			return "error " + fault + "\n", errors.New("exit status 1"), true
		}
		return inner(cmd)
	}
	p := connector.Preview(n)
	tg.conn = p
	p.Record(connector.NodeChange{Kind: connector.ChangeRun, What: "package jq 1.6 is installed"})
	if err := r.configureHostDNS(tg); err == nil || !strings.Contains(err.Error(), fault) {
		t.Errorf("err %v, changes %q", err, changesOf(p))
	}
}

// With iptables as the only program, something new before the rules can bring
// another one, which apply then uses. The operator is told.
func TestConfigureFirewall_PreviewOtherProgram(t *testing.T) {
	for name, pending := range map[string]string{"a package": "package docker-ce 27 is installed", "a script": "script tune runs", "nothing": ""} {
		t.Run(name, func(t *testing.T) {
			r := NewRunner(loadPlan(t, previewPlan), nil)
			tg := r.targets(r.plan.Inventory.Masters, true)[0]
			n := connector.NewFakeConnector()
			n.Handler = func(cmd string) (string, error, bool) {
				if asked(cmd) {
					return "norca yes\n", nil, true
				}
				return "", errors.New("exit status 1"), strings.HasPrefix(cmd, "command -v") && !strings.Contains(cmd, "iptables")
			}
			p := connector.Preview(n)
			tg.conn = p
			if pending != "" {
				p.Record(connector.NodeChange{Kind: connector.ChangeRun, What: pending})
			}
			out := captureStdout(t, func() {
				if err := r.configureFirewall(tg); err != nil {
					t.Fatal(err)
				}
			})
			note := "can bring nftables, ufw or firewalld, which apply then uses in place of iptables"
			if got := strings.Contains(out, pending+" "+note); got != (pending != "") {
				t.Errorf("the note is there: %t, in %q", got, out)
			}
		})
	}
}

// newSimpleNFTNode is a node with nft and without docker0.
func newSimpleNFTNode() *connector.FakeConnector {
	n := connector.NewFakeConnector()
	n.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "ncd_"):
			return "error has no docker0 bridge with an IPv4 address\n", errors.New("exit status 1"), true
		case asked(cmd):
			return "norca yes\n", nil, true
		case strings.HasPrefix(cmd, "command -v ufw"), strings.HasPrefix(cmd, "command -v firewall-cmd"):
			return "", errors.New("exit status 1"), true
		}
		return "", nil, false
	}
	return n
}

// release.source host-package: a new package or a new version of it is a new
// binary, so the agent restarts.
func TestPrepareNode_PreviewOfThePackageOfNorca(t *testing.T) {
	yaml := strings.Replace(previewPlan, "release: {version: v0.2.0}", "release: {version: v0.2.0, source: host-package}\nhost_packages:\n  apt:\n    install:\n      - {name: norca}", 1)
	for change, want := range map[string]string{
		"package norca 0.2.0 is installed":    "run: norca binary [depends on: package norca 0.2.0 is installed]",
		"package norca 0.1.0 becomes 0.2.0":   "run: norca binary [depends on: package norca 0.1.0 becomes 0.2.0]",
		"package tree 1.0 is installed":       "",
		"unrelated: package norca is removed": "",
	} {
		t.Run(change, func(t *testing.T) {
			plan := loadPlan(t, yaml)
			r := previewRunner(t, plan)
			tg := r.targets(plan.Inventory.Masters, true)[0]
			h := newPreviewHost(plan, tg.node.Arch, debianProbe)
			r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
			captureStdout(t, func() {
				for range 2 {
					applied := &target{node: tg.node, isMaster: true, paths: tg.paths}
					if err := r.prepareNode(applied); err != nil {
						t.Fatal(err)
					}
					r.restartDone(applied)
				}
			})
			done := false
			h.answer = func(cmd string) (string, error, bool) {
				if !done && strings.Contains(cmd, "plan_package") {
					done = true
					return "log " + change + "\n", nil, true
				}
				return "", nil, false
			}
			t2, p := previewNode(t, r, tg, h)
			if !done {
				t.Fatal("no preview of the packages ran")
			}
			got := changesOf(p)
			if t2.changed != (want != "") || want != "" && !slices.Contains(got, want) {
				t.Errorf("changed %v, changes %q, want %q", t2.changed, got, want)
			}
		})
	}
}

// libvirt over a preview: every change with one restart, and virsh is not
// called, as it would start the daemon through its socket.
func TestLibvirtStep_Preview(t *testing.T) {
	r, tg, h := migStepTarget(t, libvirtFacts("debian", "12", "amd64"))
	preview := func() []string {
		t.Helper()
		p := connector.Preview(h)
		p.Unlist(cliStateDir, libvirt.RecordPath)
		tg.conn = p
		defer func() { tg.conn = h }()
		h.Commands, h.writes = nil, nil
		captureStdout(t, func() {
			if err := r.libvirtStep(tg); err != nil {
				t.Fatal(err)
			}
		})
		for _, cmd := range h.Commands {
			if strings.Contains(cmd, "virsh") || strings.HasPrefix(cmd, "systemctl restart") || strings.HasPrefix(cmd, "rm ") {
				t.Errorf("the preview ran %q", cmd)
			}
		}
		if len(h.writes) != 0 {
			t.Errorf("the preview wrote %q", h.writes)
		}
		return changesOf(p)
	}
	count := func(changes []string, part string) int {
		return len(slices.DeleteFunc(slices.Clone(changes), func(c string) bool { return !strings.Contains(c, part) }))
	}

	got := preview()
	for _, want := range []string{"create: " + libvirtHostCAPath, "update: /etc/libvirt/qemu.conf", "update: /etc/libvirt/libvirtd.conf", "run: libvirt: libvirtd-tls.socket started"} {
		if !slices.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if count(got, "libvirtd.service restart (") != 1 || count(got, "restart-pending") != 0 || count(got, libvirt.RecordPath) != 0 {
		t.Errorf("changes %q", got)
	}

	captureStdout(t, func() {
		if err := r.libvirtStep(tg); err != nil {
			t.Fatal(err)
		}
	})
	h.done = true
	if got := preview(); len(got) != 0 {
		t.Errorf("after the apply: %q", got)
	}

	// A restart that an earlier apply could not do.
	h.Files[libvirt.RestartMarker] = []byte("x")
	if got := preview(); len(got) != 1 || !strings.Contains(got[0], "deferred by an earlier apply") {
		t.Errorf("a restart is due: %q", got)
	}
	delete(h.Files, libvirt.RestartMarker)

	// The block goes: the files, the lines and the restart, and the record not.
	r.plan.Libvirt = nil
	tg.libvirtRecord = h.record(t)
	got = preview()
	if count(got, "delete: /etc/pki/") == 0 || count(got, "update: /etc/libvirt/qemu.conf") != 1 || count(got, "restart where they run (") != 1 || count(got, libvirt.RecordPath) != 0 {
		t.Errorf("the removal: %q", got)
	}
	if _, ok := h.Files[libvirt.RecordPath]; !ok {
		t.Error("the preview removed the record")
	}
}

// The packages of libvirt come with the run: their configuration files and the
// checks of the host depend on them. Without such a package a missing file is
// an error.
func TestLibvirtStep_PreviewDependsOn(t *testing.T) {
	for _, facts := range []string{"debian", "alpine"} {
		t.Run(facts, func(t *testing.T) {
			version := map[string]string{"debian": "12", "alpine": "3.22"}[facts]
			r, tg, h := migStepTarget(t, libvirtFacts(facts, version, "amd64"))
			for f := range h.Files {
				if strings.HasPrefix(f, "/etc/") {
					delete(h.Files, f)
				}
			}
			p := connector.Preview(h)
			tg.conn = p
			run := func() (err error) {
				captureStdout(t, func() { err = r.libvirtStep(tg) })
				return err
			}
			if err := run(); err == nil || !strings.Contains(err.Error(), "is missing") {
				t.Errorf("a missing file: %v", err)
			}
			name := libvirt.Packages(tg.facts, libvirt.OptionsOf(r.plan.Libvirt))[0].Name
			on := "package " + name + " 9.0 is installed"
			p = connector.Preview(h)
			tg.conn = p
			p.Record(connector.NodeChange{Kind: connector.ChangeRun, What: on})
			if err := run(); err != nil {
				t.Fatal(err)
			}
			got := changesOf(p)
			if want := "run: /etc/libvirt/qemu.conf [depends on: " + on + "]"; !slices.Contains(got, want) {
				t.Errorf("no %q in %q", want, got)
			}
			checks := false
			for _, c := range p.Changes() {
				checks = checks || c.EveryTime && c.DependsOn == on
			}
			if !checks {
				t.Errorf("the checks do not depend on the package: %+v", p.Changes())
			}
		})
	}
}

// The rights of the directories of a Windows node: a preview sends the commands
// that only read, and names what they say.
func TestPrepareWindowsDirs_Preview(t *testing.T) {
	r, tg, h := windowsClient(t, windowsClientPlan)
	dir := tg.paths.ConfigDir
	h.norcaDirs = "changed " + dir + "\r\nwarn x loses its access to " + dir + "\r\n"
	for _, there := range []bool{false, true} {
		n := &previewHost{equivHost: h, dirs: map[string]bool{dir: there}}
		h.cmds = nil
		p := connector.Preview(n)
		tg.conn = p
		captureStdout(t, func() {
			if err := r.prepareWindowsDirs(tg); err != nil {
				t.Fatal(err)
			}
			if err := r.ownWindowsUploads(tg); err != nil {
				t.Fatal(err)
			}
		})
		want := "create: " + dir
		if there {
			want = "update: rights: " + dir
		}
		if got := changesOf(p); !slices.Equal(slices.Compact(got), []string{want}) {
			t.Errorf("there %v: %q, want %q", there, got, want)
		}
		if len(h.cmds) < 3 || n.writes != 0 {
			t.Fatalf("%d commands, %d writes", len(h.cmds), n.writes)
		}
		for _, cmd := range h.cmds {
			for _, writer := range []string{".SetAccessControl(", "CreateDirectory", "Move("} {
				if strings.Contains(cmd, writer) {
					t.Errorf("the preview sends %s: %s", writer, cmd)
				}
			}
		}
	}
}
