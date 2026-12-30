// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Action is what an apply does with an entry on a node.
type Action string

// The actions. The zero value does nothing and is no decision.
const (
	Keep       Action = "keep"   // it is mounted
	Mount      Action = "mount"  // the deployer made the file system earlier
	Adopt      Action = "adopt"  // somebody else made it, and the plan says adopt
	Format     Action = "format" // the disk is empty
	NeedsTools Action = "tools"  // nobody can say it before the packages are there
)

// Decision is what happens with an entry. Err is why the run stops, and then
// there is no Action.
type Decision struct {
	Action Action
	Err    error
	// Entry is what the record has after the action. A new file system has no
	// UUID yet.
	Entry Entry
	// Missing are the commands to install, for NeedsTools.
	Missing []string
	// Leaves is the directory of the entry that a change of mount leaves, "" for
	// none.
	Leaves string
	// Locks: the file system is mounted, and the directory below is not locked yet.
	Locks bool
	// Warnings are what a user has to know although the run goes on.
	Warnings []string
}

// Known is what the records say about the entries of a node, see Merge.
type Known struct {
	Entries   []Entry
	Conflicts map[string][2]Entry
}

// Decide says what happens with one entry of a node. It gives Format only if
// every check of an empty disk said ok and no record speaks against it. Each
// fault, each answer that is missing and each contradiction is an error.
func Decide(c *config.StorageConfig, known Known, f *Facts) Decision {
	e := f.Entries[c.Name]
	if e == nil {
		return stop("the node said nothing about the disk")
	}
	rec := Find(known.Entries, c.Name)
	if rec != nil {
		r := *rec
		rec = &r
	}
	if two, ok := known.Conflicts[c.Name]; ok {
		// Two deployers chose a UUID each. The disk says which one was used.
		switch uuid := e.Tags["UUID"]; {
		case uuid != "" && uuid == two[0].UUID:
			rec = &two[0]
		case uuid != "" && uuid == two[1].UUID:
			rec = &two[1]
		case two[0].Formatted || two[1].Formatted:
			return stop("the record on the node (%s) and the one beside the plan name different file systems (%s and %s), and the disk %s has neither: "+
				"nothing was changed. Find out which of them is right", RecordPath, two[0].UUID, two[1].UUID, c.Device)
		}
	}
	d := decide(c, rec, known, f, e)
	if d.Err != nil {
		return Decision{Err: d.Err}
	}
	return d
}

func stop(format string, args ...any) Decision { return Decision{Err: fmt.Errorf(format, args...)} }

func decide(c *config.StorageConfig, rec *Entry, known Known, f *Facts, e *EntryFacts) Decision {
	switch {
	case rec != nil && rec.Formatted && rec.Filesystem != c.Filesystem:
		return neverAgain(c, rec, rec.Filesystem)
	case e.NoDevice != "" && rec != nil && rec.Formatted:
		return stop("the disk %s with the file system %s is not there (%s): it was taken out, or it is broken. Nothing was changed. %s",
			c.Device, rec.UUID, e.NoDevice, replaced)
	case e.NoDevice != "":
		return stop("the disk %s is not there: %s (ls -l %s shows the disks of the node)", c.Device, e.NoDevice, config.ByIDDir)
	case e.Device == "" || e.Number == "":
		return stop("the disk %s could not be read", c.Device)
	case e.MountsUnknown:
		return stop("the mounts of the node could not be read")
	}

	uuid, kind := e.Tags["UUID"], e.Tags["TYPE"]
	ours := rec != nil && uuid != "" && uuid == rec.UUID
	if e.At != nil {
		if tools := missing(f, "timeout", "blkid"); uuid == "" && len(tools) > 0 {
			return Decision{Action: NeedsTools, Missing: tools, Entry: entryOf(c, rec, "")}
		}
		return mounted(c, rec, f, e, ours)
	}
	if len(e.MountedAt) > 0 {
		if ours && rec.Mount != c.Mount && slices.Contains(e.MountedAt, rec.Mount) {
			return stop("the file system is mounted at %s, and the plan has the mount %s: stop the programs that use it, unmount it (umount %s), and apply again",
				rec.Mount, c.Mount, rec.Mount)
		}
		return stop("the disk %s (%s) is mounted at %s", c.Device, e.Device, strings.Join(e.MountedAt, ", "))
	}
	if e.Locked {
		return stop("another program has the lock of the disk %s (%s). Perhaps the format of an earlier apply still runs: wait until it has ended, and apply again", c.Device, e.Device)
	}
	if err := freeDir(c.Mount, e); err != nil {
		return Decision{Err: err}
	}
	hasData, notEmpty := empty(c, rec, e)
	if tools := missing(f, "timeout", "awk", "readlink", "ls", "stat", "xargs", "lsblk", "blkid", "flock", "mount", "umount"); len(tools) > 0 {
		// With a record or adopt the data can be the right file system, and only
		// the tools can tell.
		if hasData && rec == nil && !c.Adopt {
			return Decision{Err: notEmpty}
		}
		return Decision{Action: NeedsTools, Missing: tools, Entry: entryOf(c, rec, "")}
	}
	if e.BlkidError != "" {
		return stop("the disk %s (%s) cannot be read, so it counts as a disk with data: blkid: %s", c.Device, e.Device, e.BlkidError)
	}

	if f.UUIDsUnknown {
		return stop(uuidsUnknown)
	}
	if rec != nil && !ours && !rec.Formatted {
		if others := f.others(e, rec.UUID); len(others) > 0 {
			return stop("an earlier apply chose the UUID %s for this entry, and the disk %s has it now: a format finished after the apply had stopped, "+
				"and the plan has the disk %s (%s). Nothing was changed. If %[2]s is the right disk, write its device into the plan. "+
				"If not, clean it by hand, or give the entry another name", rec.UUID, strings.Join(others, ", "), c.Device, e.Device)
		}
	}
	if ours || c.Adopt {
		// A virtual machine that has the raw disk and the node must not have the file system at the same time.
		if r := e.Checks["programs"]; r.State != checkOK {
			return stop("the disk %s (%s) is not mounted, because nobody can be sure that no program uses it: %s", c.Device, e.Device, cmp.Or(usedBy(r.Detail), "the check gave no answer"))
		}
	}
	if ours {
		if err := f.onlyOne(e, uuid); err != nil {
			return Decision{Err: err}
		}
		if kind == rec.Filesystem && kind != c.Filesystem {
			return neverAgain(c, rec, kind)
		}
		if kind != c.Filesystem {
			return stop("the disk %s has the UUID %s of the record, but a file system of the type %q: nothing was changed", c.Device, uuid, kind)
		}
		d := Decision{Action: Mount, Entry: entryOf(c, rec, uuid)}
		d.Entry.Formatted = true
		if rec.Mount != c.Mount {
			d.Leaves = rec.Mount
		}
		return d
	}
	if rec != nil && rec.Formatted {
		return stop("the record names the file system %s, and the disk %s (%s) has %s: the disk was changed, or it is broken. Nothing was changed. %s",
			rec.UUID, c.Device, e.Device, content(e), replaced)
	}
	if uuid != "" && kind != "" && !c.Adopt {
		if o := byUUID(known.Entries, uuid); o != nil {
			return stop("the disk %s has the file system of storage[%s]: give the entry this name again, or set adopt: true", c.Device, o.Name)
		}
	}
	if c.Adopt {
		return adopted(c, f, e)
	}
	if hasData {
		return Decision{Err: notEmpty}
	}
	if c.Filesystem == config.FilesystemXFS && notEmpty == nil && e.Size > 0 && e.Size < leastXFS {
		return stop("the disk %s (%s) has %d MiB, which is too small for xfs (the least is %d MiB): take filesystem: ext4, or a larger disk",
			c.Device, e.Device, e.Size>>20, leastXFS>>20)
	}
	if tools := missing(f, "od", "dd", "wipefs", "blockdev", MkfsTool(c.Filesystem)); len(tools) > 0 {
		return Decision{Action: NeedsTools, Missing: tools, Entry: entryOf(c, rec, "")}
	}
	if notEmpty != nil {
		return Decision{Err: notEmpty}
	}
	res := Decision{Action: Format, Entry: entryOf(c, rec, "")}
	if rec != nil && rec.Device == c.Device {
		// The run before stopped before the format. Another disk gets another UUID: nobody
		// knows whether a format of the first one still ends.
		res.Entry.UUID = rec.UUID
	}
	return res
}

const uuidsUnknown = "nobody can say whether another disk of the node has the same UUID, because lsblk gave no answer"

const replaced = "If the disk was replaced and its data is not needed, give the entry another name: the deployer then takes it for a new one"

// leastXFS is the size below which mkfs.xfs refuses a disk. A plan has to say it
// before the disks of other nodes are formatted.
const leastXFS = 300 << 20

// neverAgain refuses a change of filesystem on a disk that has one already.
func neverAgain(c *config.StorageConfig, rec *Entry, kind string) Decision {
	return stop("the plan has filesystem %s, and the deployer made or adopted %s on %s: a file system is never made again. Write filesystem: %s",
		c.Filesystem, kind, rec.Device, kind)
}

// entryOf is the record of the entry.
func entryOf(c *config.StorageConfig, rec *Entry, uuid string) Entry {
	res := Entry{Name: c.Name, Device: c.Device, UUID: uuid, Filesystem: c.Filesystem, Mount: c.Mount}
	if rec != nil {
		res.Adopted = rec.Adopted
	}
	return res
}

// others are the other disks of the node with a UUID. The disks that the device
// is on are no other ones: the single paths of a disk show what the disk has.
func (f *Facts) others(e *EntryFacts, uuid string) []string {
	var res []string
	for _, name := range slices.Sorted(maps.Keys(f.UUIDs)) {
		if f.UUIDs[name] == uuid && name != path.Base(e.Device) && !slices.Contains(e.Below, name) {
			res = append(res, "/dev/"+name)
		}
	}
	return res
}

// onlyOne refuses a UUID that the node has twice. /etc/fstab names a file system
// by its UUID, so the next start of the node could mount the wrong one.
func (f *Facts) onlyOne(e *EntryFacts, uuid string) error {
	if f.UUIDsUnknown {
		return errors.New(uuidsUnknown)
	}
	others := f.others(e, uuid)
	if len(others) == 0 {
		return nil
	}
	return fmt.Errorf("the disks %s and %s have the same file system %s, and nobody can say which one the node mounts at its next start. "+
		"Nothing was changed. Take the copy out of the node, or give it a new UUID", e.Device, strings.Join(others, ", "), uuid)
}

func byUUID(entries []Entry, uuid string) *Entry {
	for i := range entries {
		if entries[i].UUID == uuid {
			return &entries[i]
		}
	}
	return nil
}

func missing(f *Facts, tools ...string) []string {
	var res []string
	for _, t := range tools {
		if slices.Contains(f.Missing, t) {
			res = append(res, t)
		}
	}
	return res
}

// mounted decides about an entry whose directory is a mount already.
func mounted(c *config.StorageConfig, rec *Entry, f *Facts, e *EntryFacts, ours bool) Decision {
	if e.At.Number != e.Number || e.At.Root != "/" {
		return stop("something else is mounted at %s: %s (%s)", c.Mount, e.At.Source, e.At.Type)
	}
	uuid := e.Tags["UUID"]
	if uuid == "" {
		return stop("the disk %s is mounted at %s, but its UUID cannot be read: %s", c.Device, c.Mount, content(e))
	}
	d := Decision{Action: Keep, Entry: entryOf(c, rec, uuid)}
	d.Entry.Formatted = true
	switch e.Under {
	case "locked":
	case "open":
		d.Locks = true
	case "full":
		d.Warnings = append(d.Warnings, fmt.Sprintf("the directory %s has files below the mount (%s), which the mount hides. "+
			"If the disk is missing one day, programs work with these files. Unmount the file system, move them away, and apply again", c.Mount, e.UnderDetail))
	default:
		d.Warnings = append(d.Warnings, fmt.Sprintf("nobody can say whether the directory %s below the mount is locked. "+
			"If the disk is missing one day, programs can write into the directory, and fill the disk of the system", c.Mount))
	}
	twice := f.onlyOne(e, uuid)
	switch {
	case ours && e.Tags["TYPE"] != c.Filesystem:
		return neverAgain(c, rec, e.Tags["TYPE"])
	case ours:
		// It is mounted, and to stop the whole apply would help nobody.
		if twice != nil {
			d.Warnings = append(d.Warnings, twice.Error())
		}
		return d
	case rec != nil && rec.Formatted:
		return stop("the record names the file system %s, and at %s is %s: the disk was changed. Nothing was changed. %s", rec.UUID, c.Mount, uuid, replaced)
	case !c.Adopt:
		return stop("the disk %s is mounted at %s already, and the deployer did not make its file system: if it is the one that you want, set adopt: true",
			c.Device, c.Mount)
	case e.Tags["TYPE"] != c.Filesystem:
		return wrongType(c, e)
	case f.UUIDsUnknown && len(missing(f, "timeout", "lsblk")) > 0:
		return Decision{Action: NeedsTools, Missing: missing(f, "timeout", "lsblk"), Entry: entryOf(c, rec, "")}
	case twice != nil:
		return Decision{Err: twice}
	}
	d.Action, d.Entry.Adopted = Adopt, true
	return d
}

// adopted decides about an entry with adopt: true that no record has.
func adopted(c *config.StorageConfig, f *Facts, e *EntryFacts) Decision {
	uuid, kind := e.Tags["UUID"], e.Tags["TYPE"]
	if uuid == "" || kind == "" {
		return stop("adopt is true, but the disk %s (%s) has no file system to take over (%s). Nothing was changed. "+
			"Remove adopt if the deployer has to make one on an empty disk", c.Device, e.Device, content(e))
	}
	if kind != c.Filesystem {
		return wrongType(c, e)
	}
	if err := f.onlyOne(e, uuid); err != nil {
		return Decision{Err: err}
	}
	d := Decision{Action: Adopt, Entry: entryOf(c, nil, uuid)}
	d.Entry.Formatted, d.Entry.Adopted = true, true
	return d
}

func wrongType(c *config.StorageConfig, e *EntryFacts) Decision {
	return stop("adopt: the disk %s has %s, and the plan has filesystem %s", c.Device, content(e), c.Filesystem)
}

// FullDirError refuses a directory that has something in it.
type FullDirError struct{ Dir, Has string }

func (e *FullDirError) Error() string {
	return fmt.Sprintf("the directory %s is not empty (it has %s), and a mount would hide what is in it. "+
		"If this is the data of a program, stop the program, move the directory away, apply, and copy the data back", e.Dir, e.Has)
}

// freeDir refuses a directory on which nothing can be mounted without hiding
// something.
func freeDir(dir string, e *EntryFacts) error {
	switch e.Dir {
	case "absent", "empty":
		return nil
	case "full":
		return &FullDirError{Dir: dir, Has: e.DirDetail}
	case "file":
		return fmt.Errorf("%s is, or is below, a file and no directory", dir)
	case "link":
		return fmt.Errorf("%s has a link in its path (to %s): write the path without links", dir, e.DirDetail)
	}
	return fmt.Errorf("the directory %s could not be read", dir)
}

// empty gives no error only if each check of an empty disk said ok, and blkid
// found nothing either. hasData says that something is on the disk for sure,
// which no other tool of the node can change.
func empty(c *config.StorageConfig, rec *Entry, e *EntryFacts) (hasData bool, err error) {
	var found, failed []string
	for _, name := range Checks {
		r, ok := e.Checks[name]
		switch {
		case !ok:
			failed = append(failed, "the check "+name+" gave no answer")
		case r.State == checkOK && r.Detail == "":
		case r.State == checkFound:
			found = append(found, usedBy(r.Detail))
		default:
			failed = append(failed, r.Detail)
		}
	}
	if len(e.Checks) > len(Checks) {
		failed = append(failed, "there are more answers than checks")
	}
	if len(e.Tags) > 0 && len(found) == 0 {
		found = append(found, content(e))
	}
	switch {
	case len(found) > 0:
		return true, dataError(c, rec, e, strings.Join(found, "; "))
	case len(failed) > 0:
		return false, fmt.Errorf("nobody can say whether the disk %s (%s) is empty, so it counts as a disk with data: %s", c.Device, e.Device, strings.Join(failed, "; "))
	}
	return false, nil
}

func dataError(c *config.StorageConfig, rec *Entry, e *EntryFacts, found string) error {
	text := fmt.Sprintf("the disk %s (%s) is not empty: %s. The deployer formats empty disks only, and no option changes that. ", c.Device, e.Device, found)
	switch {
	case rec != nil && (e.Tags["UUID"] == "" || e.Tags["TYPE"] == ""):
		text += "An earlier apply chose this disk and stopped, perhaps in the middle of the format. If nobody else wrote to it since then, clean it by hand and apply again"
	case e.Tags["UUID"] != "" && e.Tags["TYPE"] != "":
		text += "If this file system is the one that you want, set adopt: true. If nobody needs what is on the disk, clean it by hand"
	default:
		text += "If nobody needs what is on it, clean it by hand"
	}
	return errors.New(text)
}

// usedBy adds the way out for multipathd. It takes a disk that has only one path too, if its
// configuration says so, and nobody can stop it like another program. The check has no
// exception for it: a disk with several paths has to be refused.
func usedBy(detail string) string {
	if !strings.Contains(detail, " multipathd (") {
		return detail
	}
	return detail + ". multipathd manages the disk as one that the node reaches over several paths. If it is not, " +
		"leave it out in /etc/multipath.conf (blacklist), restart multipathd, and apply again"
}

// content names what blkid knows of a disk.
func content(e *EntryFacts) string {
	var parts []string
	if t := e.Tags["TYPE"]; t != "" {
		parts = append(parts, t)
	}
	for _, k := range []string{"UUID", "LABEL", "PTTYPE"} {
		if v := e.Tags[k]; v != "" {
			parts = append(parts, k+" "+v)
		}
	}
	if len(parts) == 0 {
		return "no file system that blkid knows"
	}
	return strings.Join(parts, ", ")
}
