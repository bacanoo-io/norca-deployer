// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The file systems of the storage block in a restore. They come before the agents, as in an apply:
// step 1 decides about each disk, and the preparation of a node makes and mounts them.

// away is a file system that is not mounted at its directory.
type away struct{ device, mount string }

// unmounted finds the file systems of a server that are not mounted and that can have one of the
// directories. Without this look, a server whose disk is away seems to have no state.
func (r *Runner) unmounted(t *target, dirs []string) ([]away, error) {
	s := t.storage
	if s == nil {
		return nil, nil
	}
	var res []away
	add := func(device, mount string) {
		if a := (away{device, mount}); !slices.Contains(res, a) {
			res = append(res, a)
		}
	}
	holds := func(mount string) bool {
		return slices.ContainsFunc(dirs, func(dir string) bool { return dir == mount || strings.HasPrefix(dir, mount+"/") })
	}
	for i := range s.want {
		c := &s.want[i]
		if e := s.facts.Entries[c.Name]; e != nil && holds(c.Mount) && e.At == nil && e.Tags["UUID"] != "" {
			add(c.Device, c.Mount)
		}
	}
	// The records know those that the plan does not have, or has at another place.
	var known []disks.Entry
	for _, e := range s.known.Entries {
		if !e.Formatted || !holds(e.Mount) {
			continue
		}
		known = append(known, e)
		if two, ok := s.known.Conflicts[e.Name]; ok {
			known = append(known, two[1])
		}
	}
	if len(known) == 0 {
		return res, nil
	}
	uuids := make([]string, len(known))
	for i, e := range known {
		uuids[i] = e.UUID
	}
	at, err := disks.Places(t.conn, uuids)
	if err != nil {
		return nil, err
	}
	for _, e := range known {
		if slices.Contains(at[e.UUID], e.Mount) {
			continue
		}
		// The list beside the plan can be about the disk of a machine that is gone.
		here := strings.Contains(s.record, e.UUID)
		if !here {
			if here, err = t.conn.FileExists("/dev/disk/by-uuid/" + e.UUID); err != nil {
				return nil, err
			}
		}
		if here {
			add(e.Device, e.Mount)
		}
	}
	return res, nil
}

// refuseUnmounted stops before a server with a file system that nobody could look at.
func (s *restoreRun) refuseUnmounted(ts []*target, dirs func(*target) []string) error {
	var lines []string
	for _, t := range ts {
		list, err := s.r.unmounted(t, dirs(t))
		if err != nil {
			return fmt.Errorf("%s: %w", config.NodeKey(t.node), err)
		}
		for _, a := range list {
			lines = append(lines, fmt.Sprintf("%s: %s is not mounted at %s", config.NodeKey(t.node), a.device, a.mount))
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return fmt.Errorf("servers have file systems for their data that are not mounted, so nobody can tell whether they have the state of a cluster:\n - %s\n"+
		"Mount each one by hand, as `mount DEVICE DIRECTORY`, and run the restore again. "+
		"If a disk is gone for good, remove its line from %s, and give its entry in storage another name",
		strings.Join(lines, "\n - "), disks.FstabPath)
}

// checkDisks decides about each disk. An apply is no way on here: it would make an empty cluster.
func (s *restoreRun) checkDisks() error {
	return disksRefused(s.r.checkStorage(slices.Concat(s.masters, s.clients)))
}

func disksRefused(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w\nWhere this text says to apply, run the restore again, and no apply", err)
}

// readyDisks installs what the look at a disk needs, and decides again. A file system can be
// known only then.
func (s *restoreRun) readyDisks(ctx context.Context) error {
	all := slices.Concat(s.masters, s.clients)
	var lack []*target
	for _, t := range s.masters {
		if len(t.storage.missingTools()) > 0 {
			lack = append(lack, t)
		}
	}
	if err := s.r.storageTools(ctx, all); err != nil {
		return disksRefused(err)
	}
	if err := s.refuseUnmounted(lack, func(t *target) []string { return []string{raftDir(t)} }); err != nil {
		return fmt.Errorf("no server was started: %w", err)
	}
	return s.r.noteDisks(all)
}

// disksAgain decides about the disks of the servers as they are now.
func (s *restoreRun) disksAgain() error {
	s.r.eachNode(s.masters, func(t *target) {
		t.storageErr = s.r.readStorage(t)
		t.err = t.storageErr
	})
	if err := collect(s.masters); err != nil {
		return err
	}
	return s.checkDisks()
}

// noOldState looks once more after the preparation, which mounted the file systems. No agent
// starts with a state that is not of this restore.
func (s *restoreRun) noOldState() error {
	var errs []error
	for _, t := range s.masters {
		if t == s.first && s.begun >= stepStartFirst {
			continue // its agent ran in an earlier run
		}
		there, err := t.conn.FileExists(raftDir(t))
		switch key := config.NodeKey(t.node); {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		case there:
			errs = append(errs, fmt.Errorf("%s has the state of a cluster in %s, which came with its file system. "+
				"If this cluster is lost for good, move the directory away, and run the restore again", key, raftDir(t)))
		}
	}
	return errors.Join(errs...)
}
