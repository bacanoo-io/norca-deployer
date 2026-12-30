// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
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
		v.want = r.plan.VM.Pools
	}
	if v.dirs, err = vmpool.Probe(t.conn, v.paths()); err != nil {
		return err
	}
	t.vm = v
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
	case d.Lost != "":
		return fail("%s is in /etc/fstab, but it is not mounted. %s. Mount it, and apply again", d.Lost, fills)
	case before != nil && d.Mount != before.Mount && vmpool.Under(before.Mount, d.Mount):
		return fail("the pool was on the file system that was mounted at %s, and it is not mounted now. %s. Mount it, and apply again. "+
			"If the pool does not have this file system any more, delete %s on the node", before.Mount, fills, vmpool.RecordPath)
	case d.Other:
		return fail("%s is no directory", p.Path)
	case d.Exists && d.Mode == 0:
		return fail("the directory %s has the mode 0000, as the storage block leaves it below a mount. %s. "+
			"Mount the file system, or unlock the directory (chattr -i, chmod 0755)", p.Path, fills)
	case d.Has != "" && !d.Pool && before == nil:
		return fail("the directory %s is no pool of Norca, and it has other files (%s). Take a directory of its own, for example %s/norca-vms",
			p.Path, d.Has, strings.TrimSuffix(p.Path, "/"))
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
		if r.waitsForMount(t, e.Path) != "" {
			continue // prepareVMPools comes back when it is mounted
		}
		switch {
		case d.Lost != "" || d.Mount != e.Mount:
			warn(e, "the pool is not in the plan any more, and its file system (%s) is not mounted. So nobody can say whether VMs have disks in it", e.Mount)
		case d.VMs > 0:
			errs = append(errs, fmt.Errorf("vm.pools[%s]: the pool is not in the plan any more, but %s in it (%s/vms). The VM driver would lose them. "+
				"Put the pool back into the plan. Then drain the node, take the pool out when the VMs are gone, and apply again. "+
				"Delete by hand what then is left in %s/vms", e.Name, disksOf(d.VMs), e.Path, e.Path))
		case d.Exists:
			warn(e, "the pool is not in the plan any more. The directory %s stays, with the images in it. Delete it by hand if you do not need it", e.Path)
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
// after the file systems of the storage block.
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
	if len(waits) > 0 && preview == nil {
		var err error
		if v.dirs, err = vmpool.Probe(t.conn, v.paths()); err != nil {
			return fmt.Errorf("vm: %w", err)
		}
		clear(waits)
	}
	// Now the file systems are mounted. A restore comes here without checkVM.
	if err := errors.Join(r.leavingPools(t)...); err != nil {
		if preview != nil {
			return nil // checkVM told why
		}
		return err
	}

	rec := &vmpool.Record{}
	for i := range v.want {
		p := &v.want[i]
		d := v.dirs[p.Path]
		mount := waits[p.Path]
		if mount == "" {
			if err := v.check(p); err != nil {
				if preview != nil {
					return nil // checkVM told why
				}
				return err
			}
			mount = d.Mount
			if d.Closed != "" && r.firstWarning("vm\x00"+config.NodeKey(t.node)+"\x00"+p.Path) {
				r.printf("    [WARN] [%s] vm.pools[%s]: only the owner or the group of %s can pass it, so QEMU cannot reach %s. A directory above a pool needs the mode 0711 or 0755\n",
					t.node.Host, p.Name, d.Closed, p.Path)
			}
		}
		rec.Pools = append(rec.Pools, vmpool.Entry{VMPool: *p, Mount: mount})
	}
	// The record comes first. It says only where the pool is, so it does no harm if the
	// apply stops here.
	if err := r.recordPools(t, rec); err != nil {
		return err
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
