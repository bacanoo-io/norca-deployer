// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The file systems that the deployer made on a machine have a record there, and lines in a marked
// part of /etc/fstab. Both and what is mounted have to say the same: then an apply of the plan with
// these file systems changes nothing on them. Otherwise it would mount one below an agent that runs,
// or stop. Nobody can say then what the plan should have, so the machine is not taken over.

// storageHelp is what an operator can do about a file system that does not fit its record.
const storageHelp = "Repair it on the machine. Or take it out of the care of the deployer: remove its entry from " + disks.RecordPath +
	" and its line from the part of the deployer in " + disks.FstabPath + ", and write a line of your own outside of this part. Then import the cluster again"

// readStorage reads the file systems that the deployer made or adopted on the machine.
func (m *machine) readStorage() error {
	if m.windows {
		return nil
	}
	rec, _, err := disks.ReadRecord(m.conn)
	if err != nil {
		return err
	}
	fstab, err := disks.ReadFstab(m.conn)
	if err != nil {
		return err
	}
	lines := disks.FstabEntries(fstab)
	entries, err := m.inFstab(rec.Entries, lines)
	if err != nil {
		return err
	}
	for _, l := range lines {
		if !slices.ContainsFunc(entries, func(e disks.Entry) bool { return e.UUID == l.UUID }) {
			return fmt.Errorf("the part of the deployer in %s has the file system %s at %s, and %s does not have it. A line is no proof that the deployer made the file system, and the next apply can remove it. "+
				"Move the line out of this part, and import the cluster again", disks.FstabPath, l.UUID, l.Mount, disks.RecordPath)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	return m.askDisks(entries, fstab)
}

// inFstab are the entries of a record that have their line in /etc/fstab. Without it somebody ended
// the care of the deployer, and an apply forgets the entry as soon as it is not mounted. One that a
// format did not finish has no line either.
func (m *machine) inFstab(record, lines []disks.Entry) (entries []disks.Entry, err error) {
	var gone []disks.Entry
	var uuids []string
	for _, e := range record {
		i := slices.IndexFunc(lines, func(l disks.Entry) bool { return l.UUID == e.UUID })
		switch {
		case i < 0:
			gone, uuids = append(gone, e), append(uuids, e.UUID)
		case lines[i].Mount != e.Mount || lines[i].Filesystem != e.Filesystem:
			return nil, fmt.Errorf("storage[%s] is %s at %s in %s, and %s at %s in %s. %s",
				e.Name, e.Filesystem, e.Mount, disks.RecordPath, lines[i].Filesystem, lines[i].Mount, disks.FstabPath, storageHelp)
		default:
			entries = append(entries, e)
		}
	}
	if len(gone) == 0 {
		return entries, nil
	}
	at, err := disks.Places(m.conn, uuids)
	if err != nil {
		return nil, err
	}
	for _, e := range gone {
		if places := at[e.UUID]; len(places) > 0 {
			return nil, fmt.Errorf("storage[%s] has no line in the part of the deployer in %s, but its file system %s is mounted at %s. %s",
				e.Name, disks.FstabPath, e.UUID, strings.Join(places, ", "), storageHelp)
		}
		m.forgotten = append(m.forgotten, e.Name)
	}
	return entries, nil
}

// askDisks compares the entries with what is mounted, as an apply does.
func (m *machine) askDisks(entries []disks.Entry, fstab string) error {
	var list []config.StorageConfig
	var asked []disks.Request
	for _, e := range entries {
		list = append(list, config.StorageConfig{Name: e.Name, Device: e.Device, Filesystem: e.Filesystem, Mount: e.Mount})
		asked = append(asked, disks.Request{Name: e.Name, Device: e.Device, Mount: e.Mount})
	}
	if err := config.CheckStorage(list); err != nil {
		return fmt.Errorf("no plan can have what %s has: %w. %s", disks.RecordPath, err, storageHelp)
	}
	facts, err := disks.Probe(m.conn, asked)
	if err != nil {
		return err
	}
	if _, err := disks.Fstab(fstab, entries, facts.Systemd); err != nil {
		return err
	}
	for i := range list {
		c := &list[i]
		var why string
		switch d := disks.Decide(c, disks.Known{Entries: entries}, facts); {
		case facts.Entries[c.Name].At == nil:
			why = "nothing is mounted at " + c.Mount
		case d.Err != nil:
			why = d.Err.Error()
		case d.Action == disks.NeedsTools:
			why = "nobody can say what is mounted at " + c.Mount + ", because the machine has no " + strings.Join(d.Missing, " and no ")
		case d.Action == disks.Keep:
			m.Storage = append(m.Storage, entries[i])
			continue
		default:
			why = "an apply would change it"
		}
		return fmt.Errorf("storage[%s] is not as %s says: %s. %s", c.Name, disks.RecordPath, why, storageHelp)
	}
	m.Disks = facts.Disks
	return nil
}

// storageNotes says which entries of the record are not in the plan.
func (m *machine) storageNotes() {
	for _, name := range m.forgotten {
		m.notes = append(m.notes, fmt.Sprintf("%s on %s has storage[%s], which is not mounted and has no line in %s. So it is not in the plan, and an apply forgets it. What is on the disk stays",
			disks.RecordPath, m.Name, name, disks.FstabPath))
	}
}

// storage puts the file systems of the nodes into the plan. An entry has its nodes by name, so that
// a new node gets none of them.
func (m *mapper) storage(p *config.DeploymentPlan) {
	var names []string
	nodes := map[string][]*nodePlan{}
	for _, n := range m.nodes {
		for _, e := range n.Storage {
			if nodes[e.Name] == nil {
				names = append(names, e.Name)
			}
			nodes[e.Name] = append(nodes[e.Name], n)
		}
	}
	for _, name := range names {
		if c := storageEntry(name, nodes[name]); c != nil {
			p.Storage = append(p.Storage, *c)
		} else {
			m.failed = true
		}
	}
}

// storageEntry is the entry of the plan for the nodes that have it. The plan has one directory and
// one type for all of them, and an apply never changes these on a node. So a node with another one gets
// an Error, and there is no entry yet. The servers decide, because a plan needs each of them.
func storageEntry(name string, nodes []*nodePlan) *config.StorageConfig {
	what := func(n *nodePlan) string {
		e := disks.Find(n.Storage, name)
		return e.Filesystem + " at " + e.Mount
	}
	first := slices.DeleteFunc(slices.Clone(nodes), func(n *nodePlan) bool { return n.Role != RoleServer })
	if len(first) == 0 {
		first = nodes
	}
	common := most(first, what)
	e := disks.Find(nodes[0].Storage, name)
	c := &config.StorageConfig{Name: name, Device: e.Device, Filesystem: e.Filesystem, Mount: e.Mount}
	fits := true
	for _, n := range nodes {
		if own := what(n); own != common {
			n.Error = fmt.Sprintf("storage[%s] is %s here, and %s on other nodes. A plan has one directory and one type for all nodes of an entry. %s", name, own, common, storageHelp)
			fits = false
		}
		c.Hosts = append(c.Hosts, n.Name)
		if disks.Find(n.Storage, name).Device != c.Device {
			c.Device = ""
		}
	}
	if !fits {
		return nil
	}
	if c.Device == "" {
		for _, n := range nodes {
			if n.entry.StorageDevices == nil {
				n.entry.StorageDevices = map[string]string{}
			}
			n.entry.StorageDevices[name] = disks.Find(n.Storage, name).Device
		}
	}
	return c
}
