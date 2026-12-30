// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The line of a node says what an apply would do with each of its file systems.
func TestStatus_Storage(t *testing.T) {
	const well = "running, v0.2.0"
	for name, tc := range map[string]struct {
		change func(c *readCluster, nodes map[string]*fakeDisks)
		want   string // the line of the client
	}{
		"mounted": {func(*readCluster, map[string]*fakeDisks) {}, "ok c1: " + well + ", storage[vms] mounted at /srv/vms"},
		"not mounted": {func(_ *readCluster, n map[string]*fakeDisks) { delete(n[storageClient].mounts, "/srv/vms") },
			"error c1: storage[vms] is not mounted at /srv/vms: the next apply mounts it; " + well},
		"no disk": {func(_ *readCluster, n map[string]*fakeDisks) {
			clear(n[storageClient].mounts)
			n[storageClient].disks = n[storageClient].disks[:1]
		}, "error c1: storage[vms]: an apply refuses it: the disk /dev/disk/by-id/data-10.0.0.4 with the file system "},
		"no line": {func(_ *readCluster, n map[string]*fakeDisks) { n[storageClient].setFile(disks.FstabPath, "") },
			"warn c1: storage: the lines in /etc/fstab are not those of the deployer: the next apply writes them; " + well},
		"a line of somebody else": {func(_ *readCluster, n map[string]*fakeDisks) {
			n[storageClient].setFile(disks.FstabPath, "/dev/sdc /srv/vms xfs defaults 0 0\n")
		}, "error c1: storage: an apply refuses it: "},
		"not read": {func(_ *readCluster, n map[string]*fakeDisks) { n[storageClient].setFile(disks.RecordPath, "{") },
			"error c1: storage: the record of the file systems "},
		"no tools": {func(_ *readCluster, n map[string]*fakeDisks) {
			n[storageClient].missing = []string{"blkid"}
			clear(n[storageClient].mounts)
		}, "warn c1: storage[vms]: the commands blkid are missing"},
		"a new entry": {func(c *readCluster, n map[string]*fakeDisks) {
			n[storageClient].disks = append(n[storageClient].disks, &fakeDisk{link: byID + "new", name: "sdx", number: "8:240", serial: "N1"})
			c.plan.Storage = append(c.plan.Storage, config.StorageConfig{Name: "more", Hosts: []string{"c1"}, Device: byID + "new", Filesystem: "xfs", Mount: "/srv/more"})
		}, "warn c1: storage[more]: the next apply FORMATS /dev/disk/by-id/new (ACME Disk, 2 TB, serial number N1, now /dev/sdx) as xfs; " + well},
		"a file system to take over": {func(c *readCluster, n map[string]*fakeDisks) {
			n[storageClient].disks = append(n[storageClient].disks, &fakeDisk{link: byID + "new", name: "sdx", number: "8:240", serial: "N1", uuid: "u1", fs: "xfs"})
			c.plan.Storage = append(c.plan.Storage, config.StorageConfig{Name: "more", Hosts: []string{"c1"}, Device: byID + "new", Filesystem: "xfs", Mount: "/srv/more", Adopt: true})
		}, "warn c1: storage[more]: the next apply takes over the file system on /dev/disk/by-id/new for /srv/more; "},
		"a disk of two nodes": {func(c *readCluster, n map[string]*fakeDisks) {
			d := &fakeDisk{link: byID + "new", name: "sdx", number: "8:240", serial: "N1"}
			n[storageClient].disks, n[storageOther].disks = append(n[storageClient].disks, d), append(n[storageOther].disks, d)
			c.plan.Storage = append(c.plan.Storage, config.StorageConfig{Name: "more", Hosts: []string{"c1"}, Device: d.link, Filesystem: "xfs", Mount: "/srv/more"})
		}, "error c1: an apply refuses it: storage[more]: the node c2 sees the disk "},
		"not in the plan": {func(c *readCluster, _ map[string]*fakeDisks) { c.plan.Storage = c.plan.Storage[:1] },
			"warn c1: storage[vms] is not in the plan any more, and the deployer does not care for its file system at /srv/vms; " + well},
		"no storage in the plan": {func(c *readCluster, _ map[string]*fakeDisks) { c.plan.Storage = nil },
			"warn c1: storage[vms] is not in the plan any more"},
	} {
		t.Run(name, func(t *testing.T) {
			var nodes map[string]*fakeDisks
			c, _ := newStatusCluster(t, storagePlan, func(c *readCluster) {
				fastHealthPolls(t)
				nodes = diskHosts(t, c)
			})
			tc.change(c, nodes)
			for _, f := range nodes {
				f.log = nil
			}
			lines := linesOf(c.status(t, c.runner()).Nodes)
			if len(lines) != 3 || !strings.HasPrefix(lines[1], tc.want) {
				t.Errorf("got\n%s\nwant %s", strings.Join(lines, "\n"), tc.want)
			}
			if lines[2] != "ok c2: "+well {
				t.Errorf("the node without storage: %s", lines[2])
			}
			for host, f := range nodes {
				if len(f.log) > 0 {
					t.Errorf("%s was changed: %v", host, f.log)
				}
			}
		})
	}
}
