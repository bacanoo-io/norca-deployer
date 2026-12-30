// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	dataDir = "/var/lib/norca"
	// restoreDisks puts the data of all nodes on disks of their own.
	restoreDisks = "storage:\n  - {name: data, mount: " + dataDir + "}\n"
	oldUUID      = "11111111-aaaa-bbbb-cccc-222222222222" // of the disk of a server
)

// newLostDisks are the machines of a region with file systems: the servers have empty disks, and
// the client that survived has its own.
func newLostDisks(t *testing.T) (*lostCluster, map[string]*fakeDisks) {
	t.Helper()
	plan := restorePlan + restoreDisks
	for _, n := range []string{"1", "2", "3", "4"} {
		plan = strings.Replace(plan, "{host: 10.0.0."+n+",", "{host: 10.0.0."+n+", storage_devices: {data: /dev/disk/by-id/data-"+n+"},", 1)
	}
	c := newLostCluster(t, plan)
	nodes := map[string]*fakeDisks{}
	for host, h := range c.hosts {
		f := withDisks(h, "data-"+host[len(host)-1:])
		f.setFile(disks.FstabPath, "UUID=1 / ext4 defaults 0 1\n")
		nodes[host] = f
	}
	c.hasDisk(nodes["10.0.0.4"], "44444444-aaaa-bbbb-cccc-222222222222", true)
	return c, nodes
}

// hasDisk gives the disk of a node a file system that an earlier apply made.
func (c *lostCluster) hasDisk(f *fakeDisks, uuid string, mounted bool) {
	c.t.Helper()
	d := f.disks[0]
	d.uuid, d.fs = uuid, "xfs"
	rec := disks.Record{Entries: []disks.Entry{{Name: "data", Device: d.link, UUID: uuid, Filesystem: "xfs", Mount: dataDir, Formatted: true}}}
	f.setFile(disks.RecordPath, rec.Text())
	if f.locked[dataDir] = true; mounted {
		f.mounts[dataDir] = d
	}
	text, err := disks.Fstab("UUID=1 / ext4 defaults 0 1\n", rec.Entries, true)
	if err != nil {
		c.t.Fatal(err)
	}
	f.setFile(disks.FstabPath, text)
}

// notes writes a server with its file systems into the list beside the plan.
func (c *lostCluster) notes(key string, entries ...disks.Entry) {
	c.t.Helper()
	inst, err := c.store().LoadInstalled("eu")
	if err != nil {
		c.t.Fatal(err)
	}
	for i := range c.plan.Inventory.Masters {
		if n := c.plan.Inventory.Masters[i]; config.NodeKey(&n) == key {
			inst.Nodes[key] = &state.InstalledNode{Node: n, Role: config.RoleMaster, Storage: entries}
		}
	}
	if err := c.store().SaveInstalled(inst); err != nil {
		c.t.Fatal(err)
	}
}

// The disks of new servers get their file systems before an agent starts, and the one of a client
// that survived stays as it is.
func TestRestore_Storage(t *testing.T) {
	c, nodes := newLostDisks(t)
	for host, f := range nodes {
		c.hosts[host].before = func(what string) {
			if strings.Contains(what, "systemctl restart norca") && f.mounts[dataDir] == nil {
				t.Errorf("%s: the agent starts before the mount", host)
			}
		}
	}
	nodes["10.0.0.2"].missing = []string{"mkfs.xfs"}
	if res := c.restore(nil); res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
	for host, f := range nodes {
		want := 1
		if host == "10.0.0.4" {
			want = 0
		}
		if len(f.formats) != want || f.mounts[dataDir] == nil {
			t.Errorf("%s: formatted %v, mounted %v", host, f.formats, f.mounts)
		}
	}
	if e := c.installed(t).Nodes["s1"]; e == nil || len(e.Storage) != 1 || !e.Storage[0].Formatted {
		t.Errorf("the list does not know the file system: %+v", e)
	}
	for _, f := range nodes {
		f.log = nil
	}
	if err := c.applyNow(); err != nil {
		t.Errorf("the next apply: %v", err)
	}
	for host, f := range nodes {
		if len(f.log) > 0 {
			t.Errorf("%s: the next apply did %v", host, f.log)
		}
	}
}

// A server whose file system is not mounted is no empty server.
func TestRestore_StorageNotMounted(t *testing.T) {
	for name, tt := range map[string]struct {
		set  func(*lostCluster, *fakeDisks)
		want string
	}{
		"of the deployer": {func(c *lostCluster, f *fakeDisks) { c.hasDisk(f, oldUUID, false) }, "is not mounted at " + dataDir},
		"no entry in the plan": {func(c *lostCluster, f *fakeDisks) {
			c.hasDisk(f, oldUUID, false)
			c.plan.Storage = nil
		}, "is not mounted at " + dataDir},
		"only the list knows it": {func(c *lostCluster, f *fakeDisks) {
			c.hasDisk(f, oldUUID, false)
			c.hosts["10.0.0.2"].remove(disks.RecordPath)
			c.plan.Storage = nil
			c.hosts["10.0.0.2"].files["/dev/disk/by-uuid/"+oldUUID] = nil
			c.notes("s2", disks.Entry{Name: "data", Device: f.disks[0].link, UUID: oldUUID, Filesystem: "xfs", Mount: dataDir, Formatted: true})
		}, "is not mounted at " + dataDir},
		"no record": {func(_ *lostCluster, f *fakeDisks) { f.disks[0].uuid, f.disks[0].fs = oldUUID, "xfs" }, "is not mounted at " + dataDir},
		"known only with the packages": {func(c *lostCluster, f *fakeDisks) {
			f.missing = []string{"blkid"}
			c.hasDisk(f, oldUUID, false)
			c.hosts["10.0.0.2"].remove(disks.RecordPath)
			c.notes("s2", disks.Entry{Name: "data", Device: f.disks[0].link, UUID: oldUUID, Filesystem: "xfs", Mount: dataDir, Formatted: true})
		}, "is not mounted at " + dataDir},
	} {
		t.Run(name, func(t *testing.T) {
			c, nodes := newLostDisks(t)
			tt.set(c, nodes["10.0.0.2"])
			res := c.restore(nil)
			if res.err == nil || !strings.Contains(res.err.Error(), tt.want) || !strings.Contains(res.err.Error(), "s2: ") {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			if len(c.events) > 0 || len(nodes["10.0.0.1"].formats) > 0 {
				t.Errorf("events %q, formats %q", c.events, nodes["10.0.0.1"].formats)
			}
		})
	}
}

// A run that stops after a format goes on. What the preparation finds on a disk that it mounted
// itself stops the restore, before an agent starts with it.
func TestRestore_StorageGoesOn(t *testing.T) {
	c, nodes := newLostDisks(t)
	nodes["10.0.0.1"].fail = "mount"
	c.notes("s2") // of the machine that is gone
	if res := c.restore(nil); res.err == nil || len(nodes["10.0.0.1"].formats) != 1 {
		t.Fatalf("%v, formats %q", res.err, nodes["10.0.0.1"].formats)
	}
	if e := c.installed(t).Nodes["s2"]; len(e.Disks) != 1 || e.Disks[0].Serial != "data-2" {
		t.Errorf("the list does not know the disks of the new machine: %+v", e.Disks)
	}
	nodes["10.0.0.1"].fail = ""
	c.hosts["10.0.0.1"].before = func(string) {
		if h := c.hosts["10.0.0.1"]; nodes["10.0.0.1"].mounts[dataDir] != nil {
			h.dirs[dataDir+"/server/raft"] = true
		}
	}
	res := c.restore(nil)
	if res.err == nil || !strings.Contains(res.err.Error(), "s1 has the state of a cluster in "+dataDir+"/server/raft") || slices.Contains(c.events, "start 10.0.0.1 alone") {
		t.Fatalf("%v, events %q", res.err, c.events)
	}
	c.hosts["10.0.0.1"].before = nil
	delete(c.hosts["10.0.0.1"].dirs, dataDir+"/server/raft")
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
}

// The first server restarted without its disk. Its state is on the disk, so it did not lose it.
func TestRestore_StorageLater(t *testing.T) {
	c, nodes := newLostDisks(t)
	fails := true
	c.failCall = func([]string) error {
		if fails && c.agents["10.0.0.1"] != "" {
			return errors.New("the connection is lost")
		}
		return nil
	}
	if res := c.restore(nil); res.err == nil || c.unfinished().Begun != stepRestore {
		t.Fatalf("%v", res.err)
	}
	fails = false
	h, f := c.hosts["10.0.0.1"], nodes["10.0.0.1"]
	d := f.mounts[dataDir]
	delete(f.mounts, dataDir)
	delete(h.dirs, dataDir+"/server/raft")
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "s1: "+d.link+" is not mounted at "+dataDir) || c.unfinished().Begun != stepRestore {
		t.Fatalf("%v", res.err)
	}
	f.mounts[dataDir], h.dirs[dataDir+"/server/raft"] = d, true
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
}

// The list beside the plan knows the file system of a machine that is gone. The new machine has an
// empty disk, and an entry with another name formats it.
func TestRestore_StorageOfAGoneMachine(t *testing.T) {
	c, nodes := newLostDisks(t)
	c.notes("s2", disks.Entry{Name: "data", Device: byID + "data-2", UUID: oldUUID, Filesystem: "xfs", Mount: dataDir, Formatted: true})
	if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "give the entry another name") || len(c.events) > 0 {
		t.Fatalf("%v, events %q", res.err, c.events)
	}
	for i := range c.plan.Inventory.Masters {
		n := &c.plan.Inventory.Masters[i]
		n.StorageDevices = map[string]string{"data-new": n.StorageDevices["data"]}
	}
	e := c.plan.Storage[0]
	c.plan.Storage[0].Hosts = []string{"c1"}
	e.Name, e.Hosts = "data-new", []string{"s1", "s2", "s3"}
	c.plan.Storage = append(c.plan.Storage, e)
	if res := c.restore(nil); res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
	if got := c.installed(t).Nodes["s2"].Storage; len(got) != 1 || got[0].Name != "data-new" || len(nodes["10.0.0.4"].formats) > 0 {
		t.Errorf("%+v", got)
	}
}

// A disk with data is refused in step 1. An apply is no way on in a restore.
func TestRestore_StorageRefused(t *testing.T) {
	c, nodes := newLostDisks(t)
	nodes["10.0.0.3"].disks[0].dirty = true
	res := c.restore(nil)
	if res.err == nil || len(c.events) > 0 || c.unfinished() != nil {
		t.Fatalf("%v, events %q", res.err, c.events)
	}
	contains(t, res.err.Error(), "storage[data]", "is not empty", "run the restore again, and no apply", "nothing was changed")

	// Nobody knows the disks of a client that does not answer.
	c, _ = newLostDisks(t)
	c.hosts["10.0.0.4"] = nil
	res = c.restore(nil)
	if res.err == nil || !strings.Contains(res.err.Error(), "nobody knows the disks of c1") || strings.Contains(res.err.Error(), "--limit") {
		t.Errorf("%v", res.err)
	}
}
