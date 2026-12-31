// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/vmpool"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	vmHost  = "10.0.0.4"
	vmOther = "10.0.0.5"
	vmDir   = "/srv/vms"

	vmConfig = "/etc/norca.d/norca.hcl"

	// emptyMarker is the one way to say that a pool has to be where it is now.
	emptyMarker = "stop the agent, make an empty file /srv/vms/norca-pool, in place of one that is there"
)

const vmPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
libvirt: {hosts: [vm1]}
vm:
  pools:
    - {name: local, path: /srv/vms, reserved: 10%}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - {host: 10.0.0.4, hostname: vm1}
    - {host: 10.0.0.5, hostname: c1}
`

// noWrites forgets the changes so far.
func (c *readCluster) noWrites() {
	for _, h := range c.hosts {
		h.writes = 0
	}
}

// planOf is the plan of a run that only reads, by host.
func planOf(t *testing.T, c *readCluster) map[string]NodePlan {
	t.Helper()
	c.noWrites()
	res := map[string]NodePlan{}
	for _, n := range c.preview(t) {
		if n.Error != "" {
			t.Fatalf("%s: %s", n.Host, n.Error)
		}
		res[n.Host] = n
	}
	return res
}

// refuses says that an apply and a plan refuse with a text, and that nothing is
// changed on any node.
func (c *readCluster) refuses(t *testing.T, want ...string) {
	t.Helper()
	c.noWrites()
	text := c.applyFails(t, want[0])
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("the error does not have %q:\n%s", w, text)
		}
	}
	for host, h := range c.hosts {
		if h.writes > 0 {
			t.Errorf("%s was changed", host)
		}
	}
	if says := c.says(t); !strings.Contains(says, want[0]) {
		t.Errorf("the plan does not have %q:\n%s", want[0], says)
	}
}

// says are the refusals and the warnings of a plan.
func (c *readCluster) says(t *testing.T) string {
	t.Helper()
	c.noWrites()
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	n := r.Notes()
	res := n.Warnings
	for _, x := range n.Refusals {
		res = append(res, x.Reason)
	}
	return strings.Join(res, "\n")
}

func TestApply_VM(t *testing.T) {
	c, f := newVMCluster(t, "")
	p := planOf(t, c)
	line := "run vm.pools[local]: makes the directory /srv/vms for root with the mode 0711"
	if got := counted(p[vmHost]); !slices.Contains(got, line) {
		t.Errorf("the plan does not have %q: %q", line, got)
	} else if strings.Contains(strings.Join(got, "\n"), vmpool.RecordPath) {
		t.Errorf("the plan names the record: %q", got)
	}
	c.apply(t)
	if !slices.Equal(f.made, []string{vmDir}) {
		t.Errorf("made %v", f.made)
	}
	conf := string(c.hosts[vmHost].files[vmConfig])
	if !strings.Contains(conf, "plugin \"vm\" {") || !strings.Contains(conf, `path     = "/srv/vms"`) {
		t.Errorf("norca.hcl:\n%s", conf)
	}
	if conf := string(c.hosts[vmOther].files[vmConfig]); strings.Contains(conf, "plugin \"vm\"") {
		t.Errorf("norca.hcl of the other client:\n%s", conf)
	}

	// The driver makes it a pool, and VMs start there. The next apply does nothing.
	f.dirs[vmDir].Pool, f.dirs[vmDir].Has, f.dirs[vmDir].VMs = true, "", 3
	for host, n := range planOf(t, c) {
		if got := counted(n); len(got) > 0 || n.Restart {
			t.Errorf("a plan after the apply: %s %v, restart %t", host, got, n.Restart)
		}
	}
	if says := c.says(t); strings.Contains(says, "vm") {
		t.Errorf("a plan after the apply says %q", says)
	}
	c.apply(t) // it notes that the pool is in use
	out := c.applyKeep(t)
	if len(f.made) != 1 || strings.Contains(strings.Join(c.hosts[vmHost].events, "\n"), "> write "+vmpool.RecordPath) || strings.Contains(out, "vm.pools") {
		t.Errorf("the second apply made %v:\n%s", f.made, out)
	}
	for _, cmd := range c.hosts[vmHost].cmds {
		if strings.Contains(cmd, "systemctl restart norca") {
			t.Error("the second apply restarted the agent")
		}
	}
}

// The module tun is there before the agent starts, and at each boot. Without the block, its
// file goes. The module itself stays loaded, because others can use it.
func TestApply_VMModule(t *testing.T) {
	const file, step = "/etc/modules-load.d/norca-vm.conf", "# apply: kernel module tun\n"
	c, _ := newVMCluster(t, "")
	h := c.hosts[vmHost]
	libvirtHost(h) // it finds and deletes files
	if got := counted(planOf(t, c)[vmHost]); !slices.Contains(got, "create "+file) || !slices.Contains(got, "run kernel module tun") {
		t.Errorf("the plan: %q", got)
	}
	c.applyKeep(t)
	if data, ok := h.file(file); !ok || !strings.Contains(string(data), "\ntun\n") {
		t.Errorf("%s: %q", file, data)
	}
	loaded := slices.IndexFunc(h.cmds, func(cmd string) bool { return strings.HasPrefix(cmd, step) })
	started := slices.IndexFunc(h.cmds, func(cmd string) bool { return strings.Contains(cmd, "systemctl restart norca") })
	if loaded < 0 || started < loaded {
		t.Errorf("the module is loaded by the command %d, and the agent starts with %d", loaded, started)
	}
	if _, ok := c.hosts[vmOther].file(file); ok {
		t.Error("the client without VMs has the file")
	}
	c.apply(t)
	c.nothingLeft(t)

	c.plan.VM = nil
	if got := counted(planOf(t, c)[vmHost]); !slices.Contains(got, "delete "+file) {
		t.Errorf("the plan without the block: %q", got)
	}
	out := c.applyKeep(t)
	if _, ok := h.file(file); ok || !strings.Contains(out, file+" removed") {
		t.Errorf("the file is there %t:\n%s", ok, out)
	}
	if strings.Contains(strings.Join(h.cmds, "\n"), "modprobe -r") {
		t.Error("the module is unloaded")
	}
	h.cmds = nil
	c.nothingLeft(t)
	c.applyKeep(t)
	if strings.Contains(strings.Join(h.cmds, "\n"), "kernel module tun") {
		t.Error("the next apply looks for the file again")
	}
}

// On the RHEL family the file of the module gets its label, or systemd may not read it at boot.
func TestVMModule_SELinuxLabel(t *testing.T) {
	plan := loadPlan(t, vmPlan)
	r := NewRunner(plan, nil)
	f := libvirtFacts("rocky", "9.6", "amd64")
	f.SELinux = host.SELinuxEnforcing
	for i, want := range []bool{true, false} {
		conn := connector.NewFakeConnector()
		n := &plan.Inventory.Clients[i]
		tg := &target{node: n, facts: f, conn: conn, paths: storage.ResolveNodePaths(n, plan), wrote: true}
		if err := r.restoreSELinuxLabels(tg); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(conn.Commands, "\n"), "/etc/modules-load.d/norca-vm.conf"); got != want {
			t.Errorf("%s: the label is restored %t, want %t", n.Hostname, got, want)
		}
	}
}

// An arm64 node is refused before any change on any node.
func TestApply_VMArm64(t *testing.T) {
	c, _ := newVMCluster(t, "")
	c.hosts[vmHost].probe = strings.Replace(debianProbe, "x86_64", "aarch64", 1)
	c.refuses(t, "the VM driver of Norca takes VMs only on amd64, and this node is arm64", vmHost, "vm.hosts")
}

// A change of the block restarts the agent of the VM hosts only, and a plan names them.
func TestApply_VMChange(t *testing.T) {
	c, f := newVMCluster(t, "")
	c.apply(t)
	f.dirs[vmDir].Pool = true
	c.plan.VM.ImageCache = &config.VMImageCache{MaxSize: "100GiB"}
	p := planOf(t, c)
	if !p[vmHost].Restart || p[vmOther].Restart || p["10.0.0.1"].Restart {
		t.Errorf("restarts: %+v", p)
	}
	c.applyKeep(t)
	for host, h := range c.hosts {
		n := 0
		for _, cmd := range h.cmds {
			if strings.Contains(cmd, "systemctl restart norca") {
				n++
			}
		}
		if want := map[bool]int{true: 1}[host == vmHost]; n != want {
			t.Errorf("%s: %d restarts, want %d", host, n, want)
		}
	}
}

// A directory that is there gets the rights once. One with other files is refused.
func TestApply_VMDirectoryIsThere(t *testing.T) {
	c, f := newVMCluster(t, "")
	f.dirs[vmDir] = &vmpool.Dir{Mode: 0o755, Owner: "1000:1000", Has: "home"}
	c.refuses(t, "it has other files (home)", vmHost, vmDir)

	f.dirs[vmDir].Has = ""
	if got, line := counted(planOf(t, c)[vmHost]), "run vm.pools[local]: gives the directory /srv/vms to root with the mode 0711 (it is 1000:1000 with 0755)"; !slices.Contains(got, line) {
		t.Errorf("the plan does not have %q: %q", line, got)
	}
	c.apply(t)
	if d := f.dirs[vmDir]; !slices.Equal(f.made, []string{vmDir}) || d.Mode != 0o711 || d.Owner != "0:0" {
		t.Errorf("made %v, %+v", f.made, d)
	}
	// Another disk is at the same place now, with the files of somebody else.
	f.dirs[vmDir] = &vmpool.Dir{Mode: 0o755, Owner: "1000:1000", Has: "home"}
	c.refuses(t, "it has other files (home)")
}

// Another file system over a pool hides the disks of its VMs, and it can be of somebody else.
func TestApply_VMMountedOver(t *testing.T) {
	for name, dir := range map[string]vmpool.Dir{
		"other files":  {Mode: 0o755, Owner: "1000:1000", Has: "home"},
		"empty":        {Mode: 0o755, Owner: "0:0"},
		"another pool": {Mode: vmpool.DirMode, Owner: "0:0", Pool: true, VMs: 1},
	} {
		t.Run(name, func(t *testing.T) {
			c, f := newVMCluster(t, "")
			c.apply(t)
			f.taken(vmDir, 3)
			before := f.dirs[vmDir]
			f.mounts[vmDir], f.dirs[vmDir] = true, &dir
			c.refuses(t, "another file system is there now, the one of /srv/vms, and the pool was on that of /", "hides",
				"Stop the agent, unmount it, make an empty file /srv/vms/norca-pool, in place of one that is there, and apply again",
				"If the pool has to be on the file system that is there now, do the same without the unmount")

			before.Empty = true
			f.mounts[vmDir], f.dirs[vmDir] = false, before
			if out := c.applyKeep(t); strings.Contains(out, "vm.pools") {
				t.Errorf("the pool is where it was, and the apply says:\n%s", out)
			}
			f.taken(vmDir, 3)
			c.nothingLeft(t)

			dir.Pool, dir.Empty, dir.Has = true, true, ""
			f.mounts[vmDir], f.dirs[vmDir] = true, &dir
			const from = "the pool is on the file system of /srv/vms from now on. It was on that of /."
			if says := c.says(t); !strings.Contains(says, from) {
				t.Errorf("the plan: %s", says)
			}
			if out := c.applyKeep(t); strings.Count(out, from) != 1 {
				t.Errorf("the apply:\n%s", out)
			}
			f.taken(vmDir, 0)
			c.nothingLeft(t)
		})
	}
}

// Nothing of a pool is left at its place, but the place looks right: another disk is there,
// or somebody made the directory again. The apply goes on, and says it once.
func TestApply_VMPoolIsGone(t *testing.T) {
	const text = "the VM driver used the pool here, and nothing of it is there now"
	for name, dir := range map[string]*vmpool.Dir{
		"empty":   {Mode: 0o755, Owner: "0:0"},
		"missing": nil,
	} {
		t.Run(name, func(t *testing.T) {
			c, f := newVMCluster(t, "")
			f.mounts["/srv"] = true
			c.apply(t)
			c.apply(t)
			c.nothingLeft(t) // no agent used it yet, so nothing is gone
			gone := func() {
				delete(f.dirs, vmDir)
				if dir != nil {
					d := *dir
					f.dirs[vmDir] = &d
				}
			}
			f.dirs[vmDir].Pool, f.dirs[vmDir].Empty = true, true
			c.apply(t)
			gone()
			if says := c.says(t); strings.Contains(says, text) {
				t.Errorf("only an operator was there, and the plan says %s", says)
			}
			c.apply(t)
			f.taken(vmDir, 2)
			c.apply(t)
			gone()
			for range 2 {
				if says := c.says(t); strings.Count(says, text) != 1 {
					t.Errorf("the plan: %s", says)
				}
			}
			if out := c.applyKeep(t); strings.Count(out, text) != 1 {
				t.Errorf("the apply:\n%s", out)
			}
			c.nothingLeft(t)

			// The pool leaves the plan, and its disks can be on the disk that is missing.
			f.taken(vmDir, 0)
			c.apply(t)
			gone()
			c.plan.VM = nil
			const leaves = "nothing of it is there now. If the wrong file system is mounted, nobody can say whether VMs have disks in it"
			if out := c.applyKeep(t); strings.Count(out, leaves) != 1 || strings.Contains(out, "with the images in it") {
				t.Errorf("the apply without the pool:\n%s", out)
			}
		})
	}
}

// The place looks right, and it has files of somebody else, or the marker is deleted.
func TestApply_VMPoolHasOtherFiles(t *testing.T) {
	c, f := newVMCluster(t, "")
	c.apply(t)
	f.taken(vmDir, 1)
	c.apply(t)
	f.dirs[vmDir].Pool, f.dirs[vmDir].Has = false, "images"
	c.refuses(t, "the VM driver used the pool here, and now the directory /srv/vms has other files (images) and no norca-pool",
		"Stop the agent. If the wrong file system is mounted there, unmount it, mount the right one, and apply again", "If this is the pool, make an empty file /srv/vms/norca-pool")
	f.dirs[vmDir].Pool, f.dirs[vmDir].Empty, f.dirs[vmDir].Has = true, true, ""
	c.apply(t)
}

// A link leads the pool into a directory that validate cannot see.
func TestApply_VMLinks(t *testing.T) {
	c, f := newVMCluster(t, "")
	f.links = map[string]string{"/srv": "/var/lib/norca/srv"}
	c.refuses(t, "without links, /srv/vms is /var/lib/norca/srv/vms", "/var/lib/norca, the data_dir of the node")
	f.links = map[string]string{"/srv": "/data", "/fast": "/data/vms"}
	c.plan.VM.Pools = append(c.plan.VM.Pools, config.VMPool{Name: "fast", Path: "/fast/x"})
	c.plan.VM.ImageCache = &config.VMImageCache{Pool: "local"}
	c.refuses(t, "vm.pools[fast]", "/data/vms, the pool local")
	// The data directory is behind the same link, beside the pool.
	c.plan.VM.Pools = c.plan.VM.Pools[:1]
	f.links = map[string]string{"/srv": "/data", "/var/lib/norca": "/data/norca"}
	c.apply(t)
}

// The file system of a pool hangs. Its node fails with a text that helps, also if the pool
// has to go.
func TestApply_VMPoolHangs(t *testing.T) {
	c, f := newVMCluster(t, "")
	c.apply(t)
	f.late = vmDir
	const text = "the directory /srv/vms does not answer within 1m0s"
	for _, change := range []func(){func() {}, func() { c.plan.VM = nil }} {
		change()
		var err error
		out := captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
		if err == nil || !strings.Contains(out+err.Error(), text) || !strings.Contains(out+err.Error(), "umount -l") {
			t.Errorf("%v\n%s", err, out)
		}
	}
}

// While a file system is not mounted, the directory below it must not become a pool: VMs
// would fill the disk of the system.
func TestApply_VMMountIsMissing(t *testing.T) {
	const below = "Mount it, and apply again"
	t.Run("fstab", func(t *testing.T) {
		c, f := newVMCluster(t, "")
		f.fstab = []string{"/srv"}
		c.refuses(t, "/srv is in /etc/fstab, but it is not mounted", below, emptyMarker)
		f.mounts["/srv"] = true
		c.apply(t)
	})
	// The line stays, and the operator wants the pool on the disk of the system all the same.
	t.Run("fstab, not wanted", func(t *testing.T) {
		c, f := newVMCluster(t, "")
		f.fstab = []string{"/srv"}
		f.dirs[vmDir] = &vmpool.Dir{Mode: 0o755, Owner: "0:0", Pool: true, Empty: true}
		c.apply(t)
		f.taken(vmDir, 1)
		c.nothingLeft(t)
	})
	t.Run("the record", func(t *testing.T) {
		c, f := newVMCluster(t, "")
		f.mounts[vmDir] = true
		f.dirs[vmDir] = &vmpool.Dir{Mode: 0o755, Owner: "0:0"}
		c.apply(t)
		delete(f.mounts, vmDir)
		f.dirs[vmDir].Mode = 0o755
		c.refuses(t, "the file system that was mounted at /srv/vms, and it is not mounted now", below, emptyMarker)
		// Nor when the directory is gone with it.
		delete(f.dirs, vmDir)
		c.refuses(t, "it is not mounted now")
		// The marker of a pool is no proof: it can be an older one below the mount.
		f.dirs[vmDir] = &vmpool.Dir{Mode: vmpool.DirMode, Owner: "0:0", Pool: true}
		c.refuses(t, "it is not mounted now", emptyMarker)
		// The way that the error names.
		f.dirs[vmDir] = &vmpool.Dir{Mode: 0o755, Owner: "0:0", Pool: true, Empty: true}
		if out := c.applyKeep(t); strings.Count(out, "the pool is on the file system of / from now on. It was on that of /srv/vms") != 1 {
			t.Errorf("the apply:\n%s", out)
		}
		f.taken(vmDir, 1)
		c.nothingLeft(t)
		if !slices.Equal(f.made, []string{vmDir, vmDir}) {
			t.Errorf("made %v", f.made)
		}
	})
	// The agent ran, saw the empty file before the apply, and wrote into it. It does that
	// for a pool that was a mount only if an operator made the file.
	t.Run("the agent was faster", func(t *testing.T) {
		c, f := newVMCluster(t, "")
		f.mounts[vmDir] = true
		f.dirs[vmDir] = &vmpool.Dir{Mode: 0o755, Owner: "0:0"}
		c.apply(t)
		delete(f.mounts, vmDir)
		f.dirs[vmDir] = &vmpool.Dir{Mode: 0o755, Owner: "0:0", Pool: true, Newer: true, VMs: 1}
		c.applyKeep(t)
		c.nothingLeft(t)
	})
	// In a directory of a mount, the agent begins a pool without a question.
	t.Run("the agent asked nobody", func(t *testing.T) {
		c, f := newVMCluster(t, "")
		f.mounts["/srv"] = true
		c.apply(t)
		delete(f.mounts, "/srv")
		f.dirs[vmDir] = &vmpool.Dir{Mode: 0o711, Owner: "0:0", Pool: true, Newer: true}
		c.refuses(t, "it is not mounted now", emptyMarker)
	})
	t.Run("locked", func(t *testing.T) {
		c, f := newVMCluster(t, "")
		f.dirs[vmDir] = &vmpool.Dir{Owner: "0:0"}
		c.refuses(t, "has the mode 0000", "chattr -i", emptyMarker)
		f.dirs[vmDir].Pool, f.dirs[vmDir].Empty = true, true
		c.apply(t)
	})
	t.Run("in the meantime", func(t *testing.T) {
		c, f := newVMCluster(t, "")
		f.fail = true
		if text := c.applyFails(t, "vm.pools[local]"); !strings.Contains(text, "the script failed") {
			t.Error(text)
		}
		if len(f.made) > 0 {
			t.Errorf("made %v", f.made)
		}
		c.apply(t)
	})
}

// A pool on a file system of the storage block: the same apply mounts it first.
func TestApply_VMOnStorage(t *testing.T) {
	c, _ := newVMCluster(t, "storage:\n  - {name: vms, hosts: [vm1], mount: /srv, device: "+byID+"data-"+vmHost+"}\n")
	d := diskHosts(t, c)[vmHost]
	f := withPools(c.hosts[vmHost])
	withPools(c.hosts[vmOther])
	c.hosts[vmHost].before = func(string) {
		f.mounts["/srv"] = d.mounts["/srv"] != nil
	}
	n := planOf(t, c)[vmHost]
	i := slices.IndexFunc(n.Changes, func(c PlanChange) bool { return c.What == "vm.pools[local]: the directory /srv/vms" })
	if i < 0 || n.Changes[i].DependsOn != "the mount of /srv" {
		t.Errorf("the plan: %+v", counted(n))
	}
	c.apply(t)
	if !slices.Equal(f.made, []string{vmDir}) || !strings.Contains(string(c.hosts[vmHost].files[vmpool.RecordPath]), `"mount": "/srv"`) {
		t.Errorf("made %v, record %s", f.made, c.hosts[vmHost].files[vmpool.RecordPath])
	}
	if got := counted(planOf(t, c)[vmHost]); len(got) > 0 {
		t.Errorf("a plan after the apply: %v", got)
	}
	// Somebody unmounted it: the apply mounts it again, and the pool is no lost one.
	delete(d.mounts, "/srv")
	delete(f.dirs, vmDir)
	c.applyKeep(t)
	if len(f.made) != 2 {
		t.Errorf("made %v", f.made)
	}
	// The pool leaves while it is not mounted: only then the apply sees its disks.
	delete(d.mounts, "/srv")
	f.taken(vmDir, 1)
	c.plan.VM = nil
	f.mounts["/srv"] = false
	if says := c.says(t); !strings.Contains(says, "Only when /srv is mounted, the apply can see whether VMs have disks in it") {
		t.Errorf("the plan: %s", says)
	}
	c.applyFails(t, "1 VM has disks in it")
	if c.hosts[vmHost].files[vmpool.RecordPath] == nil {
		t.Error("the record is gone")
	}
}

// A pool that no driver ever used goes to a new file system of the storage block at once.
func TestApply_VMStorageComes(t *testing.T) {
	c, _ := newVMCluster(t, "")
	d := diskHosts(t, c)[vmHost]
	f := withPools(c.hosts[vmHost])
	withPools(c.hosts[vmOther])
	c.hosts[vmHost].before = func(string) { f.mounts[vmDir] = d.mounts[vmDir] != nil }
	c.apply(t)
	c.plan.Storage = []config.StorageConfig{{Name: "vms", Hosts: []string{"vm1"}, Mount: vmDir, Device: byID + "data-" + vmHost, Filesystem: "xfs"}}
	f.dirs[vmDir].Pool = true
	c.applyFails(t, "another file system is there now")
	delete(d.mounts, vmDir)
	delete(f.mounts, vmDir)
	f.dirs[vmDir].Pool = false
	if says := c.says(t); strings.Contains(says, "vm.pools") {
		t.Errorf("the plan: %s", says)
	}
	c.applyKeep(t)
	if !strings.Contains(string(c.hosts[vmHost].files[vmpool.RecordPath]), `"mount": "/srv/vms"`) {
		t.Errorf("the record %s", c.hosts[vmHost].files[vmpool.RecordPath])
	}
}

// vmLeft is what is true for a removed pool, for another path, and for a node that the block
// does not select.
const vmLeft = "vm.pools[local]: the plan has no pool at /srv/vms on this node any more"

// A pool that leaves the plan stays on the node. With disks in it the apply stops: the
// driver would lose the VMs and the images that they need.
func TestApply_VMPoolLeaves(t *testing.T) {
	for name, change := range map[string]func(*config.DeploymentPlan){
		"another path":  func(p *config.DeploymentPlan) { p.VM.Pools[0].Path = "/srv/new" },
		"another pool":  func(p *config.DeploymentPlan) { p.VM.Pools = []config.VMPool{{Name: "new", Path: "/srv/new"}} },
		"no vm block":   func(p *config.DeploymentPlan) { p.VM = nil },
		"no VM host":    func(p *config.DeploymentPlan) { p.VM, p.Libvirt = nil, nil },
		"libvirt moves": func(p *config.DeploymentPlan) { p.Libvirt.Hosts = []string{"c1"}; p.VM = nil },
	} {
		t.Run(name, func(t *testing.T) {
			c, f := newVMCluster(t, "")
			c.apply(t)
			f.dirs[vmDir].Pool, f.dirs[vmDir].VMs = true, 2
			change(c.plan)
			c.refuses(t, vmLeft, "2 VMs have disks in it (/srv/vms/vms)", "vm.pools[local]", "drain the node")

			f.dirs[vmDir].VMs = 0
			const stays = vmLeft + ". The directory /srv/vms stays"
			if says := c.says(t); strings.Count(says, stays) != 1 {
				t.Errorf("the plan: %s", says)
			}
			out := c.applyKeep(t)
			if strings.Count(out, stays) != 1 || f.dirs[vmDir] == nil {
				t.Errorf("the apply:\n%s", out)
			}
			// It is said once.
			if out := c.applyKeep(t); strings.Contains(out, "vm.pools") {
				t.Errorf("the next apply:\n%s", out)
			}
			rec, err := vmpool.ReadRecord(c.hosts[vmHost])
			if err != nil || rec.At(vmDir) != nil || (c.plan.VM == nil) != (len(rec.Pools) == 0) {
				t.Errorf("the record: %+v %v", rec, err)
			}
		})
	}
}

// The blocks select by the node pool, and the two clients change their pools: the pool of the
// VMs leaves the one as if a list of hosts had changed, and the other gets it.
func TestApply_VMNodeChangesPool(t *testing.T) {
	fastHealthPolls(t)
	c := newReadCluster(t, vmPlan)
	for _, h := range c.hosts {
		agreeHost(h)
	}
	f, second := withPools(c.hosts[vmHost]), withPools(c.hosts[vmOther])
	pools := func(first, second string) {
		c.plan.Inventory.Clients[0].ClientSettings = &config.ClientSettings{NodePool: first}
		c.plan.Inventory.Clients[1].ClientSettings = &config.ClientSettings{NodePool: second}
	}
	pools("kvm", "web")
	c.plan.Libvirt.Hosts, c.plan.Libvirt.NodePools, c.plan.VM.NodePools = nil, []string{"kvm"}, []string{"kvm"}
	c.apply(t)
	if len(second.made) > 0 || !slices.Contains(f.made, vmDir) {
		t.Fatalf("the clients got %v and %v", f.made, second.made)
	}

	f.dirs[vmDir].Pool, f.dirs[vmDir].VMs = true, 2
	pools("web", "kvm")
	c.refuses(t, vmLeft+", but 2 VMs have disks in it (/srv/vms/vms)", "Take the change of the plan back", "node_pool", "drain the node")

	f.dirs[vmDir].VMs = 0
	if out := c.applyKeep(t); strings.Count(out, vmLeft+". The directory /srv/vms stays") != 1 || strings.Contains(out, "not in the plan") || f.dirs[vmDir] == nil {
		t.Errorf("the apply:\n%s", out)
	}
	for host, want := range map[string]int{vmHost: 0, vmOther: 1} {
		if rec, err := vmpool.ReadRecord(c.hosts[host]); err != nil || len(rec.Pools) != want {
			t.Errorf("%s: the record is %+v %v", host, rec, err)
		}
	}
	for _, h := range c.hosts {
		h.cmds = nil
	}
	c.applyKeep(t)
	for host, h := range c.hosts {
		if slices.ContainsFunc(h.cmds, func(cmd string) bool { return strings.Contains(cmd, "systemctl restart norca") }) {
			t.Errorf("%s: a second apply restarts the agent", host)
		}
	}
}

// The disk of the pool broke: nobody can count its VMs, and the pool has to be able to go.
func TestApply_VMPoolLeavesWithoutMount(t *testing.T) {
	c, f := newVMCluster(t, "")
	f.mounts[vmDir] = true
	c.apply(t)
	delete(f.mounts, vmDir)
	c.plan.VM.Pools[0].Path = "/srv/new"
	if out := c.applyKeep(t); !strings.Contains(out, "nobody can say whether VMs have disks in it") || strings.Contains(out, " stays") {
		t.Errorf("the apply:\n%s", out)
	}
}

func TestApply_VMPoolShrinks(t *testing.T) {
	c, f := newVMCluster(t, "")
	c.apply(t)
	f.dirs[vmDir].Pool, f.dirs[vmDir].VMs = true, 1
	const smaller = "the pool gets smaller, and 1 VM has disks in it. They stay, and nothing is deleted"
	c.plan.VM.Pools[0].Reserved = "5%"
	if says := c.says(t); strings.Contains(says, "smaller") {
		t.Errorf("a pool that grows: %s", says)
	}
	c.plan.VM.Pools[0].Reserved = "40%"
	if says := c.says(t); !strings.Contains(says, smaller) {
		t.Errorf("the plan: %s", says)
	}
	if out := c.applyKeep(t); strings.Count(out, smaller) != 1 {
		t.Errorf("the apply:\n%s", out)
	}
	if out := c.applyKeep(t); strings.Contains(out, "smaller") {
		t.Errorf("the next apply:\n%s", out)
	}
}

func TestApply_VMClosedAbove(t *testing.T) {
	c, f := newVMCluster(t, "")
	f.dirs[vmDir] = &vmpool.Dir{Mode: vmpool.DirMode, Owner: "0:0", Closed: "/srv"}
	const text = "only the owner or the group of /srv can pass it"
	if says := c.says(t); !strings.Contains(says, text) {
		t.Errorf("the plan: %s", says)
	}
	if out := c.applyKeep(t); !strings.Contains(out, text) || len(f.made) > 0 {
		t.Errorf("made %v:\n%s", f.made, out)
	}
}

// The probe answers after its connection, and an answer that is cut off is an error.
func TestReadVM_Fails(t *testing.T) {
	c, _ := newVMCluster(t, "")
	answerFirst(c.hosts[vmHost], func(cmd string) (string, error, bool) {
		return "dir /srv/vms\n", nil, strings.HasPrefix(cmd, "# vm: look")
	})
	var err error
	out := captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
	if err == nil && !strings.Contains(out, "not complete") || err != nil && !strings.Contains(err.Error(), "not complete") {
		t.Errorf("%v\n%s", err, out)
	}
	if c.hosts[vmHost].writes > 0 {
		t.Error("the node was changed")
	}
}

// A decommission leaves a pool alone, also with purge_data, and says so. The plan says
// the same.
func TestDecommission_VMPool(t *testing.T) {
	c, f := leavingCluster(t, leavingC2, "{hostname: c2, purge_data: true}")
	h := c.hosts["10.0.0.5"]
	withPools(h)
	hasPool(h, vmDir)
	const stays = "the directory /srv/vms stays, with the images and the disks of VMs in it"

	var scripts []string
	answerFirst(h, func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "# preview: ") || strings.HasPrefix(cmd, "# apply: ") {
			scripts = append(scripts, cmd)
		}
		if strings.HasPrefix(cmd, "# apply: norca service removed\n") {
			h.remove(service.UnitPath)
		}
		return "", nil, false
	})
	leavingLines(t, c, c.runner())
	if !strings.Contains(strings.Join(scripts, "\n"), "log '"+stays+"'") {
		t.Errorf("the plan does not say that the pool stays: %q", scripts)
	}

	f.applies, scripts = true, nil
	answerFirst(h, func(cmd string) (string, error, bool) {
		return "norca-0b0b-web\nother\n\n", nil, strings.Contains(cmd, "virsh -c qemu:///system list --name")
	})
	out := c.applyKeep(t)
	if strings.Count(out, stays) != 1 {
		t.Errorf("the apply:\n%s", out)
	}
	if !strings.Contains(out, "these VMs of Norca still run, and no agent looks after them any more: norca-0b0b-web.") {
		t.Errorf("the VMs that run are not named:\n%s", out)
	}
	if all := strings.Join(scripts, "\n"); !strings.Contains(all, "rm -f '/usr/local/bin/norca' /etc/modules-load.d/norca-vm.conf ") {
		t.Errorf("the decommission leaves the module file:\n%s", all)
	}
	if all := strings.Join(scripts, "\n"); !strings.Contains(all, "# apply: norca files removed\n") || strings.Contains(all, vmDir) {
		t.Errorf("the scripts of the decommission:\n%s", all)
	}
}

// purge_data does not delete a pool that the record has in one of its directories.
func TestDecommission_PurgeWithPoolInside(t *testing.T) {
	for name, tc := range map[string]struct {
		pool  string
		links map[string]string
	}{
		"in data_dir":      {pool: "/var/lib/norca/vms"},
		"it is the log":    {pool: "/var/log/norca"},
		"a link to it":     {pool: vmDir, links: map[string]string{"/srv": "/var/lib/norca/x"}},
		"data_dir is one":  {pool: vmDir, links: map[string]string{"/var/lib/norca": "/srv"}},
		"a link out of it": {pool: "/var/lib/norca/vms", links: map[string]string{"/var/lib/norca/vms": vmDir}},
	} {
		t.Run(name, func(t *testing.T) {
			c, f := leavingCluster(t, leavingC2, "{hostname: c2, purge_data: true}")
			h := c.hosts["10.0.0.5"]
			withPools(h).links = tc.links
			hasPool(h, tc.pool)
			lines, _ := leavingLines(t, c, c.runner())
			const text = "the VM pool local"
			if says := strings.Join(lines, "\n") + c.says(t); !strings.Contains(says, text) {
				t.Errorf("the plan: %s", says)
			}
			f.applies = true
			c.applyFails(t, text)
			if h.writes > 0 || c.installed(t).Nodes["c2"] == nil {
				t.Errorf("%d changes", h.writes)
			}
		})
	}
}

// hasPool writes the record of a pool.
func hasPool(h *previewHost, dir string) {
	rec := vmpool.Record{Pools: []vmpool.Entry{{Name: "local", Path: dir, Mount: "/"}}}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[vmpool.RecordPath] = []byte(rec.Text())
}

// A restore finds at its first step that a pool with disks left the plan, and not when the
// servers have their state again and the clients are next.
func TestRestore_VMPoolLeaves(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	h := c.hosts["10.0.0.4"]
	f := withPools(h)
	f.dirs[vmDir] = &vmpool.Dir{Mode: vmpool.DirMode, Owner: "0:0", Pool: true, VMs: 1}
	hasPool(h, vmDir)

	res := c.restore(nil)
	if res.err == nil || !strings.Contains(res.err.Error(), "1 VM has disks in it") || !strings.Contains(res.err.Error(), "nothing was changed") {
		t.Fatalf("%v", res.err)
	}
	if len(c.events) > 0 || c.unfinished() != nil {
		t.Errorf("the restore began: %q", c.events)
	}

	f.dirs[vmDir].VMs = 0
	res = c.restore(nil)
	if res.err != nil || strings.Count(res.out, "The directory /srv/vms stays") != 1 {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	c.complete()
	if _, ok := h.file(vmpool.RecordPath); ok || len(f.made) > 0 {
		t.Errorf("the record is there %t, made %v", ok, f.made)
	}
}
