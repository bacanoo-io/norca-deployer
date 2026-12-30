// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The file systems that an earlier deployer made are those of the new plan: a plan finds nothing to
// change, and an apply does nothing to the disks.
func TestImport_Storage(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 2, nil)
	var mu sync.Mutex
	var changes []string // the scripts that change a disk
	for _, name := range c.names() {
		h, server := c.nodes[name], name[0] == 's'
		disk := disks.Entry{Name: "vms", Device: config.ByIDDir + "disk-" + name, UUID: "uuid-of-" + name, Filesystem: "xfs", Mount: "/srv/vms", Formatted: true}
		if !server {
			fstab, err := disks.Fstab("UUID=root / ext4 defaults 0 1\n", []disks.Entry{disk}, true)
			if err != nil {
				t.Fatal(err)
			}
			h.put(disks.FstabPath, fstab)
			h.put(disks.RecordPath, (&disks.Record{Entries: []disks.Entry{disk}}).Text())
		}
		h.set(func(cmd string) (string, uint32, bool) {
			switch header, _, _ := strings.Cut(cmd, "\n"); {
			case header == "# storage: read the disks":
				entry := ""
				if strings.Contains(cmd, "\nprobe 'vms' '"+disk.Device+"' '/srv/vms' ") {
					entry = fmt.Sprintf("entry vms\nat 8:16 / xfs /dev/sdb\ndevice /dev/sdb\nnumber 8:16\nunder locked\nbelow sdb\nmountedat /srv/vms\ntag UUID=%s\ntag TYPE=xfs\ndone vms\n", disk.UUID)
				}
				return "systemd\nfstab 644\ndisk sdb\nserial sdb of-" + name + "\n" + entry + "end of the disks\n", 0, true
			case strings.HasPrefix(header, "# storage: "):
				mu.Lock()
				defer mu.Unlock()
				changes = append(changes, name+" "+header)
			}
			return c.answer(name, server, cmd)
		})
	}
	written := c.noWrites()
	code, stdout, stderr := c.run("--ca-key", c.caFile("norca-ca-key.pem"))
	if code != exitOK || stderr != "" || !strings.Contains(stdout, "Plan: nothing to change.") {
		t.Fatalf("exit code %d, stderr %q\n%s\n%s", code, stderr, stdout, c.report())
	}
	file := filepath.Join(c.out, "cluster.hcl")
	p, err := config.LoadFromFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Storage) != 1 || p.Storage[0].Adopt || p.Inventory.Clients[1].StorageDevices["vms"] != config.ByIDDir+"disk-c2" {
		t.Errorf("the plan has %+v and %+v", p.Storage, p.Inventory.Clients)
	}
	if code, stdout, stderr := execute(t, "plan", "-c", file, "--detailed-exitcode"); code != exitOK || strings.Contains(stdout+stderr, "[WARN]") {
		t.Errorf("plan: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	if code, stdout, stderr := execute(t, "apply", "-c", file); code != exitOK {
		t.Errorf("apply: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	for _, w := range written() {
		if strings.Contains(w, "/etc/") || strings.Contains(w, disks.RecordPath) {
			t.Errorf("something wrote %s", w)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(changes) > 0 {
		t.Errorf("the disks were changed: %q", changes)
	}
}
