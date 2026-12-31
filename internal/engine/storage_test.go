// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	storageServer = "10.0.0.1"
	storageClient = "10.0.0.4"
	storageOther  = "10.0.0.5"
)

// storagePlan has file systems on a server and on one of two clients. The data
// directory of the client is on its file system.
const storagePlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
storage:
  - {name: raft, hosts: [s1], device: /dev/disk/by-id/data-10.0.0.1, filesystem: ext4, mount: /srv/raft}
  - {name: vms, hosts: [c1], mount: /srv/vms}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - host: 10.0.0.4
      hostname: c1
      storage_devices: {vms: /dev/disk/by-id/data-10.0.0.4}
      path_overrides: {data_dir: /srv/vms/data}
    - {host: 10.0.0.5, hostname: c2}
`

func newStorageCluster(t *testing.T) (*readCluster, map[string]*fakeDisks) {
	t.Helper()
	fastHealthPolls(t)
	c := newReadCluster(t, storagePlan)
	return c, diskHosts(t, c)
}

// applyFails is an apply that has to fail with a text.
func (c *readCluster) applyFails(t *testing.T, want string) string {
	t.Helper()
	var err error
	out := captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want an error with %q, got %v\n%s", want, err, out)
	}
	return err.Error()
}

func (c *readCluster) installed(t *testing.T) *state.Installed {
	t.Helper()
	inst, err := state.New(c.plan, nil).LoadInstalled(c.plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

// The records on the node and beside the plan, which must be the same.
func (c *readCluster) storageRecord(t *testing.T, host, key string) []disks.Entry {
	t.Helper()
	rec := &disks.Record{}
	if data, ok := c.hosts[host].file(disks.RecordPath); ok {
		if err := json.Unmarshal(data, rec); err != nil {
			t.Fatal(err)
		}
	}
	if e := c.installed(t).Nodes[key]; e != nil && !slices.Equal(e.Storage, rec.Entries) {
		t.Errorf("%s: the records differ: %+v and %+v", host, e.Storage, rec.Entries)
	}
	return rec.Entries
}

func TestApply_Storage(t *testing.T) {
	c, nodes := newStorageCluster(t)
	client := nodes[storageClient]
	// A directory of Norca below the mount is made only when it is mounted.
	c.hosts[storageClient].before = func(what string) {
		if strings.HasPrefix(what, "/srv/vms/") && client.mounts["/srv/vms"] == nil {
			t.Errorf("%s before the mount", what)
		}
	}
	c.apply(t)
	for host, want := range map[string]struct{ key, name, mount, fs string }{
		storageServer: {"s1", "raft", "/srv/raft", "ext4"},
		storageClient: {"c1", "vms", "/srv/vms", "xfs"},
	} {
		f := nodes[host]
		if !slices.Equal(f.formats, []string{byID + "data-" + host}) {
			t.Errorf("%s: formatted %v", host, f.formats)
		}
		d := f.mounts[want.mount]
		if d == nil || d.fs != want.fs {
			t.Fatalf("%s: mounted %+v", host, f.mounts)
		}
		rec := c.storageRecord(t, host, want.key)
		if len(rec) != 1 || rec[0] != (disks.Entry{Name: want.name, Device: d.link, UUID: d.uuid, Filesystem: want.fs, Mount: want.mount, Formatted: true}) {
			t.Errorf("%s: the record is %+v", host, rec)
		}
		if text := f.fstab(); !strings.HasPrefix(text, "UUID=1 / ext4 defaults 0 1\n# BEGIN") || !strings.Contains(text, "UUID="+d.uuid+" "+want.mount+" ") {
			t.Errorf("%s: fstab:\n%s", host, text)
		}
	}
	if other := nodes[storageOther]; len(other.log) > 0 || strings.Contains(other.fstab(), "norca") {
		t.Errorf("a node without storage was changed: %v", other.log)
	}

	// The second apply changes nothing, and a plan says so.
	for _, n := range c.preview(t) {
		if got := counted(n); len(got) > 0 || n.Error != "" {
			t.Errorf("a plan after the apply: %s %v %s", n.Host, got, n.Error)
		}
	}
	for _, f := range nodes {
		f.log, f.records = nil, 0
	}
	c.applyKeep(t)
	for host, f := range nodes {
		if len(f.log) > 0 {
			t.Errorf("%s: the second apply did %v", host, f.log)
		}
		for _, e := range c.hosts[host].events {
			if strings.HasPrefix(e, "> write "+disks.FstabPath) {
				t.Errorf("%s: the second apply did %s", host, e)
			}
		}
		if f.records > 0 {
			t.Errorf("%s: the second apply wrote the record", host)
		}
		for _, cmd := range c.hosts[host].cmds {
			if strings.Contains(cmd, "systemctl restart norca") {
				t.Errorf("%s: the agent was restarted", host)
			}
		}
	}
}

// One disk that is refused stops the apply before the first change on any node.
func TestApply_StorageRefusesBeforeAChange(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(nodes map[string]*fakeDisks)
		want   string
	}{
		"a disk with data": {func(n map[string]*fakeDisks) { n[storageClient].disks[1].dirty = true }, "is not empty"},
		"a disk with a file system": {func(n map[string]*fakeDisks) {
			n[storageClient].disks[1].uuid = "x"
			n[storageClient].disks[1].fs = "xfs"
		}, "set adopt: true"},
		"no disk":               {func(n map[string]*fakeDisks) { n[storageClient].disks[1].link = "/dev/other" }, "the node has no such link"},
		"the data of the agent": {func(n map[string]*fakeDisks) { n[storageClient].full["/srv/vms"] = "data" }, "the agent has its data there"},
		"a line in fstab": {func(n map[string]*fakeDisks) {
			n[storageClient].setFile(disks.FstabPath, "/dev/sdc /srv/vms xfs defaults 0 0\n")
		}, "a line of its own"},
		"the disk is on two nodes":   {func(n map[string]*fakeDisks) { n[storageOther].disks[0].serial = "data-10.0.0.4" }, "node [10.0.0.4]: storage[vms]: the node c2 sees the disk"},
		"the disk is on the server":  {func(n map[string]*fakeDisks) { n[storageServer].disks[0].serial = "data-10.0.0.4" }, "the node s1 sees the disk"},
		"a record that is not read":  {func(n map[string]*fakeDisks) { n[storageServer].setFile(disks.RecordPath, "{") }, "It says which disks were formatted"},
		"a package that fails":       {func(n map[string]*fakeDisks) { n[storageClient].missing = []string{"awk"} }, "the node has no command awk"},
		"a directory of another one": {func(n map[string]*fakeDisks) { n[storageServer].full["/srv/raft"] = "x" }, "move the directory away"},
	} {
		t.Run(name, func(t *testing.T) {
			c, nodes := newStorageCluster(t)
			tc.change(nodes)
			c.applyFails(t, tc.want)
			for host, f := range nodes {
				if len(f.log) > 0 || c.hosts[host].writes > 0 {
					t.Errorf("%s: %v, %d writes", host, f.log, c.hosts[host].writes)
				}
			}
			// A plan says the same as a refusal.
			r := c.runner()
			ps, err := c.previewWith(t, r)
			if err != nil {
				t.Fatal(err)
			}
			said := slices.ContainsFunc(r.Notes().Refusals, func(f Refusal) bool { return strings.Contains(f.Reason, tc.want) }) ||
				slices.ContainsFunc(ps, func(n NodePlan) bool { return strings.Contains(n.Error, tc.want) })
			if !said && tc.want != "the node has no command awk" {
				t.Errorf("a plan does not say it: %+v", r.Notes().Refusals)
			}
		})
	}
}

// brokenApply is an apply whose connection to the client breaks.
func (c *readCluster) brokenApply(t *testing.T, b *breaker) error {
	t.Helper()
	r := c.runner()
	connect := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if n.Host == storageClient {
			return breakingConn{c.hosts[storageClient], b}, nil
		}
		return connect(n)
	}
	var err error
	captureStdout(t, func() { err = r.Apply(t.Context()) })
	return err
}

// A run that stops at any point is finished by the next one: there is one
// format, and the disk of the node is never formatted again. It is the same if a
// command ran and only its answer was lost.
func TestApply_StorageStopsAtEveryPoint(t *testing.T) {
	for name, lost := range map[string]bool{"before the command": false, "after the command": true} {
		t.Run(name, func(t *testing.T) {
			stops, continued := 0, 0
			for at := 1; ; at++ {
				c, nodes := newStorageCluster(t)
				c.plan.Upgrade.HealthTimeout = 0
				f := nodes[storageClient]
				b := &breaker{at: at, lost: lost}
				if err := c.brokenApply(t, b); err == nil {
					t.Fatalf("stop %d: no error", at)
				}
				stops++
				formatted := len(f.formats) > 0
				if formatted {
					continued++
				}
				uuid, last := f.disks[1].uuid, f.mounts["/srv/vms"] != nil
				// A node that starts now mounts it by itself.
				if strings.Contains(f.fstab(), " /srv/vms ") && !f.locked["/srv/vms"] {
					t.Errorf("stop %d: the line in fstab came before the lock of the directory", at)
				}
				if err := c.brokenApply(t, &breaker{at: 1 << 30}); err != nil {
					t.Fatalf("stop %d (%s), and again: %v", at, b.last, err)
				}
				if d := f.mounts["/srv/vms"]; d == nil || len(f.formats) != 1 || formatted && d.uuid != uuid {
					t.Fatalf("stop %d: formatted %v, mounted %+v", at, f.formats, f.mounts)
				}
				if rec := c.storageRecord(t, storageClient, "c1"); len(rec) != 1 || !rec[0].Formatted || rec[0].UUID != f.disks[1].uuid {
					t.Errorf("stop %d: the record is %+v", at, rec)
				}
				if last {
					break // everything about the disk was done
				}
			}
			if stops < 8 || continued < 2 {
				t.Errorf("only %d stops, %d of them after the format", stops, continued)
			}
		})
	}
}

// The user stops the apply because the plan names the wrong disk, and writes the
// right one. The two disks never get the same UUID, wherever the apply stopped.
func TestApply_StorageStopsAndTakesAnotherDisk(t *testing.T) {
	took, refused := 0, 0
	for _, lost := range []bool{false, true} {
		for at := 1; ; at++ {
			c, nodes := newStorageCluster(t)
			c.plan.Upgrade.HealthTimeout = 0
			f := nodes[storageClient]
			if err := c.brokenApply(t, &breaker{at: at, lost: lost}); err == nil {
				t.Fatalf("stop %d: no error", at)
			}
			first := f.disks[1].uuid
			last := f.mounts["/srv/vms"] != nil
			c.plan.Inventory.Clients[0].StorageDevices = map[string]string{"vms": f.disks[0].link}
			err := c.brokenApply(t, &breaker{at: 1 << 30})
			switch {
			case first != "" && (err == nil || f.disks[0].uuid != ""):
				t.Fatalf("lost %t, stop %d: %v, the disks have %q and %q", lost, at, err, first, f.disks[0].uuid)
			case first != "":
				refused++
			case err != nil || f.disks[0].uuid == "" || f.disks[1].uuid != "" || f.mounts["/srv/vms"] != f.disks[0]:
				t.Fatalf("lost %t, stop %d: %v, the disks have %q and %q", lost, at, err, f.disks[0].uuid, f.disks[1].uuid)
			default:
				took++
			}
			if last {
				break
			}
		}
	}
	if took < 6 || refused < 4 {
		t.Errorf("%d times it took the other disk, and %d times it refused", took, refused)
	}
}

// The records of the node or those beside the plan can be lost. A file system
// is mounted again, and nothing is formatted.
func TestApply_StorageLostRecords(t *testing.T) {
	start := func(t *testing.T) (*readCluster, *fakeDisks) {
		c, nodes := newStorageCluster(t)
		c.apply(t)
		f := nodes[storageClient]
		f.formats, f.log = nil, nil
		clear(f.mounts) // the machine started again without the disk in time
		return c, f
	}
	loseList := func(t *testing.T, c *readCluster) {
		c.changeInstalled(t, func(inst *state.Installed) { inst.Nodes["c1"].Storage = nil })
	}
	mountsAgain := func(t *testing.T, c *readCluster, f *fakeDisks) {
		t.Helper()
		c.applyKeep(t)
		if len(f.formats) > 0 || f.mounts["/srv/vms"] == nil {
			t.Errorf("formatted %v, mounted %v", f.formats, f.mounts)
		}
		if rec := c.storageRecord(t, storageClient, "c1"); len(rec) != 1 || !rec[0].Formatted {
			t.Errorf("the record is %+v", rec)
		}
	}
	refuses := func(t *testing.T, c *readCluster, f *fakeDisks, want string) {
		t.Helper()
		c.applyFails(t, want)
		if len(f.log) > 0 {
			t.Errorf("the apply did %v", f.log)
		}
	}
	t.Run("the list", func(t *testing.T) {
		c, f := start(t)
		loseList(t, c)
		mountsAgain(t, c, f)
	})
	t.Run("the node", func(t *testing.T) {
		c, f := start(t)
		f.h.remove(disks.RecordPath)
		mountsAgain(t, c, f)
	})
	t.Run("both", func(t *testing.T) {
		c, f := start(t)
		loseList(t, c)
		f.h.remove(disks.RecordPath)
		refuses(t, c, f, "set adopt: true")
		c.plan.Storage[1].Adopt = true
		mountsAgain(t, c, f)
	})
	for name, lose := range map[string]func(t *testing.T, c *readCluster, f *fakeDisks){
		"the disk is empty, the list lost": func(t *testing.T, c *readCluster, _ *fakeDisks) { loseList(t, c) },
		"the disk is empty, the node lost": func(_ *testing.T, _ *readCluster, f *fakeDisks) { f.h.remove(disks.RecordPath) },
	} {
		t.Run(name, func(t *testing.T) {
			c, f := start(t)
			lose(t, c, f)
			f.disks[1].uuid, f.disks[1].fs = "", ""
			refuses(t, c, f, "the disk was changed, or it is broken")
			// The user says by another name that the old data is not needed.
			c.plan.Storage[1].Name = "vms2"
			c.plan.Inventory.Clients[0].StorageDevices = map[string]string{"vms2": f.disks[1].link}
			c.applyKeep(t)
			if len(f.formats) != 1 || f.mounts["/srv/vms"] == nil {
				t.Errorf("formatted %v, mounted %v", f.formats, f.mounts)
			}
			if rec := c.storageRecord(t, storageClient, "c1"); len(rec) != 1 || rec[0].Name != "vms2" {
				t.Errorf("the record is %+v", rec)
			}
		})
	}
}

// A node without the tools gets their packages first, then all disks are
// looked at again, and only then one is formatted.
func TestApply_StorageTools(t *testing.T) {
	c, nodes := newStorageCluster(t)
	f := nodes[storageClient]
	f.missing = []string{"blkid", "wipefs", "mkfs.xfs"}
	var node NodePlan
	for _, n := range c.preview(t) {
		if n.Host == storageClient {
			node = n
		}
	}
	said := changedNames(node)
	if len(said) < 2 || !strings.Contains(said[0], "installs the packages util-linux, xfsprogs") || !strings.Contains(said[1], "FORMATS it as xfs if it is empty") {
		t.Errorf("the plan says %q", said)
	}
	c.applyKeep(t)
	if !slices.Equal(f.log, []string{"install", "format", "mount"}) {
		t.Errorf("the client did %v", f.log)
	}

	// The disks are compared with those of the other nodes again: before, nobody knew
	// that this one would be formatted.
	c, nodes = newStorageCluster(t)
	f = nodes[storageClient]
	f.missing = []string{"blkid", "wipefs"}
	nodes[storageOther].disks[0].serial = f.disks[1].serial
	c.applyFails(t, "the node c2 sees the disk")
	if len(f.formats) > 0 {
		t.Errorf("the client formatted %v", f.formats)
	}

	// What the tools then show stops the run before a format on any node.
	c, nodes = newStorageCluster(t)
	f = nodes[storageClient]
	f.missing = []string{"blkid", "wipefs"}
	f.disks[1].uuid, f.disks[1].fs = "x", "xfs"
	f.disks[1].dirty = false
	c.applyFails(t, "is not empty")
	for host, f := range nodes {
		if slices.Contains(f.log, "format") {
			t.Errorf("%s: %v", host, f.log)
		}
	}
}

func changedNames(n NodePlan) []string {
	var res []string
	for _, c := range n.Changes {
		if !c.EveryTime {
			res = append(res, c.What)
		}
	}
	return res
}

// A plan says what is formatted, with what a person can recognize the disk by.
func TestPreview_Storage(t *testing.T) {
	c, nodes := newStorageCluster(t)
	var first []string
	for _, n := range c.preview(t) {
		if n.Host == storageClient {
			first = changedNames(n)
			for _, ch := range n.Changes {
				if ch.What == disks.FstabPath && ch.Detail != "the lines of the deployer mount /srv/vms" {
					t.Errorf("the change of fstab: %+v", ch)
				}
			}
		}
	}
	want := []string{
		"storage[vms]: FORMATS /dev/disk/by-id/data-10.0.0.4 (ACME Disk, 2 TB, serial number data-10.0.0.4, now /dev/sdc) as xfs",
		"/etc/fstab",
		"storage[vms]: mounts /dev/disk/by-id/data-10.0.0.4 at /srv/vms",
	}
	if len(first) < 3 || !slices.Equal(first[:3], want) {
		t.Errorf("the plan says\n%s", strings.Join(first, "\n"))
	}
	for host, f := range nodes {
		if len(f.log) > 0 {
			t.Errorf("%s: a plan did %v", host, f.log)
		}
	}
}

// storageLeft is what is true for a removed entry and for one that does not select the node.
const storageLeft = "storage[vms]: no entry of storage selects /srv/vms on this node any more"

// A client that changes its node pool leaves an entry as one that hosts does not name any
// more: the file system stays mounted, and nothing on the disk is touched.
func TestApply_StorageNodeChangesPool(t *testing.T) {
	c, nodes := newStorageCluster(t)
	c.plan.Inventory.Clients[0].ClientSettings = &config.ClientSettings{NodePool: "kvm"}
	c.plan.Storage[1].Hosts, c.plan.Storage[1].NodePools = nil, []string{"kvm"}
	c.apply(t)
	f := nodes[storageClient]
	if f.mounts["/srv/vms"] == nil || len(nodes[storageOther].log) > 0 {
		t.Fatalf("the client has %v, the other one did %v", f.mounts, nodes[storageOther].log)
	}
	f.log = nil
	fstab := f.fstab()
	c.plan.Inventory.Clients[0].ClientSettings.NodePool = "web"
	c.plan.Inventory.Clients[0].StorageDevices = nil
	if out := c.applyKeep(t); strings.Count(out, storageLeft+". The deployer leaves the file system ") != 1 || strings.Contains(out, "not in the plan") {
		t.Errorf("the apply says\n%s", out)
	}
	if len(f.log) > 0 || f.mounts["/srv/vms"] == nil || f.fstab() != fstab {
		t.Errorf("the client did %v, has %v and\n%s", f.log, f.mounts, f.fstab())
	}
}

// An entry that the plan does not have any more stays as it is.
func TestApply_StorageReleased(t *testing.T) {
	c, nodes := newStorageCluster(t)
	c.apply(t)
	f := nodes[storageClient]
	f.log = nil
	fstab := f.fstab()
	c.plan.Storage = c.plan.Storage[:1]
	c.plan.Inventory.Clients[0].StorageDevices = nil
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	const want = storageLeft
	if !slices.ContainsFunc(r.Notes().Warnings, func(w string) bool { return strings.Contains(w, want) }) {
		t.Errorf("a plan warns %q", r.Notes().Warnings)
	}
	for range 2 {
		if out := c.applyKeep(t); strings.Count(out, want) != 1 {
			t.Errorf("an apply says\n%s", out)
		}
	}
	if len(f.log) > 0 || f.mounts["/srv/vms"] == nil || f.fstab() != fstab || len(c.storageRecord(t, storageClient, "c1")) != 1 {
		t.Errorf("the client did %v, has %v and\n%s", f.log, f.mounts, f.fstab())
	}
	// It ends when the user unmounted it and took the line out.
	delete(f.mounts, "/srv/vms")
	copied, err := os.ReadFile(filepath.Join(c.plan.BaseDir(), ".norca-deployer", "nodes-eu.json"))
	if err != nil {
		t.Fatal(err)
	}
	f.setFile(disks.FstabPath, "UUID=1 / ext4 defaults 0 1\n")
	if out := c.applyKeep(t); strings.Contains(out, want) || len(c.storageRecord(t, storageClient, "c1")) != 0 {
		t.Errorf("the record is %+v, and the apply says\n%s", c.storageRecord(t, storageClient, "c1"), out)
	}
	if err := os.WriteFile(filepath.Join(c.plan.BaseDir(), ".norca-deployer", "nodes-eu.json"), copied, 0o600); err != nil {
		t.Fatal(err)
	}
	f.setFile(disks.FstabPath, fstab)

	// It comes back as it was.
	f.mounts["/srv/vms"] = f.disks[1]
	c.plan.Storage = append(c.plan.Storage, config.StorageConfig{Name: "vms", Hosts: []string{"c1"}, Device: f.disks[1].link, Filesystem: "xfs", Mount: "/srv/vms"})
	c.applyKeep(t)
	if len(f.log) > 0 {
		t.Errorf("the client did %v", f.log)
	}
}

// A limited apply takes only the disks of its nodes. It compares them with those of
// the servers that it reads, and with what the last apply noted of the others.
func TestApply_StorageLimited(t *testing.T) {
	c, nodes := newStorageCluster(t)
	c.plan.Storage[1].Hosts = nil // no node has it for now
	c.plan.Storage = c.plan.Storage[:1]
	c.plan.Inventory.Clients[0].StorageDevices = nil
	c.apply(t)
	for _, f := range nodes {
		f.log = nil
	}
	c.plan.Storage = append(c.plan.Storage, config.StorageConfig{Name: "vms", Hosts: []string{"c1", "c2"}, Filesystem: "xfs", Mount: "/srv/vms"})
	c.plan.Inventory.Clients[0].StorageDevices = map[string]string{"vms": byID + "data-10.0.0.4"}
	c.plan.Inventory.Clients[1].StorageDevices = map[string]string{"vms": byID + "data-10.0.0.5"}
	c.plan.Inventory.Clients[0].PathOverrides = nil

	nodes[storageClient].disks[1].serial = "sys-10.0.0.5"
	res := c.limitedApply(t, nil, "c1")
	if res.err == nil || !strings.Contains(res.err.Error(), "the node c2 sees the disk") || !strings.Contains(res.err.Error(), "did not read that node") {
		t.Fatalf("a disk of a node outside the run: %v", res.err)
	}
	nodes[storageClient].disks[1].serial = "data-10.0.0.4"
	if res = c.limitedApply(t, nil, "c1"); res.err != nil || strings.Contains(res.out, "nobody knows the disks") {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if !slices.Equal(nodes[storageClient].log, []string{"format", "mount"}) || len(nodes[storageOther].log) > 0 || len(nodes[storageServer].log) > 0 {
		t.Errorf("the nodes did %v, %v and %v", nodes[storageClient].log, nodes[storageOther].log, nodes[storageServer].log)
	}

	// A node whose disks nobody knows is named.
	c.changeInstalled(t, func(inst *state.Installed) { inst.Nodes["c1"].Disks = nil })
	if res = c.limitedApply(t, nil, "c2"); res.err != nil || !strings.Contains(res.out, "nobody knows the disks of c1") {
		t.Errorf("%v\n%s", res.err, res.out)
	}
}

// A file system that is mounted already has a directory below that nobody locked. The
// apply locks it, and a plan and a status say so, or why it cannot.
func TestStorage_LocksBelowAMount(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *fakeDisks)
		locks  bool
		warns  string
	}{
		"open":           {locks: true},
		"files below it": {change: func(f *fakeDisks) { f.full["/srv/vms"] = "old" }, warns: "has files below the mount (old)"},
		"nobody can say": {change: func(f *fakeDisks) { f.fail = "unshare" }, warns: "nobody can say whether the directory /srv/vms below the mount is locked"},
	} {
		t.Run(name, func(t *testing.T) {
			c, nodes := newStorageCluster(t)
			c.apply(t)
			f := nodes[storageClient]
			delete(f.locked, "/srv/vms")
			if tc.change != nil {
				tc.change(f)
			}
			const lock = "storage[vms]: locks the directory below the mount /srv/vms"
			r := c.runner()
			ps, err := c.previewWith(t, r)
			if err != nil {
				t.Fatal(err)
			}
			locks := slices.ContainsFunc(ps, func(n NodePlan) bool { return slices.Contains(changedNames(n), lock) })
			warns := slices.ContainsFunc(r.Notes().Warnings, func(w string) bool { return strings.Contains(w, "storage[vms]") })
			if locks != tc.locks || warns != (tc.warns != "") || !strings.Contains(strings.Join(r.Notes().Warnings, "\n"), tc.warns) {
				t.Errorf("a plan locks: %t, and warns %q", locks, r.Notes().Warnings)
			}
			out := c.applyKeep(t)
			if f.locked["/srv/vms"] != tc.locks || strings.Contains(out, "[WARN] [10.0.0.4] storage[vms]") != (tc.warns != "") || !strings.Contains(out, tc.warns) {
				t.Errorf("locked %v\n%s", f.locked, out)
			}
		})
	}
}

// The disks of all nodes that a run read are in the list before the first change, also
// those of nodes without storage and of a run that fails: a later limited run
// compares with them.
func TestApply_StorageNotesTheDisks(t *testing.T) {
	c, nodes := newStorageCluster(t)
	entries, node := c.plan.Storage, &c.plan.Inventory.Clients[0]
	devices, paths := node.StorageDevices, node.PathOverrides
	c.plan.Storage, node.StorageDevices, node.PathOverrides = nil, nil, nil
	c.apply(t)
	for key, e := range c.installed(t).Nodes {
		if len(e.Disks) > 0 {
			t.Fatalf("%s: a plan without storage read the disks %+v", key, e.Disks)
		}
	}
	c.plan.Storage, node.StorageDevices, node.PathOverrides = entries, devices, paths
	nodes[storageServer].fail = "format"
	c.applyFails(t, "mkfs failed")
	for key, e := range c.installed(t).Nodes {
		if len(e.Disks) != 2 {
			t.Errorf("%s: the list has the disks %+v", key, e.Disks)
		}
	}
}

// A copy of a disk has another serial number. Its file system is known by the UUID,
// also from a node that the run did not read.
func TestApply_StorageCopyOnAnotherNode(t *testing.T) {
	c, nodes := newStorageCluster(t)
	c.apply(t)
	have, of := nodes[storageClient].disks[1], nodes[storageOther].disks[1]
	of.uuid, of.fs = have.uuid, have.fs
	c.plan.Storage = append(c.plan.Storage, config.StorageConfig{Name: "copy", Hosts: []string{"c2"}, Device: of.link, Filesystem: "xfs", Mount: "/srv/copy", Adopt: true})
	const want = "is also storage[vms] of the node c1"
	if res := c.limitedApply(t, nil, "c2"); res.err == nil || !strings.Contains(res.err.Error(), want) {
		t.Errorf("a limited apply: %v", res.err)
	}
	c.applyFails(t, want)
	if nodes[storageOther].mounts["/srv/copy"] != nil {
		t.Error("it is mounted")
	}
}

// Two people apply at the same time from two computers. The one who comes later does
// not write over the record of the first one, whose file system may have data already.
func TestApply_StorageTwoOperators(t *testing.T) {
	c, nodes := newStorageCluster(t)
	f, server := nodes[storageClient], nodes[storageServer]
	first := disks.Entry{Name: "vms", Device: f.disks[1].link, UUID: "u-first", Filesystem: "xfs", Mount: "/srv/vms", Formatted: true}
	other := disks.Entry{Name: "more", Device: f.disks[0].link, UUID: "u-more", Filesystem: "xfs", Mount: "/srv/more", Formatted: true}
	theirs := disks.Record{Entries: []disks.Entry{first, other}}
	// It happens after the checks of this run and before it writes to the client.
	c.hosts[storageServer].before = func(string) {
		server.mu.Lock()
		defer server.mu.Unlock()
		if _, ok := f.h.file(disks.RecordPath); len(server.formats) == 0 || ok {
			return
		}
		f.mu.Lock()
		f.disks[1].uuid, f.disks[1].fs = first.UUID, "xfs"
		f.mu.Unlock()
		f.setFile(disks.RecordPath, theirs.Text())
	}
	c.applyFails(t, "another apply changed the record")
	if data, _ := f.h.file(disks.RecordPath); string(data) != theirs.Text() || len(f.formats) > 0 || len(f.log) > 0 {
		t.Errorf("the client did %v, and the record is\n%s", f.log, data)
	}
	c.applyKeep(t)
	if f.mounts["/srv/vms"] != f.disks[1] || len(f.formats) > 0 {
		t.Errorf("mounted %v, formatted %v", f.mounts, f.formats)
	}
	if rec := c.storageRecord(t, storageClient, "c1"); len(rec) == 0 || rec[0] != first {
		t.Errorf("the record is %+v", rec)
	}
}

// The record beside the plan comes before the one on the node: it is left when a
// node is lost right after a format.
func TestApply_StorageListComesFirst(t *testing.T) {
	c, nodes := newStorageCluster(t)
	f, formatted := nodes[storageClient], []bool{}
	f.onRecord = func() {
		list := c.installed(t).Nodes["c1"]
		if list == nil || len(list.Storage) != 1 || list.Storage[0].UUID == "" {
			t.Errorf("the list has %+v", list)
			return
		}
		formatted = append(formatted, list.Storage[0].Formatted)
	}
	c.apply(t)
	if !slices.Equal(formatted, []bool{false, true}) {
		t.Errorf("before the record of the node the list said %v", formatted)
	}

	c, nodes = newStorageCluster(t)
	nodes[storageClient].fail = "record"
	c.applyFails(t, "the record cannot be written")
	if len(nodes[storageClient].log) > 0 {
		t.Errorf("without a record the client did %v", nodes[storageClient].log)
	}
}

// Nobody can compare a disk with those of a node that was not read. Then a run of
// all nodes takes no disk, and a limited one takes over no file system.
func TestApply_StorageUnknownNodes(t *testing.T) {
	adopt := func(c *readCluster, nodes map[string]*fakeDisks) {
		c.plan.Storage[1].Adopt = true
		nodes[storageClient].disks[1].uuid, nodes[storageClient].disks[1].fs = "u1", "xfs"
	}
	// c2 is in the plan, and every apply left it out.
	installed := func(t *testing.T) (*readCluster, map[string]*fakeDisks) {
		c, nodes := newStorageCluster(t)
		entries, devices, paths := c.plan.Storage, c.plan.Inventory.Clients[0].StorageDevices, c.plan.Inventory.Clients[0].PathOverrides
		c.plan.Storage, c.plan.Inventory.Clients[0].StorageDevices, c.plan.Inventory.Clients[0].PathOverrides = entries[:1], nil, nil
		c.apply(t)
		c.changeInstalled(t, func(inst *state.Installed) { delete(inst.Nodes, "c2") })
		c.plan.Storage, c.plan.Inventory.Clients[0].StorageDevices, c.plan.Inventory.Clients[0].PathOverrides = entries, devices, paths
		return c, nodes
	}
	for name, tc := range map[string]struct {
		change func(c *readCluster, nodes map[string]*fakeDisks)
		limit  []string
		want   string // of the error
		warns  string
	}{
		"a client whose record is broken": {
			change: func(_ *readCluster, n map[string]*fakeDisks) { n[storageOther].setFile(disks.RecordPath, "{") },
			want:   "c2 (the record of the file systems",
		},
		"a client whose disks cannot be read": {
			change: func(_ *readCluster, n map[string]*fakeDisks) { n[storageOther].fail = "read" },
			want:   "c2 (the disks of the node cannot be read",
		},
		"a client that does not answer": {
			change: func(c *readCluster, _ map[string]*fakeDisks) { delete(c.hosts, storageOther) },
			want:   "c2 (no apply has read its disks)",
		},
		"left out, and never installed": {limit: []string{"c1"}, warns: "nobody knows the disks of c2 (no apply has read its disks)"},
		"left out, never installed, and one to take over": {
			change: adopt, limit: []string{"c1"}, want: "A second node that mounts the file system destroys it",
		},
		"nothing is taken": {
			change: func(c *readCluster, n map[string]*fakeDisks) {
				c.plan.Storage = c.plan.Storage[:1]
				c.plan.Inventory.Clients[0].StorageDevices, c.plan.Inventory.Clients[0].PathOverrides = nil, nil
			}, limit: []string{"c1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, nodes := installed(t)
			for _, f := range nodes {
				f.log = nil
			}
			if tc.change != nil {
				tc.change(c, nodes)
			}
			before := map[string]int{}
			for host, h := range c.hosts {
				before[host] = h.writes
			}
			res := c.limitedApply(t, nil, tc.limit...)
			if tc.want == "" {
				if res.err != nil || strings.Contains(res.out, "nobody knows the disks") != (tc.warns != "") || !strings.Contains(res.out, tc.warns) {
					t.Errorf("%v\n%s", res.err, res.out)
				}
				return
			}
			if res.err == nil || !strings.Contains(res.err.Error(), tc.want) || !strings.Contains(res.err.Error(), "no disk was changed") {
				t.Errorf("want an error with %q, got %v", tc.want, res.err)
			}
			for host, h := range c.hosts {
				if len(nodes[host].log) > 0 || h.writes != before[host] {
					t.Errorf("%s: %v, %d writes", host, nodes[host].log, h.writes-before[host])
				}
			}
			// A plan says the same.
			r := c.runner()
			if len(tc.limit) > 0 {
				r.Selection = selected(t, c.plan, tc.limit...)
				r.AcceptRelease = true
			}
			if _, err := c.previewWith(t, r); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(r.Notes().Refusals, func(f Refusal) bool { return strings.Contains(f.Reason, tc.want) }) {
				t.Errorf("a plan does not say it: %+v", r.Notes().Refusals)
			}
			if len(tc.limit) > 0 {
				return
			}
			rep, err := c.runner().Status(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range rep.Nodes {
				if l.Name == "c1" && (l.Level != LevelError || !strings.Contains(l.Detail, "storage[vms]: an apply refuses it: ") || !strings.Contains(l.Detail, tc.want) || strings.Contains(l.Detail, "FORMATS")) {
					t.Errorf("the status says %+v", l)
				}
			}
		})
	}

	// The rest of the cluster goes on when no disk is taken.
	c, nodes := newStorageCluster(t)
	c.apply(t)
	nodes[storageOther].setFile(disks.RecordPath, "{")
	c.applyFails(t, "client node provisioning failed")
}

// A failed format leaves the record, and the disk decides what comes next.
func TestApply_StorageFormatFails(t *testing.T) {
	c, nodes := newStorageCluster(t)
	f := nodes[storageClient]
	f.fail = "format"
	c.applyFails(t, "mkfs failed")
	if rec := c.storageRecord(t, storageClient, "c1"); len(rec) != 1 || rec[0].Formatted || f.mounts["/srv/vms"] != nil || strings.Contains(f.fstab(), "norca") {
		t.Errorf("the record is %+v, mounted %v, fstab\n%s", rec, f.mounts, f.fstab())
	}
	uuid := c.storageRecord(t, storageClient, "c1")[0].UUID
	f.fail = ""
	c.applyKeep(t)
	if f.disks[1].uuid != uuid {
		t.Errorf("the UUID is %s, and the first run chose %s", f.disks[1].uuid, uuid)
	}
}

func TestReadStorage_ConnectionLost(t *testing.T) {
	c, nodes := newStorageCluster(t)
	answerFirst(c.hosts[storageClient], func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "# storage: read the disks") {
			return "", errors.New("connection lost"), true
		}
		return "", nil, false
	})
	c.applyFails(t, "the disks of the node cannot be read")
	if len(nodes[storageClient].log) > 0 {
		t.Errorf("the client did %v", nodes[storageClient].log)
	}
}

// A node that leaves gets its file systems unmounted before anything is
// deleted, also with purge_data. The data on them is never deleted.
func TestDecommission_Storage(t *testing.T) {
	const mount = "/srv/vms"
	start := func(t *testing.T) (*readCluster, *fakeDisks) {
		c, f := leavingCluster(t, leavingC2, "{hostname: c2, purge_data: true}")
		f.applies = true
		h := c.hosts["10.0.0.5"]
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.HasPrefix(cmd, "# apply: norca service removed\n") {
				h.remove(service.UnitPath)
			}
			return "", nil, false
		})
		d := withDisks(h, "data")
		d.disks[0].uuid, d.disks[0].fs = "u-1", "xfs"
		d.mounts[mount] = d.disks[0]
		e := disks.Entry{Name: "vms", Device: byID + "data", UUID: "u-1", Filesystem: "xfs", Mount: mount, Formatted: true}
		rec := disks.Record{Entries: []disks.Entry{e}}
		d.setFile(disks.RecordPath, rec.Text())
		text, err := disks.Fstab("", rec.Entries, true)
		if err != nil {
			t.Fatal(err)
		}
		d.setFile(disks.FstabPath, text)
		c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c2"].Storage = rec.Entries })
		return c, d
	}
	lose := map[string]func(t *testing.T, c *readCluster, d *fakeDisks){
		"both records":          func(*testing.T, *readCluster, *fakeDisks) {},
		"no record on the node": func(_ *testing.T, _ *readCluster, d *fakeDisks) { d.h.remove(disks.RecordPath) },
		"only the lines in fstab": func(t *testing.T, c *readCluster, d *fakeDisks) {
			d.h.remove(disks.RecordPath)
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c2"].Storage = nil })
		},
	}
	lose["only the list"] = func(_ *testing.T, _ *readCluster, d *fakeDisks) {
		d.h.remove(disks.RecordPath)
		d.setFile(disks.FstabPath, "")
	}
	for name, change := range lose {
		t.Run(name, func(t *testing.T) {
			c, d := start(t)
			change(t, c, d)
			d.fail = "umount"
			c.applyFails(t, mount+" cannot be unmounted")
			if c.installed(t).Nodes["c2"] == nil {
				t.Fatal("the node is out of the list, and its removal failed")
			}
			d.fail = ""
			c.applyKeep(t)
			if d.mounts[mount] != nil || d.disks[0].uuid != "u-1" || c.installed(t).Nodes["c2"] != nil {
				t.Errorf("mounted %v, the disk %+v", d.mounts, d.disks[0])
			}
			if len(d.log) > 0 {
				t.Errorf("the node did %v", d.log)
			}
		})
	}

	script := linuxUninstallScript(&storage.ResolvedPaths{Platform: "linux", BinDir: "/b", ConfigDir: "/c", TLSDir: "/c/tls", DataDir: mount + "/data", LogDir: "/l", AppsDir: "/a"},
		true, "", []disks.Entry{{UUID: "u-1", Mount: mount}})
	umount := strings.Index(script, "\nstorage_leaves '"+mount+"' 'u-1'\n")
	for _, first := range []string{"\nrm -f '/b/norca'", "\ndelete_dir 'u-1' '" + mount + "/data' ''\n", "\ndelete_dir 'u-1' '/var/lib/norca-deployer' '" + firewall.FirewalldRecord + "'\n", "\nstorage_clear 'u-1' '" + mount + "/data'\n"} {
		if i := strings.Index(script, first); umount < 0 || i < umount {
			t.Errorf("%q is at %d, and the unmount at %d", first, i, umount)
		}
	}
	preview := linuxUninstallPreview(&storage.ResolvedPaths{DataDir: mount + "/data", LogDir: "/l"}, true, false, []disks.Entry{{UUID: "u-1", Mount: mount}})
	if strings.Contains(preview, "'"+mount+"/data'") || !strings.Contains(preview, "'/l'") || !strings.Contains(preview, "log '"+mount+" is unmounted: ") {
		t.Errorf("the preview:\n%s", preview)
	}
}

// The deployer does not forget a file system as long as it is mounted, or as nobody
// can say so: a decommission would delete what is on it. The plan can have another
// file system for the node, or none for any node.
func TestApply_StorageStillMounted(t *testing.T) {
	for name, without := range map[string]bool{"another one in the plan": false, "none in the plan": true} {
		t.Run(name, func(t *testing.T) {
			c, nodes := newStorageCluster(t)
			c.apply(t)
			f := nodes[storageClient]
			before := c.storageRecord(t, storageClient, "c1")
			vms := c.plan.Storage[1]
			vms.Name, vms.Mount, vms.Device = "more", "/srv/more", f.disks[0].link
			c.plan.Storage = append(c.plan.Storage[:1:1], vms)
			if c.plan.Inventory.Clients[0].StorageDevices = nil; without {
				c.plan.Storage = nil
			}
			f.setFile(disks.FstabPath, "UUID=1 / ext4 defaults 0 1\n")

			held := func(want string) {
				t.Helper()
				out := c.applyKeep(t)
				if strings.Count(out, want) != 1 || !strings.Contains(out, "[WARN] [10.0.0.4] "+storageLeft+", and its line is gone from /etc/fstab, but ") {
					t.Errorf("an apply says\n%s", out)
				}
				// The user took the line out, and it stays out.
				if rec := c.storageRecord(t, storageClient, "c1"); disks.Find(rec, "vms") == nil || *disks.Find(rec, "vms") != before[0] || strings.Contains(f.fstab(), " /srv/vms ") {
					t.Errorf("the record is %+v, fstab\n%s", rec, f.fstab())
				}
				rep, err := c.runner().Status(t.Context(), "")
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(rep.Nodes, func(n StatusLine) bool { return strings.Contains(n.Detail, want) }) {
					t.Errorf("the status is %+v", rep.Nodes)
				}
			}
			held("is still mounted at /srv/vms")
			f.fail = "mounts"
			held("nobody can say whether")
			f.fail = "cut"
			held("nobody can say whether")
			f.fail = ""
			entries, err := c.runner().leavingStorage(c.hosts[storageClient], &config.DecommissionNode{Hostname: "c1"})
			if err != nil || disks.Find(entries, "vms") == nil {
				t.Errorf("a decommission knows %+v %v", entries, err)
			}
			delete(f.mounts, "/srv/vms")
			if out := c.applyKeep(t); strings.Contains(out, "storage[vms]") || disks.Find(c.storageRecord(t, storageClient, "c1"), "vms") != nil {
				t.Errorf("the record is %+v, and the apply says\n%s", c.storageRecord(t, storageClient, "c1"), out)
			}
		})
	}
}

// The record on the node and the list beside the plan can name different file systems. The one
// that is mounted can be in either of them, and neither goes as long as that is so.
func TestApply_StorageStillMountedTwoRecords(t *testing.T) {
	const other = "11111111-1111-4111-8111-111111111111"
	for name, inList := range map[string]bool{"in the list": true, "on the node": false} {
		t.Run(name, func(t *testing.T) {
			c, nodes := newStorageCluster(t)
			c.apply(t)
			f := nodes[storageClient]
			mounted := f.disks[1].uuid
			if inList {
				record, _ := f.h.file(disks.RecordPath)
				f.setFile(disks.RecordPath, strings.ReplaceAll(string(record), mounted, other))
			} else {
				c.changeInstalled(t, func(in *state.Installed) { disks.Find(in.Nodes["c1"].Storage, "vms").UUID = other })
			}
			// The run writes both records, because it makes another file system.
			more := c.plan.Storage[1]
			more.Name, more.Mount, more.Device = "more", "/srv/more", f.disks[0].link
			c.plan.Storage = append(c.plan.Storage[:1:1], more)
			c.plan.Inventory.Clients[0].StorageDevices = nil
			f.setFile(disks.FstabPath, "UUID=1 / ext4 defaults 0 1\n")
			knows := func() bool {
				r := c.runner()
				r.installed = c.installed(t)
				entries, err := r.leavingStorage(c.hosts[storageClient], &config.DecommissionNode{Hostname: "c1"})
				if err != nil {
					t.Fatal(err)
				}
				return slices.ContainsFunc(entries, func(e disks.Entry) bool { return e.Name == "vms" && e.UUID == mounted })
			}
			for range 2 {
				out := c.applyKeep(t)
				if want := "the file system " + mounted + " is still mounted at /srv/vms"; !strings.Contains(out, want) || !knows() {
					t.Errorf("a decommission knows it: %t, and the apply says\n%s", knows(), out)
				}
				if strings.Contains(f.fstab(), " /srv/vms ") {
					t.Errorf("fstab\n%s", f.fstab())
				}
			}
			f.fail = "mounts"
			if out := c.applyKeep(t); !strings.Contains(out, "nobody can say whether") || !knows() {
				t.Errorf("a decommission knows it: %t, and the apply says\n%s", knows(), out)
			}
			f.fail = ""
			delete(f.mounts, "/srv/vms")
			if out := c.applyKeep(t); strings.Contains(out, "storage[vms]") || knows() {
				t.Errorf("a decommission knows it: %t, and the apply says\n%s", knows(), out)
			}
		})
	}
}

// Another name takes over the file system of an entry with two records.
func TestSaveStorage_EntryTakenOver(t *testing.T) {
	c, nodes := newStorageCluster(t)
	c.apply(t)
	f := nodes[storageClient]
	c.changeInstalled(t, func(in *state.Installed) { disks.Find(in.Nodes["c1"].Storage, "vms").UUID = "u-2" })
	f.setFile(disks.FstabPath, "UUID=1 / ext4 defaults 0 1\n")
	delete(f.mounts, "/srv/vms")
	f.fail = "mounts"
	more := c.plan.Storage[1]
	more.Name, more.Mount, more.Device, more.Adopt = "more", "/srv/more", f.disks[1].link, true
	c.plan.Storage = append(c.plan.Storage[:1:1], more)
	c.plan.Inventory.Clients[0].StorageDevices = nil
	c.applyKeep(t)
	if rec := c.storageRecord(t, storageClient, "c1"); len(rec) != 1 || rec[0].Name != "more" {
		t.Errorf("the record is %+v", rec)
	}
}

// If only one of the two has a line in fstab, the entry is this one, and the line stays.
func TestForget_LineOfTheList(t *testing.T) {
	node := disks.Entry{Name: "one", UUID: "u-1", Mount: "/srv/one", Filesystem: "xfs", Formatted: true}
	list := node
	list.UUID = "u-2"
	text, err := disks.Fstab("", []disks.Entry{list}, true)
	if err != nil {
		t.Fatal(err)
	}
	s := &nodeStorage{fstab: text, facts: &disks.Facts{Systemd: true}}
	s.known.Entries, s.known.Conflicts = disks.Merge([]disks.Entry{node}, []disks.Entry{list})
	s.forget(&config.DeploymentPlan{}, &target{node: &config.NodeConfig{Host: "10.0.0.1"}}, func([]string) (map[string][]string, error) {
		return nil, errors.New("nobody has to ask")
	})
	if got, err := s.fstabWith(s.known.Entries); err != nil || got != text || len(s.held) > 0 || s.forgets {
		t.Errorf("%v %+v, fstab\n%s", err, s, got)
	}
}

// Only the entry whose line is gone is forgotten.
func TestForget(t *testing.T) {
	one := disks.Entry{Name: "one", UUID: "u-1", Mount: "/srv/one", Filesystem: "xfs", Formatted: true}
	two := disks.Entry{Name: "two", UUID: "u-2", Mount: "/srv/two", Filesystem: "xfs", Formatted: true}
	text, err := disks.Fstab("", []disks.Entry{two}, true)
	if err != nil {
		t.Fatal(err)
	}
	s := &nodeStorage{known: disks.Known{Entries: []disks.Entry{one, two}}, fstab: text}
	s.forget(&config.DeploymentPlan{}, &target{node: &config.NodeConfig{Host: "10.0.0.1"}}, func(uuids []string) (map[string][]string, error) {
		if !slices.Equal(uuids, []string{"u-1"}) {
			t.Errorf("asked for %v", uuids)
		}
		return nil, nil
	})
	if !slices.Equal(s.known.Entries, []disks.Entry{two}) || !s.forgets {
		t.Errorf("known: %+v", s.known.Entries)
	}
}

func TestOnStorage(t *testing.T) {
	entries := []disks.Entry{{Mount: "/srv/vms"}}
	for dir, want := range map[string]bool{"/srv/vms": true, "/srv/vms/data": true, "/srv/vms2": false, "/srv": false} {
		if got := onStorage(dir, entries); got != want {
			t.Errorf("%s: %t", dir, got)
		}
	}
}

// unsureConn is a connection that cannot say whether a file is there.
type unsureConn struct{ connector.Connector }

func (unsureConn) FileExists(string) (bool, error) { return false, errors.New("connection lost") }

// A table that was not read must not look like an empty one: the deployer would
// write one without the lines of the user.
func TestReadFstab_ConnectionLost(t *testing.T) {
	if text, err := disks.ReadFstab(unsureConn{}); err == nil {
		t.Errorf("no error, and the text %q", text)
	}
}

// What somebody writes into fstab while the apply prepares the servers stays.
func TestApply_StorageFstabChanges(t *testing.T) {
	c, nodes := newStorageCluster(t)
	f, server := nodes[storageClient], nodes[storageServer]
	c.hosts[storageServer].before = func(string) {
		server.mu.Lock()
		defer server.mu.Unlock()
		if len(server.formats) > 0 && strings.HasPrefix(f.fstab(), "UUID=1 ") {
			f.setFile(disks.FstabPath, "UUID=2 /home ext4 defaults 0 1\n")
		}
	}
	c.apply(t)
	if text := f.fstab(); !strings.HasPrefix(text, "UUID=2 /home ") || !strings.Contains(text, " /srv/vms ") {
		t.Errorf("fstab:\n%s", text)
	}
}

// An entry with another name is no entry that is gone.
func TestPreview_StorageRenamed(t *testing.T) {
	c, _ := newStorageCluster(t)
	c.apply(t)
	c.plan.Storage[1].Name, c.plan.Storage[1].Adopt = "machines", true
	c.plan.Inventory.Clients[0].StorageDevices = map[string]string{"machines": byID + "data-10.0.0.4"}
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(r.Notes().Warnings, "\n"); strings.Contains(w, "no entry of storage selects") {
		t.Errorf("a plan warns\n%s", w)
	}
	c.applyKeep(t)
	if rec := c.storageRecord(t, storageClient, "c1"); len(rec) != 1 || rec[0].Name != "machines" {
		t.Errorf("the record is %+v", rec)
	}
}

// A disk moves to another node with its file system, once the plan does not
// have it on the first one any more.
func TestApply_StorageMoves(t *testing.T) {
	c, nodes := newStorageCluster(t)
	c.apply(t)
	from, to := nodes[storageClient], nodes[storageOther]
	disk := from.disks[1]
	clear(from.mounts)
	from.disks, to.disks = from.disks[:1], append(to.disks, disk)
	c.plan.Storage[1].Adopt = true

	c.plan.Storage[1].Hosts = []string{"c1", "c2"}
	c.plan.Inventory.Clients[1].StorageDevices = map[string]string{"vms": disk.link}
	c.applyFails(t, "is also storage[vms] of the node c1")

	c.plan.Storage[1].Hosts = []string{"c2"}
	c.plan.Inventory.Clients[0].StorageDevices, c.plan.Inventory.Clients[0].PathOverrides = nil, nil
	c.applyKeep(t)
	if to.mounts["/srv/vms"] != disk || len(to.formats) > 0 {
		t.Errorf("mounted %v, formatted %v", to.mounts, to.formats)
	}
}

// A plan names the disk of a file system that is taken over, mounted or not. The
// apply does not format it.
func TestStorage_Adopt(t *testing.T) {
	for name, mounted := range map[string]bool{"mounted": true, "not mounted": false} {
		t.Run(name, func(t *testing.T) {
			c, nodes := newStorageCluster(t)
			f := nodes[storageClient]
			d := f.disks[1]
			d.uuid, d.fs = "u1", "xfs"
			if mounted {
				f.mounts["/srv/vms"] = d
			}
			c.plan.Storage[1].Adopt = true
			var names []string
			for _, n := range c.preview(t) {
				if n.Host == storageClient {
					names = changedNames(n)
				}
			}
			want := "storage[vms]: takes over the file system u1 (xfs) on /dev/disk/by-id/data-10.0.0.4 (ACME Disk, 2 TB, serial number data-10.0.0.4, now /dev/sdc) at /srv/vms"
			if !slices.Contains(names, want) || len(f.log) > 0 {
				t.Errorf("the plan says\n%s\nand did %v", strings.Join(names, "\n"), f.log)
			}
			c.apply(t)
			rec := c.storageRecord(t, storageClient, "c1")
			if len(f.formats) > 0 || f.mounts["/srv/vms"] != d || len(rec) != 1 || rec[0].UUID != "u1" || !rec[0].Adopted || !strings.Contains(f.fstab(), "UUID=u1 /srv/vms xfs ") {
				t.Errorf("formatted %v, mounted %v, record %+v, fstab\n%s", f.formats, f.mounts, rec, f.fstab())
			}
			for _, n := range c.preview(t) {
				if got := counted(n); len(got) > 0 {
					t.Errorf("a plan after the apply: %s %v", n.Host, got)
				}
			}
		})
	}
}

func TestStorage_AdoptWithoutLsblk(t *testing.T) {
	c, nodes := newStorageCluster(t)
	f := nodes[storageClient]
	d := f.disks[1]
	d.uuid, d.fs, f.mounts["/srv/vms"], f.missing = "u1", "xfs", d, []string{"lsblk"}
	c.plan.Storage[1].Adopt = true
	var names []string
	for _, n := range c.preview(t) {
		if n.Host == storageClient {
			names = changedNames(n)
		}
	}
	if len(names) < 2 || !strings.Contains(names[0], "installs the packages util-linux") || !strings.Contains(names[1], "takes over its file system") {
		t.Errorf("the plan says %q", names)
	}
	c.applyKeep(t)
	if rec := c.storageRecord(t, storageClient, "c1"); len(rec) != 1 || rec[0].UUID != "u1" || !rec[0].Adopted || !slices.Contains(f.log, "install") || len(f.formats) > 0 {
		t.Errorf("did %v, the record is %+v", f.log, rec)
	}
}

// A machine that was set up again under another name has the disks that the list
// notes for its old one. It is not a second node.
func TestApply_StorageSameMachine(t *testing.T) {
	c, nodes := newStorageCluster(t)
	entries := c.plan.Storage
	c.plan.Storage, c.plan.Inventory.Clients[0].StorageDevices = entries[:1], nil
	c.apply(t)
	c.changeList(t, func(list map[string]*state.InstalledNode) {
		old := *list["c1"]
		old.Node.Hostname, old.ClientID = "old", "another"
		if len(old.Disks) == 0 {
			t.Fatal("the list has no disks")
		}
		list["old"] = &old
	})
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "old", Unreachable: true}}
	c.plan.Storage = append(entries[:1:1], config.StorageConfig{Name: "more", Hosts: []string{"c1"}, Device: byID + "sys-10.0.0.4", Filesystem: "xfs", Mount: "/srv/more"})
	for _, n := range c.preview(t) {
		if n.Error != "" {
			t.Errorf("%s: %s", n.Host, n.Error)
		}
	}
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil || len(r.Notes().Refusals) > 0 {
		t.Errorf("%v, refused: %+v", err, r.Notes().Refusals)
	}
	// A machine that is gone for good has no disks that somebody has to know.
	c.changeList(t, func(list map[string]*state.InstalledNode) { list["old"].Disks, list["old"].Node.Host = nil, "10.0.0.9" })
	r = c.runner()
	if _, err := c.previewWith(t, r); err != nil || len(r.Notes().Refusals) > 0 {
		t.Errorf("%v, refused: %+v", err, r.Notes().Refusals)
	}
	if len(nodes[storageClient].formats) > 0 {
		t.Errorf("a plan formatted %v", nodes[storageClient].formats)
	}
}
