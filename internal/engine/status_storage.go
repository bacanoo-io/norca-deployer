// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// decideStorage decides about the disks of the nodes that were asked, as an apply
// would do it now.
func (s *statusRun) decideStorage(asked []*nodeState) {
	if len(s.plan.Storage) == 0 {
		return
	}
	var ts []*target
	for _, n := range asked {
		if !n.asked {
			continue
		}
		if n.storageErr == nil && n.storage != nil {
			n.storage.decide()
		}
		ts = append(ts, n.target)
	}
	shared, unknown, takes := s.sharedDisks(ts)
	s.sharedDiskErrs = shared
	if len(unknown) > 0 {
		s.unknownDisksErr = s.refuseUnknown(unknown, takes)
	}
}

// sayStorage says how the file systems of the storage block are on a node.
func (s *statusRun) sayStorage(d *lineDraft, n *nodeState) {
	if n.storageErr != nil {
		d.say(LevelError, "storage: %v", n.storageErr)
		return
	}
	st := n.storage
	if st == nil {
		return
	}
	made := true
	for i := range st.want {
		c := &st.want[i]
		dec := st.decided[c.Name]
		made = made && dec.Action == disks.Keep
		switch {
		case dec.Err != nil:
			d.say(LevelError, "storage[%s]: an apply refuses it: %v", c.Name, agentDir(n.target, dec.Err))
		case s.unknownDisksErr != nil && (dec.Action == disks.Format || dec.Action == disks.Adopt):
			d.say(LevelError, "storage[%s]: an apply refuses it: %v", c.Name, s.unknownDisksErr)
		case dec.Action == disks.Keep:
			d.say(LevelOK, "storage[%s] mounted at %s", c.Name, c.Mount)
			if dec.Locks {
				d.say(LevelWarn, "storage[%s]: the directory below the mount %s is not locked: the next apply locks it", c.Name, c.Mount)
			}
			for _, w := range dec.Warnings {
				d.say(LevelWarn, "storage[%s]: %s", c.Name, w)
			}
		case dec.Action == disks.Format:
			d.say(LevelWarn, "storage[%s]: the next apply FORMATS %s as %s", c.Name, describeDisk(st.facts.Entries[c.Name], c.Device), c.Filesystem)
		case dec.Action == disks.NeedsTools:
			d.say(LevelWarn, "storage[%s]: the commands %s are missing, so nobody can tell what is on %s. The next apply installs them",
				c.Name, strings.Join(dec.Missing, ", "), c.Device)
		case dec.Action == disks.Mount:
			d.say(LevelError, "storage[%s] is not mounted at %s: the next apply mounts it", c.Name, c.Mount)
		default:
			d.say(LevelWarn, "storage[%s]: the next apply takes over the file system on %s for %s", c.Name, c.Device, c.Mount)
		}
	}
	if len(st.want) > 0 && made {
		if text, err := st.fstabWith(st.entriesAfter()); err != nil {
			d.say(LevelError, "storage: an apply refuses it: %v", err)
		} else if text != st.fstab {
			d.say(LevelWarn, "storage: the lines in %s are not those of the deployer: the next apply writes them", disks.FstabPath)
		}
	}
	if errs := s.sharedDiskErrs[config.NodeKey(n.node)]; len(errs) > 0 {
		d.say(LevelError, "an apply refuses it: %v", errors.Join(errs...))
	}
	for _, e := range st.released(s.plan, n.target) {
		if why := st.held[e.Name]; why != "" {
			d.say(LevelWarn, "storage[%s] is not in the plan any more: %s", e.Name, why)
			continue
		}
		d.say(LevelWarn, "storage[%s] is not in the plan any more, and the deployer does not care for its file system at %s", e.Name, e.Mount)
	}
}
