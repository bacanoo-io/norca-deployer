// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The file systems of the plan (the storage block). An apply reads the disks of
// all nodes and decides about each entry (checkStorage) before it changes
// anything on any node. A node then gets its file systems as its first change,
// before the directories of Norca are made (prepareStorage).

// nodeStorage is what a run knows of the file systems of a node.
type nodeStorage struct {
	// want are the entries of the plan for the node.
	want []config.StorageConfig
	// known are the entries of the record on the node and of the one in the
	// list of installed nodes.
	known disks.Known
	// record is the text of the record on the node.
	record string
	// facts are nil if the run did not ask for the disks.
	facts *disks.Facts
	// fstab is read only for a node that has or gets a file system.
	fstab string
	// forgets: the records have an entry that known does not have any more.
	forgets bool
	// held are the entries whose line is gone from fstab and that cannot be forgotten
	// yet, by their name, each with the reason.
	held map[string]string
	// decided are the decisions by the name of the entry.
	decided map[string]disks.Decision
}

// readStorage reads the record of the file systems of a node and, if the plan
// has storage, its disks. It changes nothing.
func (r *Runner) readStorage(t *target) error {
	t.storage = nil
	if t.isWindows() || t.facts != nil && t.facts.Platform == "windows" {
		return nil
	}
	rec, text, err := disks.ReadRecord(t.conn)
	if err != nil {
		return err
	}
	s := &nodeStorage{record: text}
	s.known.Entries, s.known.Conflicts = disks.Merge(rec.Entries, r.notedStorage(t.node))
	t.storage = s
	if !t.leftOut {
		s.want = r.plan.StorageOf(t.node, t.isMaster)
	}
	if len(s.want)+len(s.known.Entries) > 0 {
		if s.fstab, err = disks.ReadFstab(t.conn); err != nil {
			return err
		}
		s.forget(r.plan, t, func(uuids []string) (map[string][]string, error) { return disks.Places(t.conn, uuids) })
	}
	if len(r.plan.Storage) == 0 {
		return nil
	}
	reqs := make([]disks.Request, 0, len(s.want))
	for _, c := range s.want {
		req := disks.Request{Name: c.Name, Device: c.Device, Mount: c.Mount, Empty: true}
		if rec := disks.Find(s.known.Entries, c.Name); rec != nil {
			req.UUID = rec.UUID
		}
		reqs = append(reqs, req)
	}
	s.facts, err = disks.Probe(t.conn, reqs)
	return err
}

// forget drops the entries that the plan does not have any more, whose line somebody
// took out of /etc/fstab, and that are not mounted: so a user ends the care of the
// deployer. One that is still mounted, or of which places cannot say where it is
// mounted, stays in the records. Without them a decommission with purge_data would take
// what is on the disk for the data of the node. The two records can name different file
// systems for an entry: then this is so for each of them.
func (s *nodeStorage) forget(plan *config.DeploymentPlan, t *target, places func(uuids []string) (map[string][]string, error)) {
	lines := disks.FstabEntries(s.fstab)
	var gone []disks.Entry
	var uuids []string
	hasLine := func(uuid string) bool {
		return slices.ContainsFunc(lines, func(l disks.Entry) bool { return l.UUID == uuid })
	}
	for _, e := range s.released(plan, t) {
		two, conflict := s.known.Conflicts[e.Name]
		switch {
		case hasLine(e.UUID):
		case conflict && hasLine(two[1].UUID):
			*disks.Find(s.known.Entries, e.Name) = two[1]
		default:
			gone, uuids = append(gone, e), append(uuids, e.UUID)
			if conflict {
				uuids = append(uuids, two[1].UUID)
			}
		}
	}
	if len(gone) == 0 {
		return
	}
	s.held = map[string]string{}
	at, err := places(uuids)
	for _, e := range gone {
		if two, ok := s.known.Conflicts[e.Name]; ok && len(at[e.UUID]) == 0 {
			e.UUID = two[1].UUID
		}
		switch {
		case err != nil:
			s.held[e.Name] = fmt.Sprintf("its line is gone from %s, but nobody can say whether the file system %s is still mounted (%v), so the deployer keeps its record. "+
				"The next apply that finds it unmounted forgets it", disks.FstabPath, e.UUID, err)
		case len(at[e.UUID]) > 0:
			s.held[e.Name] = fmt.Sprintf("its line is gone from %s, but the file system %s is still mounted at %s, so the deployer keeps its record. Unmount it (umount %s), and the next apply forgets it",
				disks.FstabPath, e.UUID, strings.Join(at[e.UUID], ", "), at[e.UUID][0])
		default:
			s.known.Entries = slices.DeleteFunc(s.known.Entries, func(o disks.Entry) bool { return o.Name == e.Name })
			s.forgets = true
		}
	}
}

// fstabWith is /etc/fstab with the lines for the entries. An entry that is held gets none,
// because the user took its line out.
func (s *nodeStorage) fstabWith(entries []disks.Entry) (string, error) {
	entries = slices.DeleteFunc(slices.Clone(entries), func(e disks.Entry) bool { return s.held[e.Name] != "" })
	return disks.Fstab(s.fstab, entries, s.facts.Systemd)
}

// notedStorage is what the list of installed nodes has about the file systems of
// a node.
func (r *Runner) notedStorage(n *config.NodeConfig) []disks.Entry {
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	if r.installed == nil {
		return nil
	}
	if e := r.installed.Nodes[config.NodeKey(n)]; e != nil {
		return slices.Clone(e.Storage)
	}
	return nil
}

// checkStorage decides about each entry of storage on each node of the run. One
// that cannot be done refuses the whole run, before the first change.
func (r *Runner) checkStorage(all []*target) error {
	if len(r.plan.Storage) == 0 {
		return nil
	}
	var problems []string
	for _, t := range all {
		s := t.storage
		if t.err != nil || t.leftOut || s == nil || len(s.want) == 0 {
			continue
		}
		s.decide()
		for i := range s.want {
			if err := s.decided[s.want[i].Name].Err; err != nil {
				problems = append(problems, fmt.Sprintf("node [%s]: storage[%s]: %v", t.node.Host, s.want[i].Name, agentDir(t, err)))
			}
		}
		// The line that somebody else wrote is found now, and not after the format.
		if _, err := s.fstabWith(s.entriesAfter()); err != nil {
			problems = append(problems, fmt.Sprintf("node [%s]: %v", t.node.Host, err))
		}
	}
	shared, unknown, takes := r.sharedDisks(all)
	for _, t := range all {
		for _, err := range shared[config.NodeKey(t.node)] {
			problems = append(problems, fmt.Sprintf("node [%s]: %v", t.node.Host, err))
		}
	}
	if len(unknown) > 0 {
		if err := r.refuseUnknown(unknown, takes); err != nil {
			problems = append(problems, err.Error())
		} else if len(takes) > 0 && r.firstWarning("disks unknown") {
			r.printf("    [WARN] storage: nobody knows the disks of %s. If one of these nodes sees a disk that this apply formats, its data there is lost, and nobody notices it\n",
				strings.Join(unknown, ", "))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("storage (no disk was changed):\n - %s", strings.Join(problems, "\n - "))
	}
	return nil
}

// refuseUnknown refuses to take a disk that nobody can compare with those of the
// unknown nodes. A run of all nodes has to know them. A limited one is
// asked for on purpose: it formats empty disks, but a file system that another node
// has mounted would be destroyed.
func (r *Runner) refuseUnknown(unknown []string, takes map[disks.Action]bool) error {
	const none = "nobody knows the disks of %s, so nobody can say whether one of these nodes has a disk of this apply too. "
	switch {
	case r.restoring && len(takes) > 0: // an apply would make an empty cluster
		return fmt.Errorf(none+"Bring these nodes back, or take them out of the plan", strings.Join(unknown, ", "))
	case r.Selection == nil && len(takes) > 0:
		return fmt.Errorf(none+"Bring these nodes back, or take them out of the plan. "+
			"Or run apply with --limit for the nodes with new disks, if you know that no other node sees these", strings.Join(unknown, ", "))
	case takes[disks.Adopt]:
		return fmt.Errorf(none+"A second node that mounts the file system destroys it, so none is taken over (adopt). "+
			"Run an apply that reads these nodes too", strings.Join(unknown, ", "))
	}
	return nil
}

// decide decides about each entry of the plan.
func (s *nodeStorage) decide() {
	s.decided = map[string]disks.Decision{}
	for i := range s.want {
		s.decided[s.want[i].Name] = disks.Decide(&s.want[i], s.known, s.facts)
	}
}

// entriesAfter are the entries of the record once all decisions are done.
func (s *nodeStorage) entriesAfter() []disks.Entry {
	res := slices.Clone(s.known.Entries)
	for i := range s.want {
		if d, ok := s.decided[s.want[i].Name]; ok && d.Err == nil {
			res = disks.Put(res, d.Entry)
		}
	}
	return res
}

// agentDir says what to do about a directory that is full because the agent has
// its data there. To move it away as that of another program would start the
// agent with no data.
func agentDir(t *target, err error) error {
	full, ok := errors.AsType[*disks.FullDirError](err)
	if !ok {
		return err
	}
	if data := t.paths.DataDir; data != full.Dir && !strings.HasPrefix(data, full.Dir+"/") && !strings.HasPrefix(full.Dir, data+"/") {
		return err
	}
	return fmt.Errorf("the directory %s is not empty (it has %s): the agent has its data there (data_dir %s). The deployer does not move the data of an agent. "+
		"Decommission the node and add it again with the disk. Or do it by hand: stop the agent, make the file system on the disk, copy the data to it, "+
		"move the old directory away, and set adopt: true", full.Dir, full.Has, t.paths.DataDir)
}

// sharedDisks refuses the disks that two nodes see, by the key of the node.
// unknown are the nodes that nobody can compare with, each with the reason, and takes
// how the run takes a disk that it did not have before: Format, Adopt.
func (r *Runner) sharedDisks(all []*target) (refused map[string][]error, unknown []string, takes map[disks.Action]bool) {
	var nodes []disks.Node
	takes = map[disks.Action]bool{}
	read := map[string]bool{}
	unread := map[string]error{}
	machines := map[string]bool{}
	for _, t := range all {
		s := t.storage
		if t.storageErr != nil {
			unread[config.NodeKey(t.node)] = t.storageErr
		}
		if t.err != nil || s == nil || s.facts == nil {
			continue
		}
		n := disks.Node{Name: config.NodeKey(t.node), Disks: s.facts.Disks, UUIDs: map[string]string{}}
		// A file system that the plan does not have here any more can move to
		// another node with its disk.
		here := r.plan.StorageOf(t.node, t.isMaster)
		for _, e := range s.known.Entries {
			if slices.ContainsFunc(here, func(c config.StorageConfig) bool { return c.Name == e.Name }) {
				n.UUIDs[e.Name] = e.UUID
			}
		}
		for i := range s.want {
			c := &s.want[i]
			d, ok := s.decided[c.Name]
			if !ok || d.Err != nil {
				continue
			}
			e := s.facts.Entries[c.Name]
			if d.Action == disks.Format || d.Action == disks.Adopt {
				takes[d.Action] = true
			}
			n.Uses = append(n.Uses, disks.Use{Name: c.Name, Device: c.Device, Path: e.Device, Action: d.Action, UUID: d.Entry.UUID, Below: e.Below})
		}
		nodes = append(nodes, n)
		read[n.Name], machines[machineOf(t.node)] = true, true
	}

	// The others: a node that does not answer, one that the run leaves out, one that
	// no apply has installed yet, and one that the plan does not have any more, but whose
	// agent still runs.
	noted := map[string]bool{}
	names := map[string]bool{} // of unknown
	add := func(key string, why any) {
		if !names[key] {
			names[key] = true
			unknown = append(unknown, fmt.Sprintf("%s (%v)", key, why))
		}
	}
	for key, err := range unread {
		add(key, err)
	}
	const never = "no apply has read its disks"
	r.installedMu.Lock()
	if r.installed != nil {
		for key, e := range r.installed.Nodes {
			if read[key] || machines[machineOf(&e.Node)] || e.Node.Platform == "windows" {
				continue
			}
			if len(e.Disks) == 0 {
				if !r.goneForGood(key, &e.Node) {
					add(key, never)
				}
				continue
			}
			noted[key] = true
			n := disks.Node{Name: key, Disks: e.Disks, UUIDs: map[string]string{}, Noted: true}
			for _, s := range e.Storage {
				n.UUIDs[s.Name] = s.UUID
			}
			nodes = append(nodes, n)
		}
	}
	r.installedMu.Unlock()
	for _, list := range [][]config.NodeConfig{r.plan.Inventory.Masters, r.plan.Inventory.Clients} {
		for i := range list {
			n := &list[i]
			if key := config.NodeKey(n); !read[key] && !noted[key] && !machines[machineOf(n)] && n.Platform != "windows" {
				add(key, never)
			}
		}
	}
	slices.Sort(unknown)
	return disks.Shared(nodes), unknown, takes
}

// goneForGood says whether the plan decommissions a node whose machine does not
// exist any more: it can have no disk.
func (r *Runner) goneForGood(key string, n *config.NodeConfig) bool {
	return slices.ContainsFunc(r.decom, func(d *config.DecommissionNode) bool {
		return d.Unreachable && config.EntryMeans(&d.NodeConfig, key, n.Host)
	})
}

// machineOf tells the machine of a node: two entries of the list can be one
// machine, when a node got another name.
func machineOf(n *config.NodeConfig) string {
	c := &n.Connection
	bastion := ""
	if c.Bastion != nil {
		bastion = *c.Bastion
	}
	return fmt.Sprintf("%s\x00%d\x00%s\x00%d", n.Host, c.SSHPort, bastion, c.ForwardPort)
}

// storageTools installs the tools for the disks on the nodes that lack one,
// and decides again: nobody can say that a disk is empty without them.
func (r *Runner) storageTools(ctx context.Context, all []*target) error {
	var lack []*target
	for _, t := range all {
		if t.err == nil && len(t.storage.missingTools()) > 0 {
			lack = append(lack, t)
		}
	}
	if len(lack) == 0 {
		return nil
	}
	r.eachNode(lack, func(t *target) {
		if ctx.Err() != nil {
			t.err = interrupted(ctx, "the packages for the disks")
			return
		}
		if t.err = r.installStorageTools(t); t.err == nil {
			t.err = r.readStorage(t)
		}
	})
	if err := collect(lack); err != nil {
		return fmt.Errorf("the packages for the disks (no disk was changed): %w", err)
	}
	if err := r.checkStorage(all); err != nil {
		return err
	}
	for _, t := range lack {
		if m := t.storage.missingTools(); len(m) > 0 {
			return fmt.Errorf("storage (no disk was changed): node [%s]: the commands %s are still missing after their packages were installed", t.node.Host, strings.Join(m, ", "))
		}
	}
	return nil
}

// mountsNow is the entry of the plan with a path of the node, when this run mounts its file system.
// It is nil when the file system is mounted already, and when the entry cannot be done.
func (s *nodeStorage) mountsNow(name string) *config.StorageConfig {
	if s == nil {
		return nil
	}
	name = path.Clean(name)
	var res *config.StorageConfig
	for i := range s.want {
		c := &s.want[i]
		if isBelow(name, path.Clean(c.Mount)) && (res == nil || len(c.Mount) > len(res.Mount)) {
			res = c
		}
	}
	if res == nil {
		return nil
	}
	if d, ok := s.decided[res.Name]; !ok || d.Err != nil || d.Action == disks.Keep {
		return nil
	}
	return res
}

// missingTools are the commands that the decisions wait for.
func (s *nodeStorage) missingTools() []string {
	if s == nil {
		return nil
	}
	var res []string
	for i := range s.want {
		if d := s.decided[s.want[i].Name]; d.Action == disks.NeedsTools {
			// The one for the format comes with the others, so that one
			// installation is enough.
			for _, m := range append(slices.Clone(d.Missing), disks.MkfsTool(s.want[i].Filesystem)) {
				if !slices.Contains(res, m) {
					res = append(res, m)
				}
			}
		}
	}
	return res
}

func (r *Runner) installStorageTools(t *target) error {
	names, err := disks.Packages(t.storage.missingTools())
	if err != nil {
		return err
	}
	manager := ""
	if t.facts != nil {
		manager = t.facts.PackageManager
	}
	cmd, err := disks.InstallCommand(manager, names)
	if err != nil {
		return err
	}
	list := strings.Join(names, ", ")
	if out, err := connector.Change(t.conn, "installs the packages "+list+" for the disks", cmd); err != nil {
		return fmt.Errorf("the packages %s cannot be installed: %w (output: %s)", list, err, strings.TrimSpace(out))
	}
	if t.preview() == nil {
		r.printf("    -> [%s] the packages for the disks are installed: %s\n", t.node.Host, list)
	}
	return nil
}

// noteDisks keeps the disks of the nodes that were read in the list of
// installed nodes, for the runs that do not reach them.
func (r *Runner) noteDisks(ts []*target) error {
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	changed := false
	for _, t := range ts {
		changed = r.keepDisks(t) || changed
	}
	if !changed {
		return nil
	}
	return r.saveInstalled()
}

// keepDisks writes the disks of a node into its entry of the list, and says
// whether that changed it.
func (r *Runner) keepDisks(t *target) bool {
	if r.installed == nil || t.err != nil || t.storage == nil || t.storage.facts == nil {
		return false
	}
	e := r.installed.Nodes[config.NodeKey(t.node)]
	if e == nil || reflect.DeepEqual(e.Disks, t.storage.facts.Disks) {
		return false
	}
	e.Disks = t.storage.facts.Disks
	return true
}

// prepareStorage does what checkStorage decided for a node: it makes the file
// systems, writes them into /etc/fstab and mounts them. It can stop at any
// point: the next apply finds by the records and by the disk itself what is done.
func (r *Runner) prepareStorage(t *target) error {
	s := t.storage
	if s == nil {
		if !t.isWindows() && len(r.plan.StorageOf(t.node, t.isMaster)) > 0 {
			return errors.New("storage: the disks of the node were not read")
		}
		return nil
	}
	r.warnReleased(t)
	if s.forgets {
		if err := r.saveStorage(t); err != nil {
			return err
		}
	}
	if len(s.want) == 0 {
		return nil
	}
	if p := t.preview(); p != nil {
		p.Unlist(disks.RecordPath) // a note of the deployer for itself
		if len(s.missingTools()) > 0 {
			if err := r.installStorageTools(t); err != nil {
				return err
			}
		}
	}
	for i := range s.want {
		c := &s.want[i]
		d, ok := s.decided[c.Name]
		switch {
		case d.Err != nil && t.preview() != nil:
			continue // checkStorage told why
		case d.Err != nil:
			return fmt.Errorf("storage[%s]: %w", c.Name, d.Err)
		case !ok:
			return fmt.Errorf("storage[%s]: nothing was decided about the disk", c.Name)
		}
		for _, w := range d.Warnings {
			if r.firstWarning("storage\x00" + config.NodeKey(t.node) + "\x00" + w) {
				r.printf("    [WARN] [%s] storage[%s]: %s\n", t.node.Host, c.Name, w)
			}
		}
		if err := r.applyStorage(t, c, d); err != nil {
			return fmt.Errorf("storage[%s]: %w", c.Name, err)
		}
	}
	return nil
}

// newDiskUUID stands for the UUID of a file system that an apply makes.
const newDiskUUID = "<made by the apply>"

// applyStorage does one decision.
func (r *Runner) applyStorage(t *target, c *config.StorageConfig, d disks.Decision) error {
	s := t.storage
	e := d.Entry
	switch d.Action {
	case disks.NeedsTools:
		if t.preview() == nil {
			return errors.New("the tools for the disk are missing")
		}
		then := "FORMATS it as " + c.Filesystem + " if it is empty"
		if rec := disks.Find(s.known.Entries, c.Name); rec != nil && rec.Formatted {
			then = "mounts its file system at " + c.Mount
		} else if c.Adopt {
			then = "takes over its file system"
		}
		_, _, err := disks.Run(t.conn, fmt.Sprintf("storage[%s]: looks at %s once these packages are there, and %s", c.Name, c.Device, then), "")
		return err
	case disks.Format:
		if e.UUID == "" {
			if e.UUID = disks.NewUUID(); t.preview() != nil {
				e.UUID = newDiskUUID
			}
		}
		what := fmt.Sprintf("storage[%s]: FORMATS %s as %s", c.Name, describeDisk(s.facts.Entries[c.Name], c.Device), c.Filesystem)
		if t.preview() == nil {
			r.printf("    -> [%s] %s\n", t.node.Host, what)
		}
		// The records come first. A run that stops after the format finds its file
		// system by them, and one that finds something else does not touch it.
		if err := r.recordStorage(t, e); err != nil {
			return err
		}
		if err := r.runDisk(t, what, disks.FormatCommand(&e)); err != nil {
			return err
		}
		e.Formatted = true
	case disks.Adopt, disks.Mount, disks.Keep:
	default:
		return fmt.Errorf("the action %q is unknown", d.Action)
	}
	if err := r.recordStorage(t, e); err != nil {
		return err
	}

	facts := s.facts.Entries[c.Name]
	what := fmt.Sprintf("storage[%s]: mounts %s at %s", c.Name, c.Device, c.Mount)
	if d.Action == disks.Adopt {
		what = fmt.Sprintf("storage[%s]: takes over the file system %s (%s) on %s at %s", c.Name, e.UUID, e.Filesystem, describeDisk(facts, c.Device), c.Mount)
		if t.preview() == nil {
			r.printf("    -> [%s] %s\n", t.node.Host, what)
		}
	}
	mounted := facts.At != nil
	if !mounted && t.preview() == nil {
		if err := r.runDisk(t, "locks the directory "+c.Mount, disks.LockCommand(c.Mount)); err != nil {
			return err
		}
	}
	if err := r.writeFstab(t, mounted); err != nil {
		return err
	}
	if mounted {
		if d.Action == disks.Adopt && t.preview() != nil {
			if err := r.runDisk(t, what, ""); err != nil { // only for the plan
				return err
			}
		}
		if d.Locks {
			return r.runDisk(t, fmt.Sprintf("storage[%s]: locks the directory below the mount %s", c.Name, c.Mount), disks.LockBelowCommand(c.Mount))
		}
		return nil
	}
	return r.runDisk(t, what,
		disks.MountCommand(&e, d.Leaves, t.facts != nil && t.facts.SELinuxActive()))
}

// describeDisk names a disk so that a person recognizes it.
func describeDisk(e *disks.EntryFacts, link string) string {
	parts := []string{}
	if e.Model != "" {
		parts = append(parts, e.Model)
	}
	if e.Size > 0 {
		parts = append(parts, diskSize(e.Size))
	}
	if e.Serial != "" {
		parts = append(parts, "serial number "+e.Serial)
	}
	return fmt.Sprintf("%s (%s)", link, strings.Join(append(parts, "now "+e.Device), ", "))
}

// diskSize writes a size as the makers of disks do.
func diskSize(n int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB", "PB"}
	v, i := float64(n), 0
	for ; v >= 1000 && i < len(units)-1; i++ {
		v /= 1000
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0") + " " + units[i]
}

// runDisk runs a script that changes a disk or a mount, and prints what it says.
func (r *Runner) runDisk(t *target, what, script string) error {
	logs, warnings, err := disks.Run(t.conn, what, script)
	for _, l := range logs {
		r.printf("    -> [%s] %s\n", t.node.Host, l)
	}
	for _, w := range warnings {
		r.printf("    [WARN] [%s] %s\n", t.node.Host, w)
	}
	return err
}

// recordStorage writes an entry into the record beside the plan and into the one
// on the node, in this order.
func (r *Runner) recordStorage(t *target, e disks.Entry) error {
	t.storage.known.Entries = disks.Put(t.storage.known.Entries, e)
	return r.saveStorage(t)
}

func (r *Runner) saveStorage(t *target) error {
	entries := t.storage.known.Entries
	noted := slices.Clone(entries)
	for name := range t.storage.held {
		// Nobody can say yet which of the two records is right, so each one keeps what it has.
		// The entry is gone if another one took its file system over.
		if two, ok := t.storage.known.Conflicts[name]; ok {
			if e := disks.Find(noted, name); e != nil {
				*e = two[1]
			}
		}
	}
	if err := r.noteStorage(t, noted); err != nil {
		return err
	}
	if t.preview() != nil {
		return nil
	}
	rec := &disks.Record{Entries: entries}
	if rec.Text() == t.storage.record {
		return nil
	}
	if err := r.runDisk(t, "the record of the file systems", disks.RecordCommand(t.storage.record, rec)); err != nil {
		return err
	}
	t.storage.record = rec.Text()
	return nil
}

// noteStorage writes the file systems of a node into the list of installed
// nodes.
func (r *Runner) noteStorage(t *target, entries []disks.Entry) error {
	if r.installed == nil || r.store == nil || t.preview() != nil {
		return nil
	}
	if err := r.recordInstalling(t); err != nil {
		return err
	}
	r.installedMu.Lock()
	defer r.installedMu.Unlock()
	e := r.installed.Nodes[config.NodeKey(t.node)]
	if slices.Equal(e.Storage, entries) {
		return nil
	}
	e.Storage = slices.Clone(entries)
	return r.saveInstalled()
}

// writeFstab brings the lines of the deployer in /etc/fstab up to date. reload
// has systemd read them: the script that mounts does it by itself.
func (r *Runner) writeFstab(t *target, reload bool) error {
	s := t.storage
	if t.preview() == nil {
		// A client waits for the servers, and somebody can have changed the file
		// since the checks.
		var err error
		if s.fstab, err = disks.ReadFstab(t.conn); err != nil {
			return err
		}
	}
	text, err := s.fstabWith(s.known.Entries)
	if err != nil {
		return err
	}
	if text == s.fstab {
		return nil
	}
	if p := t.preview(); p != nil {
		// The other lines are not of the deployer, and one can have a password.
		var dirs []string
		for _, e := range s.known.Entries {
			if e.Formatted {
				dirs = append(dirs, e.Mount)
			}
		}
		p.Explain(disks.FstabPath, "the lines of the deployer mount "+strings.Join(dirs, ", "))
	}
	mode := os.FileMode(s.facts.FstabMode)
	if mode == 0 {
		mode = 0o644
	}
	if _, err := connector.SyncFile(t.conn, disks.FstabPath, []byte(text), mode); err != nil {
		return err
	}
	s.fstab = text
	if !reload || t.preview() != nil {
		return nil
	}
	return r.runDisk(t, "systemd reads "+disks.FstabPath, disks.ReloadCommand)
}

// releasedText begins what is said about a file system that no entry gives the node any
// more. The entry can be gone from the plan, or it does not select the node.
func releasedText(e *disks.Entry) string {
	return fmt.Sprintf("storage[%s]: no entry of storage selects %s on this node any more", e.Name, e.Mount)
}

// warnReleased names the file systems that the plan does not give the node any more.
// They stay as they are.
func (r *Runner) warnReleased(t *target) {
	for _, e := range t.storage.released(r.plan, t) {
		if !r.firstWarning("storage\x00" + config.NodeKey(t.node) + "\x00" + e.Name) {
			continue
		}
		if why := t.storage.held[e.Name]; why != "" {
			r.printf("    [WARN] [%s] %s, and %s\n", t.node.Host, releasedText(&e), why)
		} else {
			r.printf("    [WARN] [%s] %s. The deployer leaves the file system %s as it is and does not care for it. "+
				"If you do not need it any more, unmount it and remove its line from %s\n",
				t.node.Host, releasedText(&e), e.UUID, disks.FstabPath)
		}
	}
}

// released are the entries of the record that the plan does not give the node.
func (s *nodeStorage) released(plan *config.DeploymentPlan, t *target) []disks.Entry {
	want := plan.StorageOf(t.node, t.isMaster)
	var res []disks.Entry
	for _, e := range s.known.Entries {
		if !slices.ContainsFunc(want, func(c config.StorageConfig) bool { return c.Name == e.Name || c.Mount == e.Mount }) {
			res = append(res, e)
		}
	}
	return res
}

// leavingStorage are the file systems on a node that the plan decommissions. The
// lines in /etc/fstab count too: when both records are lost, they still say that
// purge_data must not delete what is mounted there.
func (r *Runner) leavingStorage(conn connector.Connector, d *config.DecommissionNode) ([]disks.Entry, error) {
	rec, _, err := disks.ReadRecord(conn)
	if err != nil {
		return nil, fmt.Errorf("%w (nothing was deleted)", err)
	}
	var noted []disks.Entry
	if r.installed != nil {
		if e := r.installed.Nodes[leavingKey(r.installed, d)]; e != nil {
			noted = e.Storage
		}
	}
	res, conflicts := disks.Merge(rec.Entries, noted)
	for _, name := range slices.Sorted(maps.Keys(conflicts)) {
		res = append(res, conflicts[name][1])
	}
	text, err := disks.ReadFstab(conn)
	if err != nil {
		return nil, fmt.Errorf("%w (nothing was deleted)", err)
	}
	for _, e := range disks.FstabEntries(text) {
		if !slices.ContainsFunc(res, func(o disks.Entry) bool { return o.UUID == e.UUID && o.Mount == e.Mount }) {
			res = append(res, e)
		}
	}
	return res, nil
}

// onStorage says whether a directory is on one of the file systems.
func onStorage(dir string, entries []disks.Entry) bool {
	return slices.ContainsFunc(entries, func(e disks.Entry) bool { return dir == e.Mount || strings.HasPrefix(dir, e.Mount+"/") })
}

// staysOnDisk ends the line of a preview about such a file system.
const staysOnDisk = " stays on its disk with all its data"

// leavingStorageLines are the lines of a preview for the file systems of a node
// that leaves.
func leavingStorageLines(entries []disks.Entry) string {
	var b strings.Builder
	for _, e := range entries {
		b.WriteString("log " + connector.ShellQuote(fmt.Sprintf("%s is unmounted: the file system %s%s", e.Mount, e.UUID, staysOnDisk)) + "\n")
	}
	return b.String()
}
