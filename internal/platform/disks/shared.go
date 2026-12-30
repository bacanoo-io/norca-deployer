// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"fmt"
	"slices"
)

// Node is what the check for shared disks knows of a node.
type Node struct {
	Name string
	// Disks are all disks that the node sees, also those of no entry.
	Disks []Disk
	// Uses are the entries that the run decided about.
	Uses []Use
	// UUIDs are the file systems of its records, by the name of the entry.
	UUIDs map[string]string
	// Noted: the run did not read the node. This is what the last apply noted.
	Noted bool
}

// Use is an entry with its disk.
type Use struct {
	Name, Device, Path string
	Action             Action
	UUID               string
	// Below are the names in Disks that the device is on.
	Below []string
}

// Shared refuses the disks that two nodes see, by WWN or serial number. The
// lock of the format and the kernel protect a disk only from programs of the same
// node, so a second node could write to it at the same time. nodes are those of
// the run with what they said, and others with what the last apply noted. The
// result has the errors by the name of the node.
func Shared(nodes []Node) map[string][]error {
	res := map[string][]error{}
	for i := range nodes {
		n := &nodes[i]
		for j := range n.Uses {
			u := &n.Uses[j]
			if err := n.twice(u, n.Uses[:j]); err != nil {
				res[n.Name] = append(res[n.Name], err)
				continue
			}
			for k := range nodes {
				if o := &nodes[k]; o != n {
					if err := n.sharedWith(u, o); err != nil {
						res[n.Name] = append(res[n.Name], err)
						break
					}
				}
			}
		}
	}
	return res
}

// takes says whether the run takes the disk now. One that it took earlier was
// compared then.
func (u *Use) takes() bool { return u.Action == Format || u.Action == Adopt }

func (n *Node) disk(name string) *Disk {
	if i := slices.IndexFunc(n.Disks, func(d Disk) bool { return d.Name == name }); i >= 0 {
		return &n.Disks[i]
	}
	return nil
}

// twice refuses a disk that two entries of a node have by different links, one
// that the node reaches by two ways, and one without an identity.
func (n *Node) twice(u *Use, before []Use) error {
	for i := range before {
		if before[i].Path == u.Path {
			return fmt.Errorf("storage[%s] and storage[%s] are the same disk %s", before[i].Name, u.Name, u.Path)
		}
	}
	if !u.takes() {
		return nil
	}
	if len(u.Below) == 0 {
		return fmt.Errorf("storage[%s]: nobody can say which disk %s is on", u.Name, u.Device)
	}
	for _, name := range u.Below {
		d := n.disk(name)
		if d == nil || len(d.WWNs)+len(d.Serials) == 0 {
			return fmt.Errorf("storage[%s]: the disk %s tells neither a WWN nor a serial number, so nobody can say whether another node has it too", u.Name, name)
		}
		for i := range n.Disks {
			o := &n.Disks[i]
			if !slices.Contains(u.Below, o.Name) && sameDisk(d, o) != "" {
				return fmt.Errorf("storage[%s]: the node has the disk %s a second time as %s (%s)", u.Name, name, o.Name, sameDisk(d, o))
			}
		}
	}
	return nil
}

func (n *Node) sharedWith(u *Use, o *Node) error {
	if u.UUID != "" {
		for name, uuid := range o.UUIDs {
			if uuid == u.UUID {
				return fmt.Errorf("storage[%s]: the file system %s is also storage[%s] of the node %s. Two nodes must not mount it", u.Name, u.UUID, name, o.Name)
			}
		}
	}
	if !u.takes() {
		return nil
	}
	for _, name := range u.Below {
		d := n.disk(name)
		for i := range o.Disks {
			if by := sameDisk(d, &o.Disks[i]); by != "" {
				noted := ""
				if o.Noted {
					noted = ". This is from the last apply: this run did not read that node"
				}
				return fmt.Errorf("storage[%s]: the node %s sees the disk %s too, as %s (%s). The deployer takes only disks that one node has. "+
					"If these are different disks, for example of virtual machines, give each a serial number of its own%s",
					u.Name, o.Name, u.Device, o.Disks[i].Name, by, noted)
			}
		}
	}
	return nil
}

// sameDisk names the identity that two disks have in common, "" for none. The serial
// number counts only if one of them has no WWN: that of an NVMe disk belongs to its
// controller, and each of its namespaces is a disk of its own.
func sameDisk(a, b *Disk) string {
	for _, id := range a.WWNs {
		if slices.Contains(b.WWNs, id) {
			return "WWN " + id
		}
	}
	if len(a.WWNs) > 0 && len(b.WWNs) > 0 {
		return ""
	}
	for _, id := range a.Serials {
		if slices.Contains(b.Serials, id) {
			return "serial number " + id
		}
	}
	return ""
}
