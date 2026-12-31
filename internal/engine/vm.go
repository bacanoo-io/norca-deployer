// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/tuning"
	"github.com/bacanoo-io/norca-deployer/internal/platform/vmpool"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// nodeVM is what a Linux node has of the VM driver.
type nodeVM struct {
	// want are the pools of the plan, none on a node that is no VM host.
	want []config.VMPool
	rec  *vmpool.Record
	// dirs are the directories of want and of the record, by their path.
	dirs map[string]*vmpool.Dir
	// beside are the directories that a pool of want must stay away from, each with its
	// name, and real has their paths without links.
	beside [][2]string
	real   map[string]string
}

// readVM reads the record of the pools of a node, and their directories. It changes
// nothing.
func (r *Runner) readVM(t *target) error {
	t.vm = nil
	if t.isWindows() || t.leftOut || t.facts != nil && t.facts.Platform == "windows" {
		return nil
	}
	rec, err := vmpool.ReadRecord(t.conn)
	if err != nil {
		return err
	}
	v := &nodeVM{rec: rec}
	if r.plan.VMSelects(t.node, t.isMaster) {
		v.want, v.beside = r.plan.VM.Pools, r.plan.DirsBesideVMs(t.node)
	}
	if err := v.look(t.conn); err != nil {
		return err
	}
	t.vm = v
	return nil
}

func (v *nodeVM) look(conn connector.Connector) error {
	var others []string
	for _, b := range v.beside {
		if !slices.Contains(others, b[1]) {
			others = append(others, b[1])
		}
	}
	res, err := vmpool.Probe(conn, v.paths(), others)
	if err != nil {
		return err
	}
	v.dirs, v.real = res.Dirs, res.Real
	return nil
}

func (v *nodeVM) paths() []string {
	var res []string
	for i := range v.want {
		res = append(res, v.want[i].Path)
	}
	for i := range v.rec.Pools {
		if p := v.rec.Pools[i].Path; !slices.Contains(res, p) {
			res = append(res, p)
		}
	}
	return res
}

// checkVM refuses what would lose the disks of VMs or fill the disk of the system,
// before the first change on any node.
func (r *Runner) checkVM(all []*target) error {
	var problems []string
	for _, t := range all {
		if t.err != nil || t.leftOut || t.vm == nil {
			continue
		}
		for i := range t.vm.want {
			p := &t.vm.want[i]
			if r.waitsForMount(t, p.Path) != "" {
				continue // prepareVMPools looks at it when it is mounted
			}
			if err := t.vm.check(p); err != nil {
				problems = append(problems, fmt.Sprintf("node [%s]: %v", t.node.Host, err))
			}
		}
		for _, err := range r.leavingPools(t) {
			problems = append(problems, fmt.Sprintf("node [%s]: %v", t.node.Host, err))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("vm (nothing was changed):\n - %s", strings.Join(problems, "\n - "))
	}
	return nil
}

// waitsForMount is the directory of a file system of the storage block that this run
// mounts before it comes to the pool, "" without one.
func (r *Runner) waitsForMount(t *target, path string) string {
	d := t.vm.dirs[path]
	for _, c := range r.plan.StorageOf(t.node, t.isMaster) {
		if vmpool.Under(path, c.Mount) && (d == nil || !vmpool.Under(d.Mount, c.Mount)) {
			return c.Mount
		}
	}
	return ""
}

// check says why a pool cannot be at its place.
func (v *nodeVM) check(p *config.VMPool) error {
	d, before := v.dirs[p.Path], v.rec.At(p.Path)
	fail := func(format string, args ...any) error {
		return fmt.Errorf("vm.pools[%s]: "+format, append([]any{p.Name}, args...)...)
	}
	const fills = "The deployer does not make a pool there, because VMs would fill the disk below the mount"
	switch {
	case d == nil:
		return fail("nobody looked at %s", p.Path)
	case d.Other:
		return fail("%s is no directory", p.Path)
	}
	if err := v.apart(p); err != nil {
		return fail("%w", err)
	}
	if d.Empty {
		return nil // the operator says that the pool has to be here
	}
	// An agent that runs writes into the empty file. If the pool was the mount itself, no
	// agent takes the directory below without such a file. In a directory of a mount it
	// asks nobody, so its file there says nothing.
	if d.Newer && before != nil && before.Mount == d.Real && d.Mount != before.Mount {
		return nil
	}
	// The VM driver asks for the same file, with the same words.
	marker := fmt.Sprintf("make an empty file %s/%s, in place of one that is there, and apply again, which starts the agent",
		strings.TrimSuffix(p.Path, "/"), vmpool.Marker)
	here := "If the pool has to be in the directory itself from now on, stop the agent, " + marker
	switch {
	case d.Lost != "" && (before == nil || d.Mount != before.Mount):
		return fail("%s is in /etc/fstab, but it is not mounted. %s. Mount it, and apply again. %s", d.Lost, fills, here)
	case before != nil && d.Mount != before.Mount && vmpool.Under(before.Mount, d.Mount):
		return fail("the pool was on the file system that was mounted at %s, and it is not mounted now. %s. Mount it, and apply again. %s", before.Mount, fills, here)
	case before != nil && d.Mount != before.Mount:
		// An agent that saw the pool on this file system asks for the file after the
		// unmount too: for the agent, it is the file system of the pool that is missing then.
		return fail("another file system is there now, the one of %s, and the pool was on that of %s. It hides what is in the pool, also the disks of VMs. "+
			"Stop the agent, unmount it, %s. If the pool has to be on the file system that is there now, do the same without the unmount", d.Mount, before.Mount, marker)
	case d.Exists && d.Mode == 0:
		return fail("the directory %s has the mode 0000, as the storage block leaves it below a mount. %s. "+
			"Mount the file system, and apply again. %s. Unlock the directory for that (chattr -i)", p.Path, fills, here)
	case d.Has != "" && !d.Pool && before != nil && before.Used:
		return fail("the VM driver used the pool here, and now the directory %s has other files (%s) and no %s. "+
			"Stop the agent. If the wrong file system is mounted there, unmount it, mount the right one, and apply again. If this is the pool, %s",
			p.Path, d.Has, vmpool.Marker, marker)
	case d.Has != "" && !d.Pool:
		return fail("the directory %s is no pool of Norca, and it has other files (%s). Take a directory of its own, for example %s/norca-vms",
			p.Path, d.Has, strings.TrimSuffix(p.Path, "/"))
	}
	return nil
}

// apart compares the places without links. validate compares the paths as they are written.
func (v *nodeVM) apart(p *config.VMPool) error {
	real := v.dirs[p.Path].Real
	for _, b := range v.beside {
		if rel := config.DirRelation(real, v.real[b[1]]); rel != "" {
			return fmt.Errorf("without links, %s is %s, and this %s %s, the %s of the node", p.Path, real, rel, v.real[b[1]], b[0])
		}
	}
	for i := range v.want {
		o := &v.want[i]
		if o.Path == p.Path {
			break
		}
		if d := v.dirs[o.Path]; d != nil {
			if rel := config.DirRelation(real, d.Real); rel != "" {
				return fmt.Errorf("without links, %s is %s, and this %s %s, the pool %s", p.Path, real, rel, d.Real, o.Name)
			}
		}
	}
	return nil
}

// leavingPools refuses that a pool with disks leaves the settings of a node: the driver
// would not know its VMs any more, nor that they need images of the cache. For the
// others it says what stays.
func (r *Runner) leavingPools(t *target) []error {
	var errs []error
	warn := func(e *vmpool.Entry, format string, args ...any) {
		if text := fmt.Sprintf(format, args...); r.firstWarning("vm\x00" + config.NodeKey(t.node) + "\x00" + text) {
			r.printf("    [WARN] [%s] vm.pools[%s]: %s\n", t.node.Host, e.Name, text)
		}
	}
	for i := range t.vm.rec.Pools {
		e := &t.vm.rec.Pools[i]
		d := t.vm.dirs[e.Path]
		if j := slices.IndexFunc(t.vm.want, func(p config.VMPool) bool { return p.Path == e.Path }); j >= 0 {
			if d.VMs > 0 && t.vm.want[j].Shrinks(&e.VMPool) {
				warn(e, "the pool gets smaller, and %s in it. They stay, and nothing is deleted. New VMs get no disk there until the pool has space again", disksOf(d.VMs))
			}
			continue
		}
		// The pool can be gone from the plan or have another path, or the block does not
		// select the node.
		left := fmt.Sprintf("the plan has no pool at %s on this node any more", e.Path)
		if m := r.waitsForMount(t, e.Path); m != "" {
			// prepareVMPools comes back when it is mounted.
			if t.preview() != nil {
				warn(e, "%s. Only when %s is mounted, the apply can see whether VMs have disks in it. If they do, it stops at this node", left, m)
			}
			continue
		}
		switch {
		case d.Mount != e.Mount && vmpool.Under(e.Mount, d.Mount):
			warn(e, "%s, and the file system of the pool (%s) is not mounted. So nobody can say whether VMs have disks in it", left, e.Mount)
		case d.Mount != e.Mount:
			warn(e, "%s, and another file system (%s) hides it. So nobody can say whether VMs have disks in it", left, d.Mount)
		case d.VMs > 0:
			errs = append(errs, fmt.Errorf("vm.pools[%s]: %s, but %s in it (%s/vms). The VM driver would lose them. "+
				"Take the change of the plan back: the pool, or what selects the node (hosts and node_pools of vm and libvirt, and the node_pool of the node). "+
				"Then drain the node, make the change again when the VMs are gone, and apply again. "+
				"Delete by hand what then is left in %s/vms", e.Name, left, disksOf(d.VMs), e.Path, e.Path))
		case e.Used && !d.Pool:
			warn(e, "%s. The VM driver used the pool, and nothing of it is there now. If the wrong file system is mounted, nobody can say whether VMs have disks in it", left)
		case d.Exists:
			warn(e, "%s. The directory %s stays, with the images in it. Delete it by hand if you do not need it", left, e.Path)
		}
	}
	return errs
}

func disksOf(vms int) string {
	if vms == 1 {
		return "1 VM has disks"
	}
	return fmt.Sprintf("%d VMs have disks", vms)
}

// prepareVMPools makes the directories of the pools and writes their record. It comes
// after the file systems of the storage block. It also loads the kernel module that the
// driver needs, before the agent starts.
func (r *Runner) prepareVMPools(t *target) error {
	v := t.vm
	if v == nil {
		if r.plan.VMSelects(t.node, t.isMaster) {
			return errors.New("vm: the directories of the pools were not read")
		}
		return nil
	}
	preview := t.preview()
	if preview != nil {
		preview.Unlist(vmpool.RecordPath) // a note of the deployer for itself
	}
	waits := map[string]string{}
	for _, p := range v.paths() {
		if m := r.waitsForMount(t, p); m != "" {
			waits[p] = m
		}
	}
	// A pool that no driver ever used can go to the new file system without a question. What
	// is below the mount cannot be seen later.
	rec := &vmpool.Record{Pools: slices.DeleteFunc(slices.Clone(v.rec.Pools), func(e vmpool.Entry) bool {
		m, d := waits[e.Path], v.dirs[e.Path]
		return m != "" && m != e.Mount && d.Mount == e.Mount && !d.Pool && d.VMs == 0
	})}
	known := &nodeVM{want: v.want, rec: rec, beside: v.beside}
	if len(waits) > 0 && preview == nil {
		if err := v.look(t.conn); err != nil {
			return fmt.Errorf("vm: %w", err)
		}
		clear(waits)
	}
	// Now the file systems are mounted, and the disks in them can be seen.
	if err := errors.Join(r.leavingPools(t)...); err != nil {
		if preview != nil {
			return nil // checkVM told why
		}
		return err
	}

	known.dirs, known.real = v.dirs, v.real
	said := func(p *config.VMPool, about string) bool {
		return !r.firstWarning("vm\x00" + config.NodeKey(t.node) + "\x00" + about + " " + p.Path)
	}
	rec = &vmpool.Record{}
	for i := range v.want {
		p := &v.want[i]
		d := v.dirs[p.Path]
		mount := waits[p.Path]
		if mount == "" {
			if err := known.check(p); err != nil {
				if preview != nil {
					return nil // checkVM told why
				}
				return err
			}
			mount = d.Mount
			e := known.rec.At(p.Path)
			if e != nil && e.Used && !d.Pool && !said(p, "gone") {
				r.printf("    [WARN] [%s] vm.pools[%s]: the VM driver used the pool here, and nothing of it is there now. If you did not do this on purpose, the wrong file system is mounted at %s. "+
					"Then stop the agent, mount the right one, and apply again. The deployer deletes nothing, and the pool begins new\n",
					t.node.Host, p.Name, mount)
			}
			if e != nil && e.Mount != mount && !said(p, "at") {
				r.printf("    [WARN] [%s] vm.pools[%s]: the file %s says that the pool is on the file system of %s from now on. It was on that of %s. What is there stays, and this pool does not have it\n",
					t.node.Host, p.Name, vmpool.Marker, mount, e.Mount)
			}
			if d.Closed != "" && !said(p, "closed") {
				r.printf("    [WARN] [%s] vm.pools[%s]: only the owner or the group of %s can pass it, so QEMU cannot reach %s. A directory above a pool needs the mode 0711 or 0755\n",
					t.node.Host, p.Name, d.Closed, p.Path)
			}
		}
		rec.Pools = append(rec.Pools, vmpool.Entry{VMPool: *p, Mount: mount, Used: waits[p.Path] == "" && d.Pool && !d.Empty})
	}
	if len(v.want) == 0 && len(v.rec.Pools) > 0 {
		// Before the record goes: without it, no later apply would look for the file.
		if err := r.runSteps(t, "vm", []step.Step{tuning.VMOffStep()}); err != nil {
			return err
		}
	}
	// The record comes first. It says only where the pool is, so it does no harm if the
	// apply stops here.
	if err := r.recordPools(t, rec); err != nil {
		return err
	}
	if len(v.want) > 0 {
		if err := r.runSteps(t, "vm", t.drivers.Tuning.VMSteps()); err != nil {
			return err
		}
	}
	for i := range rec.Pools {
		e := &rec.Pools[i]
		d := v.dirs[e.Path]
		if m := waits[e.Path]; m != "" {
			preview.Record(connector.NodeChange{Kind: connector.ChangeRun, What: fmt.Sprintf("vm.pools[%s]: the directory %s", e.Name, e.Path), DependsOn: "the mount of " + m})
			continue
		}
		if d.Ready() {
			continue
		}
		what := fmt.Sprintf("vm.pools[%s]: makes the directory %s for root with the mode %04o", e.Name, e.Path, vmpool.DirMode)
		if d.Exists {
			what = fmt.Sprintf("vm.pools[%s]: gives the directory %s to root with the mode %04o (it is %s with %04o)", e.Name, e.Path, vmpool.DirMode, d.Owner, d.Mode)
		}
		out, err := connector.Change(t.conn, what, vmpool.MakeCommand(e.Path, e.Mount))
		if err != nil {
			return fmt.Errorf("vm.pools[%s]: %w (output: %s)", e.Name, err, strings.TrimSpace(out))
		}
		t.wrote = true
		d.Exists, d.Mode, d.Owner = true, vmpool.DirMode, "0:0"
		if preview == nil {
			r.printf("    -> [%s] %s\n", t.node.Host, what)
		}
	}
	return nil
}

// recordPools writes the record of the pools, or takes it away from a node that has
// none any more.
func (r *Runner) recordPools(t *target, rec *vmpool.Record) error {
	if rec.Text() == t.vm.rec.Text() {
		return nil
	}
	if len(rec.Pools) == 0 {
		if out, err := connector.Change(t.conn, vmpool.RecordPath, "rm -f "+connector.ShellQuote(vmpool.RecordPath)); err != nil {
			return fmt.Errorf("the record of the VM pools: %w (output: %s)", err, strings.TrimSpace(out))
		}
	} else if _, err := connector.SyncFile(t.conn, vmpool.RecordPath, []byte(rec.Text()), 0o600); err != nil {
		return fmt.Errorf("the record of the VM pools: %w", err)
	}
	t.vm.rec = rec
	return nil
}

// checkPurgedPools refuses a decommission whose purge_data would delete a pool of VMs. The
// plan of today does not say it: the pools are those of the record, the directories can have
// changed, and a link can lead from one to the other.
func checkPurgedPools(n *decomNode, d *config.DecommissionNode) error {
	if !d.PurgeData || strings.EqualFold(d.Platform, "windows") || !n.uninstalls() {
		return nil
	}
	rec, err := vmpool.ReadRecord(n.conn)
	if err != nil {
		return err
	}
	dirs := [][2]string{{"data_dir", n.paths.DataDir}, {"log_dir", n.paths.LogDir}, {"apps_dir", n.paths.AppsDir}}
	dirs = slices.DeleteFunc(dirs, func(d [2]string) bool { return d[1] == "" })
	v := &nodeVM{rec: rec, beside: dirs}
	if err := v.look(n.conn); err != nil {
		return err
	}
	for i := range rec.Pools {
		e := &rec.Pools[i]
		for _, dir := range dirs {
			if vmpool.Under(v.dirs[e.Path].Real, v.real[dir[1]]) || vmpool.Under(e.Path, dir[1]) {
				return fmt.Errorf("purge_data deletes %s, but the VM pool %s (%s) is in %s. Take purge_data out of the entry and delete the files of Norca by hand",
					dir[0], e.Name, e.Path, dir[1])
			}
		}
	}
	return nil
}

// nameVMs warns of the VMs of Norca that still run on a node after its drain. Nothing of the
// uninstall ends them, as it does with the containers and the tasks.
func (r *Runner) nameVMs(conn connector.Connector, host string, pools *vmpool.Record) {
	if len(pools.Pools) == 0 {
		return
	}
	names, err := libvirt.Running(conn)
	names = slices.DeleteFunc(names, func(name string) bool { return !strings.HasPrefix(name, "norca-") })
	switch {
	case err != nil:
		r.printf("    [WARN] [%s] virsh did not answer, so nobody can say whether VMs of Norca still run there: %v\n", host, err)
	case len(names) > 0:
		r.printf("    [WARN] [%s] these VMs of Norca still run, and no agent looks after them any more: %s. End each one with virsh shutdown, or with virsh destroy if it does not end\n",
			host, strings.Join(names, ", "))
	}
}
