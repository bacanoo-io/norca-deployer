// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testDisk = "/dev/disk/by-id/nvme-Example_Disk_S4EV1"

// storagePlan is libvirtPlan with one entry for vm-01.
func storagePlan() *DeploymentPlan {
	p := libvirtPlan()
	p.Storage = []StorageConfig{{Name: "vms", Hosts: []string{"vm-01"}, Device: testDisk, Mount: "/var/lib/norca-vms"}}
	p.SetDefaults()
	return p
}

func TestStorage_Defaults(t *testing.T) {
	p := storagePlan()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := p.Storage[0]; got.Filesystem != FilesystemXFS || got.Adopt {
		t.Errorf("the defaults are %+v, want xfs and no adopt", got)
	}
}

func TestStorageOf(t *testing.T) {
	p := storagePlan()
	other := "/dev/disk/by-id/wwn-0x5000c500a1b2c3d4"
	p.Storage[0].Hosts = []string{"10.0.0.11", "vm-02"}
	p.Inventory.Clients[1].StorageDevices = map[string]string{"vms": other}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{testDisk, other} {
		got := p.StorageOf(&p.Inventory.Clients[i], false)
		if len(got) != 1 || got[0].Device != want || got[0].Name != "vms" {
			t.Errorf("client %d has %+v, want the device %s", i, got, want)
		}
	}
	if p.Storage[0].Device != testDisk {
		t.Errorf("the entry of the plan was changed: %+v", p.Storage[0])
	}
	if got := p.StorageOf(&p.Inventory.Masters[0], true); len(got) != 0 {
		t.Errorf("a node that is not in hosts has %+v", got)
	}
}

func TestStorage_Refused(t *testing.T) {
	second := func(p *DeploymentPlan, device, mount string) {
		p.Storage = append(p.Storage, StorageConfig{Name: "db", Hosts: []string{"vm-01"}, Device: device, Mount: mount})
	}
	for name, tc := range map[string]struct {
		change func(*DeploymentPlan)
		want   []string // all of them in the error
	}{
		"no name":              {func(p *DeploymentPlan) { p.Storage[0].Name = "" }, []string{"storage[0]", "name"}},
		"a name with a space":  {func(p *DeploymentPlan) { p.Storage[0].Name = "a b" }, []string{"storage[0]", "name"}},
		"a name twice":         {func(p *DeploymentPlan) { p.Storage = append(p.Storage, p.Storage[0]) }, []string{"vms", "twice"}},
		"an unknown host":      {func(p *DeploymentPlan) { p.Storage[0].Hosts = []string{"vm-09"} }, []string{"storage[vms]", "vm-09", "node scaling"}},
		"a Windows node":       {func(p *DeploymentPlan) { p.Storage[0].Hosts = []string{"win-01"} }, []string{"storage[vms]", "win-01", "Windows"}},
		"all nodes, a Windows": {func(p *DeploymentPlan) { p.Storage[0].Hosts = nil }, []string{"storage[vms]", "Windows", "hosts"}},
		"all nodes, scaling": {func(p *DeploymentPlan) {
			p.Storage[0].Hosts = nil
			p.Inventory.Clients = p.Inventory.Clients[:2]
			p.NodeScaling = &NodeScalingConfig{Enabled: true}
		}, []string{"storage[vms]", "node scaling", "hosts"}},
		"another file system":  {func(p *DeploymentPlan) { p.Storage[0].Filesystem = "btrfs" }, []string{"storage[vms]", "btrfs", "xfs", "ext4"}},
		"no device":            {func(p *DeploymentPlan) { p.Storage[0].Device = "" }, []string{"storage[vms]", "vm-01", "device", "storage_devices"}},
		"a kernel name":        {func(p *DeploymentPlan) { p.Storage[0].Device = "/dev/sdb" }, []string{"/dev/sdb", "/dev/disk/by-id/", "after a restart"}},
		"a slot":               {func(p *DeploymentPlan) { p.Storage[0].Device = "/dev/disk/by-path/pci-0" }, []string{"by-path", "/dev/disk/by-id/"}},
		"a way out of by-id":   {func(p *DeploymentPlan) { p.Storage[0].Device = "/dev/disk/by-id/../../sdb" }, []string{"/dev/disk/by-id/"}},
		"by-id alone":          {func(p *DeploymentPlan) { p.Storage[0].Device = "/dev/disk/by-id/" }, []string{"/dev/disk/by-id/"}},
		"a shell in the name":  {func(p *DeploymentPlan) { p.Storage[0].Device = testDisk + "$(id)" }, []string{"/dev/disk/by-id/"}},
		"a partition":          {func(p *DeploymentPlan) { p.Storage[0].Device = testDisk + "-part1" }, []string{"partition"}},
		"a name of a volume":   {func(p *DeploymentPlan) { p.Storage[0].Device = "/dev/disk/by-id/dm-name-vg-data" }, []string{"dm-name", "dm-uuid-LVM-"}},
		"a RAID":               {func(p *DeploymentPlan) { p.Storage[0].Device = "/dev/disk/by-id/md-uuid-1:2" }, []string{"RAID"}},
		"no mount":             {func(p *DeploymentPlan) { p.Storage[0].Mount = "" }, []string{"storage[vms]", "mount"}},
		"a relative mount":     {func(p *DeploymentPlan) { p.Storage[0].Mount = "srv/db" }, []string{"mount", "absolute"}},
		"the root":             {func(p *DeploymentPlan) { p.Storage[0].Mount = "/" }, []string{"mount"}},
		"no clean path":        {func(p *DeploymentPlan) { p.Storage[0].Mount = "/srv//db" }, []string{"mount", "/srv/db"}},
		"a slash at the end":   {func(p *DeploymentPlan) { p.Storage[0].Mount = "/srv/db/" }, []string{"mount", "/srv/db"}},
		"two dots":             {func(p *DeploymentPlan) { p.Storage[0].Mount = "/srv/../etc" }, []string{"mount"}},
		"a space in the mount": {func(p *DeploymentPlan) { p.Storage[0].Mount = "/srv/my db" }, []string{"mount", "letters"}},
		"/etc":                 {func(p *DeploymentPlan) { p.Storage[0].Mount = "/etc" }, []string{"/etc", "directory of the system"}},
		"in /usr":              {func(p *DeploymentPlan) { p.Storage[0].Mount = "/usr/local/data" }, []string{"/usr", "directory of the system"}},
		"/var":                 {func(p *DeploymentPlan) { p.Storage[0].Mount = "/var" }, []string{"/var", "directory of the system"}},
		"/var/lib":             {func(p *DeploymentPlan) { p.Storage[0].Mount = "/var/lib" }, []string{"/var/lib", "directory of the system"}},
		"in /var/run":          {func(p *DeploymentPlan) { p.Storage[0].Mount = "/var/run/data" }, []string{"/var/run", "directory of the system"}},
		"in the deployer's":    {func(p *DeploymentPlan) { p.Storage[0].Mount = "/var/lib/norca-deployer/x" }, []string{"/var/lib/norca-deployer"}},
		"a shared mount": {func(p *DeploymentPlan) {
			second(p, testDisk+"2", "/var/lib/norca-vms")
		}, []string{"vms", "db", "/var/lib/norca-vms", "vm-01"}},
		"a mount in a mount": {func(p *DeploymentPlan) {
			second(p, testDisk+"2", "/var/lib/norca-vms/db")
		}, []string{"vms", "db", "/var/lib/norca-vms", "vm-01"}},
		"a shared device": {func(p *DeploymentPlan) {
			second(p, testDisk, "/srv/db")
		}, []string{"vms", "db", testDisk, "vm-01"}},
		"a device for an unknown entry": {func(p *DeploymentPlan) {
			p.Inventory.Clients[0].StorageDevices = map[string]string{"vmz": testDisk}
		}, []string{"vm-01", "storage_devices", "vmz"}},
		"a device for an entry of others": {func(p *DeploymentPlan) {
			p.Inventory.Clients[1].StorageDevices = map[string]string{"vms": testDisk}
		}, []string{"vm-02", "storage_devices", "vms", "hosts"}},
		"a wrong device of a node": {func(p *DeploymentPlan) {
			p.Inventory.Clients[0].StorageDevices = map[string]string{"vms": "/dev/sdb"}
		}, []string{"vm-01", "/dev/sdb"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := storagePlan()
			tc.change(p)
			p.SetDefaults()
			err := p.validateStorage()
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error does not say %q: %v", w, err)
				}
			}
			if p.Validate() == nil {
				t.Error("Validate does not ask for it")
			}
		})
	}
}

func TestCheckStorage(t *testing.T) {
	a := StorageConfig{Name: "a", Device: testDisk + "1", Filesystem: "xfs", Mount: "/srv/a"}
	b := StorageConfig{Name: "b", Device: testDisk + "2", Filesystem: "ext4", Mount: "/srv/b"}
	if err := CheckStorage([]StorageConfig{a, b}); err != nil {
		t.Error(err)
	}
	inside, twice, none := b, a, b
	inside.Mount, none.Device = "/srv/a/b", ""
	for want, list := range map[string][]StorageConfig{
		"the node: the mounts of storage[a] (/srv/a) and storage[b] (/srv/a/b) are in each other": {a, inside},
		`the name "a" is given twice`:        {a, twice},
		"the node: storage[b] has no device": {none},
	} {
		if err := CheckStorage(list); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in %v", want, err)
		}
	}
}

func TestStorage_Mounts(t *testing.T) {
	for _, mount := range []string{"/srv", "/srv/norca/data", "/data", "/opt/norca", "/var/lib/norca", "/var/lib/docker", "/mnt/a-b_c.d@1+2"} {
		p := storagePlan()
		p.Storage[0].Mount = mount
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", mount, err)
		}
	}
}

func TestStorage_Formats(t *testing.T) {
	fromYAML := `
storage:
  - {name: vms, hosts: [a], device: ` + testDisk + `, filesystem: ext4, mount: /srv/vms, adopt: true}
  - {name: db, mount: /srv/db}
inventory:
  masters: [{host: 10.0.0.1, hostname: a, storage_devices: {db: ` + testDisk + `2}}]
`
	fromHCL := `
storage "vms" {
  hosts      = ["a"]
  device     = "` + testDisk + `"
  filesystem = "ext4"
  mount      = "/srv/vms"
  adopt      = true
}
storage "db" { mount = "/srv/db" }
inventory {
  masters {
    host     = "10.0.0.1"
    hostname = "a"
    storage_devices { db = "` + testDisk + `2" }
  }
}
`
	want, err := Parse([]byte(fromYAML), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse([]byte(fromHCL), FormatHCL, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := want.Validate(); err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(got.Storage, want.Storage, func(a, b StorageConfig) bool {
		return a.Name == b.Name && a.Device == b.Device && a.Mount == b.Mount && a.Filesystem == b.Filesystem && a.Adopt == b.Adopt && slices.Equal(a.Hosts, b.Hosts)
	}) || len(got.Storage) != 2 || !got.Storage[0].Adopt {
		t.Errorf("HCL gives %+v, YAML %+v", got.Storage, want.Storage)
	}
	if got.Inventory.Masters[0].StorageDevices["db"] != testDisk+"2" || want.Inventory.Masters[0].StorageDevices["db"] != testDisk+"2" {
		t.Errorf("the devices of the node: %v and %v", got.Inventory.Masters[0].StorageDevices, want.Inventory.Masters[0].StorageDevices)
	}
}

// A key that does not exist must not be lost: somebody who writes "force" has a
// wrong idea of what happens.
func TestStorage_UnknownKey(t *testing.T) {
	for format, src := range map[Format]string{
		FormatYAML: "storage: [{name: vms, mount: /srv/vms, force: true}]",
		FormatHCL:  "storage \"vms\" {\n mount = \"/srv/vms\"\n force = true\n}",
	} {
		if _, err := Parse([]byte(src), format, t.TempDir()); err == nil || !strings.Contains(err.Error(), "force") {
			t.Errorf("%s: %v, want an error about force", format, err)
		}
	}
}

func TestStorage_InventoryDir(t *testing.T) {
	files := map[string]string{
		"plan.yaml":           "metadata: {region: eu}\nstorage: [{name: vms, hosts: [b], mount: /srv/vms}]\ninventory: {dir: inv}\n",
		"inv/eu/masters.yaml": "masters: [{host: 10.0.0.1, hostname: a}]\nclients: [{host: 10.0.0.2, hostname: b, storage_devices: {vms: " + testDisk + "}}]\n",
	}
	p, err := LoadFromFile(filepath.Join(writeFiles(t, files), "plan.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.StorageOf(&p.Inventory.Clients[0], false); len(got) != 1 || got[0].Device != testDisk {
		t.Errorf("the client has %+v", got)
	}
	files["inv/eu/defaults.yaml"] = "clients: {storage_devices: {vms: " + testDisk + "}}\n"
	if _, err := LoadFromFile(filepath.Join(writeFiles(t, files), "plan.yaml")); err == nil || !strings.Contains(err.Error(), "storage_devices") {
		t.Errorf("a device in the defaults: %v", err)
	}
}
