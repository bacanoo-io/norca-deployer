// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fakeFS is a disk of a fake machine with a file system. at is where it is mounted, "" for nowhere.
type fakeFS struct{ link, uuid, kind, at string }

var (
	probeLineRe = regexp.MustCompile(`(?m)^probe '([^']+)' '([^']+)' '([^']+)' (yes|no) '([^']*)'$`)
	placesRe    = regexp.MustCompile(`(?m)^places_of '([^']+)'$`)
)

// readDisks answers the probe of the package disks. A question for the checks of an empty disk
// is none of an import.
func (h *fakeNode) readDisks(cmd string) (string, bool) {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	for _, tool := range h.missing {
		line("missing %s", tool)
	}
	line("systemd\nfstab 644")
	name := func(i int) string { return "sd" + string(rune('b'+i)) }
	for i, d := range h.disks {
		line("disk %s\nserial %s %s", name(i), name(i), d.link)
	}
	for _, m := range probeLineRe.FindAllStringSubmatch(cmd, -1) {
		if m[4] == "yes" {
			return "", false
		}
		line("entry %s", m[1])
		at := slices.IndexFunc(h.disks, func(d fakeFS) bool { return d.at == m[3] })
		if at < 0 {
			line("dir empty")
		} else {
			line("at 8:%d / %s /dev/%s", 16*(at+1), h.disks[at].kind, name(at))
		}
		if i := slices.IndexFunc(h.disks, func(d fakeFS) bool { return config.ByIDDir+d.link == m[2] }); i < 0 {
			line("nodevice the node has no such link")
		} else {
			line("device /dev/%s\nnumber 8:%d\nbelow %[1]s", name(i), 16*(i+1))
			if h.disks[i].at != "" {
				line("under locked\nmountedat %s", h.disks[i].at)
			}
			if !slices.Contains(h.missing, "blkid") {
				line("tag UUID=%s\ntag TYPE=%s", h.disks[i].uuid, h.disks[i].kind)
			}
		}
		line("done %s", m[1])
	}
	return b.String() + "end of the disks\n", true
}

// places answers where file systems are mounted.
func (h *fakeNode) places(cmd string) string {
	var b strings.Builder
	for _, m := range placesRe.FindAllStringSubmatch(cmd, -1) {
		for _, d := range h.disks {
			if d.uuid == m[1] && d.at != "" {
				fmt.Fprintf(&b, "at %s %s\n", d.uuid, d.at)
			}
		}
	}
	return b.String() + "end of the mounts\n"
}

// store puts file systems of the deployer on the machine, as an apply leaves them.
func (h *fakeNode) store(t *testing.T, entries ...disks.Entry) {
	t.Helper()
	for i := range entries {
		entries[i].Formatted = true
		e := entries[i]
		h.disks = append(h.disks, fakeFS{strings.TrimPrefix(e.Device, config.ByIDDir), e.UUID, e.Filesystem, e.Mount})
	}
	text, err := disks.Fstab("UUID=root / ext4 defaults 0 1\n", entries, true)
	if err != nil {
		t.Fatal(err)
	}
	h.files[disks.FstabPath], h.files[disks.RecordPath] = text, (&disks.Record{Entries: entries}).Text()
}

func entry(name, disk, kind, mount string) disks.Entry {
	return disks.Entry{Name: name, Device: config.ByIDDir + disk, UUID: "uuid-of-" + disk, Filesystem: kind, Mount: mount}
}

// The file systems of the deployer come back, each with the disk that it has on its node, and an
// apply has the same list of them.
func TestRead_Storage(t *testing.T) {
	c := startCluster(t, 1, 3)
	adopted := entry("logs", "disk-l", "ext4", "/srv/logs")
	adopted.Adopted = true
	c.nodes[0].store(t, entry("data", "disk-s", "xfs", "/srv/data"))
	c.nodes[1].store(t, entry("vms", "disk-a", "xfs", "/srv/vms"), adopted)
	c.nodes[2].store(t, entry("vms", "disk-b", "xfs", "/srv/vms"))
	got := readCluster(t, c, c.options())
	for _, n := range got.Nodes {
		if n.Error != "" {
			t.Errorf("%s: %s", n.Name, n.Error)
		}
	}
	if len(got.Notes) > 0 {
		t.Errorf("notes: %q", got.Notes)
	}
	dir := filepath.Join(t.TempDir(), "new")
	vault := testVault(t)
	if _, err := Write(got, WriteOptions{Dir: dir, Vault: vault}); err != nil {
		t.Fatal(err)
	}
	p, err := config.LoadFromFile(filepath.Join(dir, PlanFile))
	if err != nil {
		t.Fatal(err)
	}
	want := []config.StorageConfig{
		{Name: "data", Hosts: []string{"server-1"}, Device: config.ByIDDir + "disk-s", Filesystem: "xfs", Mount: "/srv/data"},
		{Name: "vms", Hosts: []string{"client-1", "client-2"}, Filesystem: "xfs", Mount: "/srv/vms"},
		{Name: "logs", Hosts: []string{"client-1"}, Device: config.ByIDDir + "disk-l", Filesystem: "ext4", Mount: "/srv/logs"},
	}
	if !reflect.DeepEqual(p.Storage, want) {
		t.Errorf("the plan has %+v", p.Storage)
	}
	inst, err := state.At(filepath.Join(dir, config.StateDirName), vault).LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range c.nodes {
		name := c.name(i)
		var record []disks.Entry
		if h.files[disks.RecordPath] != "" {
			record = got.Nodes[i].Storage
			if text := (&disks.Record{Entries: record}).Text(); text != h.files[disks.RecordPath] {
				t.Errorf("%s has %s", name, text)
			}
		}
		if e := inst.Nodes[name]; !slices.Equal(e.Storage, record) || len(e.Disks) != len(h.disks) {
			t.Errorf("the list of installed nodes has %+v for %s", e, name)
		}
	}
	for i, dev := range map[int]map[string]string{0: {"vms": config.ByIDDir + "disk-a"}, 1: {"vms": config.ByIDDir + "disk-b"}, 2: nil} {
		if n := p.Inventory.Clients[i]; !reflect.DeepEqual(n.StorageDevices, dev) {
			t.Errorf("%s has %v", n.Hostname, n.StorageDevices)
		}
	}
}

// A machine on which something else stands than its record says is not taken over, and nobody
// guesses what the plan should have.
func TestRead_StorageThatDoesNotFit(t *testing.T) {
	const wayOut = "Then import the cluster again"
	for name, tt := range map[string]struct {
		change func(h *fakeNode)
		want   []string
	}{
		"record": {func(h *fakeNode) { h.files[disks.RecordPath] = "{" }, []string{"the record of the file systems " + disks.RecordPath + " cannot be read"}},
		"no record": {func(h *fakeNode) { delete(h.files, disks.RecordPath) },
			[]string{"has the file system uuid-of-a at /srv/vms, and " + disks.RecordPath + " does not have it", "import the cluster again"}},
		"no line, and mounted": {func(h *fakeNode) { h.files[disks.FstabPath] = "" },
			[]string{"storage[vms] has no line in the part of the deployer in /etc/fstab, but its file system uuid-of-a is mounted at /srv/vms", wayOut}},
		"half a part": {func(h *fakeNode) {
			h.files[disks.FstabPath] = strings.ReplaceAll(h.files[disks.FstabPath], "# END norca-deployer storage\n", "")
		}, []string{"do not belong together any more"}},
		"a line of somebody else": {func(h *fakeNode) { h.files[disks.FstabPath] += "/dev/sdz /srv/vms xfs defaults 0 0\n" }, []string{`has a line of its own for storage[vms]: "/dev/sdz`}},
		"a line for another place": {func(h *fakeNode) {
			h.files[disks.FstabPath] = strings.ReplaceAll(h.files[disks.FstabPath], " /srv/vms ", " /srv/old ")
		}, []string{"storage[vms] is xfs at /srv/vms in " + disks.RecordPath + ", and xfs at /srv/old in /etc/fstab", wayOut}},
		"a line of another type": {func(h *fakeNode) {
			h.files[disks.FstabPath] = strings.ReplaceAll(h.files[disks.FstabPath], " xfs ", " ext4 ")
		}, []string{"storage[vms] is xfs at /srv/vms in " + disks.RecordPath + ", and ext4 at /srv/vms in /etc/fstab"}},
		"not mounted":   {func(h *fakeNode) { h.disks[0].at = "" }, []string{"storage[vms] is not as " + disks.RecordPath + " says: nothing is mounted at /srv/vms. Repair it", wayOut}},
		"another place": {func(h *fakeNode) { h.disks[0].at = "/mnt" }, []string{"nothing is mounted at /srv/vms"}},
		"another disk":  {func(h *fakeNode) { h.disks[0].uuid = "other" }, []string{"the record names the file system uuid-of-a, and at /srv/vms is other", wayOut}},
		"another type":  {func(h *fakeNode) { h.disks[0].kind = "ext4" }, []string{"storage[vms] is not as"}},
		"no link":       {func(h *fakeNode) { h.disks[0].link = "z" }, []string{"the disk /dev/disk/by-id/a with the file system uuid-of-a is not there"}},
		"something else": {func(h *fakeNode) {
			h.disks[0].at = ""
			h.disks = append(h.disks, fakeFS{"b", "b", "tmpfs", "/srv/vms"})
		}, []string{"something else is mounted at /srv/vms"}},
		"no tools": {func(h *fakeNode) { h.missing = []string{"blkid"} }, []string{"nobody can say what is mounted at /srv/vms, because the machine has no blkid"}},
		"a name that no plan has": {func(h *fakeNode) {
			h.files[disks.RecordPath] = strings.ReplaceAll(h.files[disks.RecordPath], `"vms"`, `"v m"`)
		}, []string{"no plan can have what " + disks.RecordPath + " has", wayOut}},
		"a directory of the system": {func(h *fakeNode) {
			h.files[disks.RecordPath] = strings.ReplaceAll(h.files[disks.RecordPath], "/srv/vms", "/usr/vms")
			h.files[disks.FstabPath] = strings.ReplaceAll(h.files[disks.FstabPath], "/srv/vms", "/usr/vms")
		}, []string{"no plan can have what", "a directory of the system"}},
		"no answer":         {func(h *fakeNode) { h.noDisks = true }, []string{"the disks of the node cannot be read"}},
		"no answer, mounts": {func(h *fakeNode) { h.noDisks = true; h.files[disks.FstabPath] = "" }, []string{"the mounts of the node cannot be read"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t, 1, 2)
			for _, h := range c.nodes[1:] {
				h.store(t, entry("vms", "a", "xfs", "/srv/vms"))
			}
			tt.change(c.nodes[1])
			got := readCluster(t, c, c.options())
			n := nodeNamed(t, got, "client-1")
			for _, want := range tt.want {
				if !strings.Contains(n.Error, want) {
					t.Errorf("no %q in %q", want, n.Error)
				}
			}
			if other := nodeNamed(t, got, "client-2"); other.Error != "" || len(n.Storage) > 0 {
				t.Errorf("the other client: %q, storage %v", other.Error, n.Storage)
			}
			p, _, err := Map(got)
			if err != nil || len(p.Storage) != 1 || !slices.Equal(p.Storage[0].Hosts, []string{"client-2"}) {
				t.Errorf("%v: the plan has %+v", err, p)
			}
		})
	}
}

// Somebody ended the care of the deployer for one file system, and a format of another one did not
// end. An apply forgets both, so the plan is without them.
func TestRead_StorageThatIsGone(t *testing.T) {
	c := startCluster(t, 1, 1)
	h := c.nodes[1]
	h.store(t, entry("vms", "a", "xfs", "/srv/vms"))
	kept := h.files[disks.FstabPath]
	old, half := entry("old", "b", "xfs", "/srv/old"), entry("half", "c", "xfs", "/srv/half")
	h.disks = append(h.disks, fakeFS{"b", old.UUID, "xfs", ""})
	old.Formatted = true
	vms := entry("vms", "a", "xfs", "/srv/vms")
	vms.Formatted = true
	h.files[disks.RecordPath] = (&disks.Record{Entries: []disks.Entry{old, vms, half}}).Text()
	h.files[disks.FstabPath] = kept
	got := readCluster(t, c, c.options())
	n := nodeNamed(t, got, "client-1")
	if n.Error != "" || !slices.Equal(n.Storage, []disks.Entry{vms}) {
		t.Fatalf("%q, %+v", n.Error, n.Storage)
	}
	if len(got.Notes) != 2 || !strings.HasPrefix(got.Notes[0], disks.RecordPath+" on client-1 has storage[old], which is not mounted") || !strings.Contains(got.Notes[1], "storage[half]") {
		t.Errorf("%q", got.Notes)
	}
}

// A plan has one directory and one type for an entry. Most nodes decide, but the servers before the
// clients, because a cluster without one of its servers cannot be taken over.
func TestMap_StorageThatDiffers(t *testing.T) {
	with := func(n Node, e ...disks.Entry) Node { n.Storage = e; return n }
	client := func(i int) Node {
		return aNode(fmt.Sprintf("c%d", i), RoleClient, fmt.Sprintf("10.0.0.2%d", i), "client {\n enabled = true\n}\n")
	}
	server := aNode("s1", RoleServer, "10.0.0.11", aServer)
	a, b, x := entry("vms", "a", "xfs", "/srv/a"), entry("vms", "b", "xfs", "/srv/b"), entry("vms", "x", "ext4", "/srv/b")
	for name, tt := range map[string]struct {
		nodes []Node
		mount string
		hosts []string
		errs  map[string]string
	}{
		"most": {[]Node{server, with(client(1), a), with(client(2), b), with(client(3), b), with(client(4), x)}, "/srv/b", []string{"c2", "c3"},
			map[string]string{"c1": "storage[vms] is xfs at /srv/a here, and xfs at /srv/b on other nodes", "c4": "storage[vms] is ext4 at /srv/b here"}},
		"the server": {[]Node{with(server, a), with(client(1), b), with(client(2), b)}, "/srv/a", []string{"s1"},
			map[string]string{"c1": "storage[vms] is xfs at /srv/b here", "c2": "and xfs at /srv/a on other nodes"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := asked(t, &Cluster{Region: "eu", Nodes: tt.nodes})
			p, _, err := Map(c)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Storage) != 1 || p.Storage[0].Mount != tt.mount || !slices.Equal(p.Storage[0].Hosts, tt.hosts) {
				t.Errorf("the plan has %+v", p.Storage)
			}
			for _, n := range c.Nodes {
				if want := tt.errs[n.Name]; (want == "") != (n.Error == "") || !strings.Contains(n.Error, want) {
					t.Errorf("%s: %q", n.Name, n.Error)
				}
			}
		})
	}

	// The same name of a disk on all nodes, as virtual machines have it, stands once.
	p, _ := mapNodes(t, server, with(client(1), a), with(client(2), a))
	if len(p.Storage) != 1 || p.Storage[0].Device != a.Device || p.Inventory.Clients[0].StorageDevices != nil {
		t.Errorf("%+v, %+v", p.Storage, p.Inventory.Clients[0])
	}
}

// The data can be on a file system of the deployer, and one of these can be in the data directory: the
// record says whose it is. What nobody knows in a directory stays unknown, also on such a file system.
func TestRead_StorageAndDataDir(t *testing.T) {
	for name, tt := range map[string]struct {
		dir, mount, volume string
		files              []string
		want               string // "" for a directory of Norca alone
	}{
		"the data directory":              {dir: "/srv/norca", mount: "/srv/norca", files: []string{"/srv/norca/lost+found/x", "/srv/norca/alloc/1/x"}},
		"the data directory, and others":  {dir: "/srv/norca", mount: "/srv/norca", files: []string{"/srv/norca/lost+found/x", "/srv/norca/pg/x"}, want: "/srv/norca also has pg, which"},
		"above it":                        {dir: "/srv/disk/norca", mount: "/srv/disk", files: []string{"/srv/disk/lost+found/x", "/srv/disk/web/x"}},
		"in it":                           {dir: "/srv/norca", mount: "/srv/norca/images", files: []string{"/srv/norca/images/lost+found/x", "/srv/norca/images/vm.qcow2"}},
		"deep in it":                      {dir: "/srv/norca", mount: "/srv/norca/disks/images", files: []string{"/srv/norca/disks/images/vm.qcow2"}},
		"deep in it, and others":          {dir: "/srv/norca", mount: "/srv/norca/disks/images", files: []string{"/srv/norca/disks/images/x", "/srv/norca/disks/pg/x"}, want: "/srv/norca also has disks/pg, which"},
		"one of the agent":                {dir: "/srv/norca", mount: "/srv/norca/alloc", files: []string{"/srv/norca/alloc/1/x"}},
		"in it, with a host volume":       {dir: "/srv/norca", mount: "/srv/norca/images", volume: "/srv/norca/images/pg", files: []string{"/srv/norca/images/pg/x"}, want: "/srv/norca has the host volume /srv/norca/images/pg"},
		"above it, with a host volume":    {dir: "/srv/disk/norca", mount: "/srv/disk", volume: "/srv/disk/pg", files: []string{"/srv/disk/pg/x"}},
		"a mount that is of somebody":     {dir: "/srv/norca", files: []string{"/srv/norca/images/lost+found/x"}, want: "/srv/norca also has images, which"},
		"a mount of somebody, lost+found": {dir: "/srv/norca", files: []string{"/srv/norca/lost+found/x"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t, 1, 1)
			h := c.nodes[1]
			text := strings.Replace(clientConfig, "/opt/norca", tt.dir, 1)
			if tt.volume != "" {
				text = strings.Replace(text, "client {\n", "client {\n"+volumeAt(tt.volume), 1)
			}
			h.files["/etc/norca.d/norca.hcl"] = "name = \"client-1\"\n" + text
			h.files[tt.dir+"/client/client-id"] = "n-0001"
			for _, f := range tt.files {
				h.files[f] = "x"
			}
			if tt.mount != "" {
				h.store(t, entry("disk", "a", "ext4", tt.mount))
			}
			got := readCluster(t, c, c.options())
			n := nodeNamed(t, got, "client-1")
			if (n.Error == "") != (tt.want == "") || !strings.Contains(n.Error, tt.want) {
				t.Errorf("got %q", n.Error)
			}
			if n.Error != "" {
				return
			}
			p, _, err := Map(got)
			if err != nil {
				t.Fatal(err)
			}
			// A decommission unmounts the file system first. The directory is one that it may delete.
			d := &config.DecommissionNode{NodeConfig: p.Inventory.Clients[0], Role: config.RoleClient, PurgeData: true}
			if err := p.CheckPurge(d); err != nil {
				t.Error(err)
			}
		})
	}
}

const aMountinfo = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
23 22 0:21 / /proc rw - proc proc rw
30 22 8:17 / /data rw,noatime shared:5 master:2 - xfs /dev/sdb1 rw
31 30 0:44 / /data/norca/run rw - tmpfs tmpfs rw
32 22 8:33 / /with\040space rw - ext4 /dev/sdc rw
33 22 8:1 /var /bound rw - ext4 /dev/sda1 rw
34 22 8:49 / /twice rw - ext4 /dev/sdd rw
35 34 8:65 / /twice rw - xfs /dev/sde rw
`

func TestMountOf(t *testing.T) {
	for dir, want := range map[string]string{
		"/opt/norca": "", "/": "", "/database": "", "/data": "/data (xfs, /dev/sdb1)", "/data/norca": "/data (xfs, /dev/sdb1)",
		"/data/norca/run/x": "/data/norca/run (tmpfs, tmpfs)", "/with space/norca": "/with space (ext4, /dev/sdc)",
		"/bound/norca": "", // the file system of the system at another place
		"/twice/norca": "/twice (xfs, /dev/sde)",
	} {
		if got, err := mountOf(aMountinfo, dir); err != nil || got.shown() != want {
			t.Errorf("%s: %q, %v", dir, got.shown(), err)
		}
	}
	for _, text := range []string{"", "30 22 8:17 / /data rw - xfs /dev/sdb1 rw\n", "22 1 8:1 / /", "- xfs /dev/sdb1\n"} {
		if got, err := mountOf(text, "/data"); err == nil {
			t.Errorf("%q: %+v", text, got)
		}
	}
}

// The report says that data is on a file system of somebody else. It never goes into the plan.
func TestRead_DataOnAnotherFileSystem(t *testing.T) {
	c := startCluster(t, 1, 3)
	const root = "22 1 8:1 / / rw - ext4 /dev/sda1 rw\n"
	for _, h := range c.nodes[1:3] {
		h.mounts = root + "30 22 8:17 / /opt/norca rw - xfs /dev/sdb1 rw\n"
	}
	c.nodes[3].mounts = root + "30 22 8:17 / /opt/norca rw - ext4 /dev/sdb rw\n"
	c.nodes[3].store(t, entry("data", "a", "ext4", "/opt/norca"))
	c.nodes[0].links = map[string]string{"/opt/norca": "/mnt/disk"}
	c.nodes[0].files["/mnt/disk/server/node-id"] = "s-1"
	c.nodes[0].mounts = root + "30 22 8:17 / /mnt/disk rw - xfs /dev/sdb1 rw\n"
	got := readCluster(t, c, c.options())
	dir := filepath.Join(t.TempDir(), "new")
	if _, err := Write(got, WriteOptions{Dir: dir, Vault: testVault(t)}); err != nil {
		t.Fatal(err)
	}
	files := filesOf(t, dir)
	const want = "- file systems that the deployer did not make. `data_dir` is on one of them: `/mnt/disk (xfs, /dev/sdb1)` on server-1; `/opt/norca (xfs, /dev/sdb1)` on client-1, client-2. " +
		"They are not in `storage`, and no apply changes them. If the deployer has to take care of one, write an entry with `adopt = true` yourself\n"
	if !strings.Contains(files[ReportFile], want) || len(got.Notes) > 0 {
		t.Errorf("%q\n%s", got.Notes, files[ReportFile])
	}
	if strings.Count(files[PlanFile], "\nstorage {") != 1 || strings.Contains(files[PlanFile], "adopt") {
		t.Errorf("%s", files[PlanFile])
	}

	c.nodes[1].mounts = ""
	if notes := readCluster(t, c, c.options()).Notes; len(notes) != 1 || !strings.HasPrefix(notes[0], "nobody knows which file system has the data of client-1: ") {
		t.Errorf("%q", notes)
	}
}
