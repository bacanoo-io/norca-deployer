// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"maps"
	"slices"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	testLink = "/dev/disk/by-id/wwn-0x5000c500a1b2c3d4"
	uuidA    = "11111111-1111-4111-8111-111111111111"
	uuidB    = "22222222-2222-4222-8222-222222222222"
)

func vmsEntry() *config.StorageConfig {
	return &config.StorageConfig{Name: "vms", Device: testLink, Filesystem: "xfs", Mount: "/srv/vms"}
}

// emptyFacts are those of a node with an empty disk for vmsEntry.
func emptyFacts() *Facts {
	e := &EntryFacts{Device: "/dev/sdb", Number: "8:16", Below: []string{"sdb"}, Dir: "absent", Checks: map[string]CheckResult{}, Tags: map[string]string{}, done: true}
	for _, c := range Checks {
		e.Checks[c] = CheckResult{State: "ok"}
	}
	return &Facts{Entries: map[string]*EntryFacts{"vms": e}, complete: true}
}

// xfsFacts are those of a node whose disk has a file system.
func xfsFacts(uuid string) *Facts {
	f := emptyFacts()
	e := f.Entries["vms"]
	e.Tags = map[string]string{"DEVNAME": "/dev/sdb", "TYPE": "xfs", "UUID": uuid, "USAGE": "filesystem"}
	e.Checks["blkid"] = CheckResult{State: "found", Detail: "TYPE=xfs"}
	e.Checks["wipefs"] = CheckResult{State: "found", Detail: "xfs"}
	e.Checks["first"] = CheckResult{State: "found", Detail: "it is not zero"}
	return f
}

func record(uuid string, formatted bool) Entry {
	return Entry{Name: "vms", Device: testLink, UUID: uuid, Filesystem: "xfs", Mount: "/srv/vms", Formatted: formatted}
}

// Every single fault of a disk that is empty otherwise must refuse the format.
func TestDecide_EachFaultIsNotEmpty(t *testing.T) {
	if d := Decide(vmsEntry(), Known{}, emptyFacts()); d.Err != nil || d.Action != Format {
		t.Fatalf("an empty disk: %+v", d)
	}
	faults := map[string]func(f *Facts, e *EntryFacts){
		"no facts":              func(f *Facts, _ *EntryFacts) { f.Entries = nil },
		"no device":             func(_ *Facts, e *EntryFacts) { e.Device = "" },
		"no number":             func(_ *Facts, e *EntryFacts) { e.Number = "" },
		"the link leads away":   func(_ *Facts, e *EntryFacts) { e.NoDevice = "the link leads to no disk" },
		"mounts unknown":        func(_ *Facts, e *EntryFacts) { e.MountsUnknown = true },
		"mounted":               func(_ *Facts, e *EntryFacts) { e.MountedAt = []string{"/old"} },
		"blkid failed":          func(_ *Facts, e *EntryFacts) { e.BlkidError = "it ended with 124" },
		"a tag":                 func(_ *Facts, e *EntryFacts) { e.Tags["PTTYPE"] = "gpt" },
		"a tag that is unknown": func(_ *Facts, e *EntryFacts) { e.Tags["NEW"] = "x" },
		"a check too many":      func(_ *Facts, e *EntryFacts) { e.Checks["other"] = CheckResult{State: "ok"} },
		"no checks":             func(_ *Facts, e *EntryFacts) { e.Checks = nil },
		"something at the directory": func(_ *Facts, e *EntryFacts) {
			e.At = &MountPoint{Number: "8:32", Root: "/", Type: "ext4", Source: "/dev/sdc"}
		},
		"the disk at the directory": func(_ *Facts, e *EntryFacts) {
			e.At = &MountPoint{Number: "8:16", Root: "/", Type: "xfs", Source: "/dev/sdb"}
		},
		"full directory":       func(_ *Facts, e *EntryFacts) { e.Dir, e.DirDetail = "full", "data" },
		"a file":               func(_ *Facts, e *EntryFacts) { e.Dir = "file" },
		"a link":               func(_ *Facts, e *EntryFacts) { e.Dir = "link" },
		"unreadable directory": func(_ *Facts, e *EntryFacts) { e.Dir = "failed" },
		"no directory answer":  func(_ *Facts, e *EntryFacts) { e.Dir = "" },
	}
	for _, c := range Checks {
		faults["no answer of "+c] = func(_ *Facts, e *EntryFacts) { delete(e.Checks, c) }
		for _, r := range []CheckResult{{"found", "something"}, {"failed", "a timeout"}, {"", ""}, {"okay", ""}, {"ok", "but"}, {"OK", ""}} {
			faults[c+" says "+r.State+" "+r.Detail] = func(_ *Facts, e *EntryFacts) {
				if e.Checks != nil {
					e.Checks[c] = r
				}
			}
		}
	}
	for name, fault := range faults {
		f := emptyFacts()
		fault(f, f.Entries["vms"])
		for what, known := range map[string]Known{
			"":                      {},
			" with a record before": {Entries: []Entry{record(uuidA, false)}},
		} {
			if d := Decide(vmsEntry(), known, f); d.Err == nil || d.Action != "" {
				t.Errorf("%s%s: %+v", name, what, d)
			}
		}
	}
}

// Without blkid a disk that has something on it can be the file system of the
// record or the one to adopt: then its package comes first, and nobody is told to
// clean the disk.
func TestDecide_DataWithoutBlkid(t *testing.T) {
	facts := func() *Facts {
		f := xfsFacts("")
		f.Missing, f.Entries["vms"].Tags = []string{"blkid"}, map[string]string{}
		return f
	}
	adopt := vmsEntry()
	adopt.Adopt = true
	for name, d := range map[string]Decision{
		"of the record":         Decide(vmsEntry(), Known{Entries: []Entry{record(uuidA, true)}}, facts()),
		"of a run that stopped": Decide(vmsEntry(), Known{Entries: []Entry{record(uuidA, false)}}, facts()),
		"one to take over":      Decide(adopt, Known{}, facts()),
	} {
		if d.Err != nil || d.Action != NeedsTools {
			t.Errorf("%s: %+v", name, d)
		}
	}
	if d := Decide(vmsEntry(), Known{}, facts()); d.Err == nil {
		t.Errorf("a disk with data that nobody knows: %+v", d)
	}
}

// Nobody can look for a copy of the disk without lsblk. The package brings it, also for a file
// system that is mounted already.
func TestDecide_AdoptWithoutLsblk(t *testing.T) {
	for name, missing := range map[string][]string{"lsblk": {"lsblk"}, "timeout": {"timeout"}, "none": nil} {
		f := xfsFacts(uuidA)
		f.Missing, f.UUIDsUnknown = missing, true
		f.Entries["vms"].Under = "locked"
		f.Entries["vms"].At = &MountPoint{Number: "8:16", Root: "/", Type: "xfs", Source: "/dev/sdb"}
		c := vmsEntry()
		c.Adopt = true
		d := Decide(c, Known{}, f)
		if missing == nil {
			if d.Err == nil {
				t.Errorf("lsblk is there and gives no answer: %+v", d)
			}
			continue
		}
		if d.Err != nil || d.Action != NeedsTools || !slices.Equal(d.Missing, missing) {
			t.Errorf("%s is missing: %+v", name, d)
		}
		c.Filesystem = "ext4"
		if d := Decide(c, Known{}, f); d.Err == nil || !strings.Contains(d.Err.Error(), "adopt: the disk") {
			t.Errorf("a file system of another type: %+v", d)
		}
		// One of the record stays as it is.
		if d := Decide(vmsEntry(), Known{Entries: []Entry{record(uuidA, true)}}, f); d.Err != nil || d.Action != Keep || len(d.Warnings) == 0 {
			t.Errorf("one of the record: %+v", d)
		}
	}
}

// A tool that is missing leads to its package, and never to a format.
func TestDecide_MissingTool(t *testing.T) {
	for _, tool := range []string{"timeout", "awk", "readlink", "ls", "stat", "xargs", "lsblk", "blkid", "mount", "umount", "od", "dd", "flock", "wipefs", "blockdev", "mkfs.xfs"} {
		f := emptyFacts()
		f.Missing = []string{tool}
		if d := Decide(vmsEntry(), Known{}, f); d.Err != nil || d.Action != NeedsTools || len(d.Missing) != 1 || d.Missing[0] != tool {
			t.Errorf("%s: %+v", tool, d)
		}
	}
	for _, tool := range []string{"mkfs.ext4", "chattr"} {
		f := emptyFacts()
		f.Missing = []string{tool}
		if d := Decide(vmsEntry(), Known{}, f); d.Action != Format {
			t.Errorf("%s is not needed: %+v", tool, d)
		}
	}

	// What is seen without the tool is refused before anything is installed.
	f := emptyFacts()
	f.Missing = []string{"blkid", "wipefs"}
	f.Entries["vms"].Checks["partitions"] = CheckResult{State: "found", Detail: "it has the partitions sdb1"}
	if d := Decide(vmsEntry(), Known{}, f); d.Err == nil || !strings.Contains(d.Err.Error(), "sdb1") {
		t.Errorf("a disk with partitions: %+v", d)
	}
}

func TestDecide(t *testing.T) {
	ext4 := func(e *EntryFacts) { e.Tags["TYPE"] = "ext4" }
	mountedAt := func(dir string) func(e *EntryFacts) {
		return func(e *EntryFacts) {
			e.MountedAt = []string{dir}
			if dir == "/srv/vms" {
				e.Dir, e.At = "", &MountPoint{Number: "8:16", Root: "/", Type: "xfs", Source: "/dev/sdb"}
			}
		}
	}
	adopt := func(c *config.StorageConfig) { c.Adopt = true }
	for name, tc := range map[string]struct {
		facts  *Facts
		change []func(e *EntryFacts)
		plan   func(c *config.StorageConfig)
		known  []Entry
		// conflict is the record beside the plan when it differs.
		conflict *Entry

		action Action
		uuid   string
		leaves string
		err    string // a part of the refusal
	}{
		"a new disk": {facts: emptyFacts(), action: Format},
		"the run before stopped before the format": {
			facts: emptyFacts(), known: []Entry{record(uuidA, false)}, action: Format, uuid: uuidA,
		},
		"the run before stopped after the format": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, false)}, action: Mount, uuid: uuidA,
		},
		"the run before stopped in the format": {
			facts: emptyFacts(), known: []Entry{record(uuidA, false)}, err: "stopped, perhaps in the middle of the format",
			change: []func(e *EntryFacts){func(e *EntryFacts) { e.Checks["first"] = CheckResult{"found", "it is not zero"} }},
		},
		"a program has it open, and it is of the record": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, err: "it is open in qemu (7)",
			change: []func(e *EntryFacts){func(e *EntryFacts) { e.Checks["programs"] = CheckResult{"found", "it is open in qemu (7)"} }},
		},
		"a program has it open, and adopt": {
			facts: xfsFacts(uuidA), plan: adopt, err: "it is open in qemu (7)",
			change: []func(e *EntryFacts){func(e *EntryFacts) { e.Checks["programs"] = CheckResult{"found", "it is open in qemu (7)"} }},
		},
		"nobody knows who has it open": {
			facts: xfsFacts(uuidA), plan: adopt, err: "the check gave no answer", change: []func(e *EntryFacts){func(e *EntryFacts) { delete(e.Checks, "programs") }},
		},
		"multipathd has it": {
			facts: emptyFacts(), err: "leave it out in /etc/multipath.conf (blacklist)",
			change: []func(e *EntryFacts){func(e *EntryFacts) {
				e.Checks["programs"] = CheckResult{"found", "it is open in multipathd (7) "}
			}},
		},
		"multipathd has one of the record": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, err: "leave it out in /etc/multipath.conf (blacklist)",
			change: []func(e *EntryFacts){func(e *EntryFacts) {
				e.Checks["programs"] = CheckResult{"found", "it is open in multipathd (7) "}
			}},
		},
		"a format still runs": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, false)}, err: "has the lock of the disk",
			change: []func(e *EntryFacts){func(e *EntryFacts) { e.Locked = true }},
		},
		"formatted and not mounted": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, action: Mount, uuid: uuidA,
		},
		"mounted": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, change: []func(e *EntryFacts){mountedAt("/srv/vms")}, action: Keep, uuid: uuidA,
		},
		"formatted, and now empty": {
			facts: emptyFacts(), known: []Entry{record(uuidA, true)}, err: "the disk was changed, or it is broken",
		},
		"formatted, and now another file system": {
			facts: xfsFacts(uuidB), known: []Entry{record(uuidA, true)}, err: "the disk was changed, or it is broken",
		},
		"formatted, now another file system, and adopt": {
			facts: xfsFacts(uuidB), known: []Entry{record(uuidA, true)}, plan: adopt, err: "the disk was changed, or it is broken",
		},
		"formatted, and the disk is gone": {
			facts: emptyFacts(), known: []Entry{record(uuidA, true)}, err: "it was taken out",
			change: []func(e *EntryFacts){func(e *EntryFacts) { e.NoDevice = "the node has no such link" }},
		},
		"chosen, and another file system is there": {
			facts: xfsFacts(uuidB), known: []Entry{record(uuidA, false)}, err: "set adopt: true",
		},
		"no record, a file system": {facts: xfsFacts(uuidA), err: "set adopt: true"},
		"adopt":                    {facts: xfsFacts(uuidA), plan: adopt, action: Adopt, uuid: uuidA},
		"adopt a mounted one": {
			facts: xfsFacts(uuidA), plan: adopt, change: []func(e *EntryFacts){mountedAt("/srv/vms")}, action: Adopt, uuid: uuidA,
		},
		"adopted before": {
			facts: xfsFacts(uuidA), plan: adopt, known: []Entry{record(uuidA, true)}, action: Mount, uuid: uuidA,
		},
		"adopt an empty disk": {facts: emptyFacts(), plan: adopt, err: "has no file system to take over"},
		"adopt another type": {
			facts: xfsFacts(uuidA), plan: adopt, change: []func(e *EntryFacts){ext4}, err: "the plan has filesystem xfs",
		},
		"adopt another type that is mounted": {
			facts: xfsFacts(uuidA), plan: adopt, change: []func(e *EntryFacts){ext4, mountedAt("/srv/vms")}, err: "the plan has filesystem xfs",
		},
		"adopt a disk mounted elsewhere": {
			facts: xfsFacts(uuidA), plan: adopt, change: []func(e *EntryFacts){mountedAt("/old")}, err: "is mounted at /old",
		},
		"mounted without a record": {
			facts: xfsFacts(uuidA), change: []func(e *EntryFacts){mountedAt("/srv/vms")}, err: "set adopt: true",
		},
		"another one is mounted there": {
			facts: xfsFacts(uuidB), known: []Entry{record(uuidA, true)}, change: []func(e *EntryFacts){mountedAt("/srv/vms")}, err: "the disk was changed",
		},
		"another disk with the UUID is mounted there": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, err: "something else is mounted",
			change: []func(e *EntryFacts){mountedAt("/srv/vms"), func(e *EntryFacts) { e.At.Number = "8:32" }},
		},
		"a directory of the disk is mounted there": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, err: "something else is mounted",
			change: []func(e *EntryFacts){mountedAt("/srv/vms"), func(e *EntryFacts) { e.At.Root = "/sub" }},
		},
		"the type of the record's file system is another one": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, change: []func(e *EntryFacts){ext4}, err: "of the type",
		},
		"another filesystem in the plan": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, plan: func(c *config.StorageConfig) { c.Filesystem = "ext4" }, err: "Write filesystem: xfs",
		},
		"another filesystem in the plan, and none was made": {
			facts: emptyFacts(), known: []Entry{record(uuidA, false)}, plan: func(c *config.StorageConfig) { c.Filesystem = "ext4" }, action: Format, uuid: uuidA,
		},
		"another filesystem in the plan, and it was made after the run stopped": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, false)}, plan: func(c *config.StorageConfig) { c.Filesystem = "ext4" }, err: "Write filesystem: xfs",
		},
		"another filesystem in the plan, and it is mounted since": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, false)}, change: []func(e *EntryFacts){mountedAt("/srv/vms")},
			plan: func(c *config.StorageConfig) { c.Filesystem = "ext4" }, err: "Write filesystem: xfs",
		},
		"too small for xfs": {
			facts: emptyFacts(), change: []func(e *EntryFacts){func(e *EntryFacts) { e.Size = 300<<20 - 1 }}, err: "too small for xfs",
		},
		"large enough for xfs": {
			facts: emptyFacts(), change: []func(e *EntryFacts){func(e *EntryFacts) { e.Size = 300 << 20 }}, action: Format,
		},
		"small, with ext4": {
			facts: emptyFacts(), change: []func(e *EntryFacts){func(e *EntryFacts) { e.Size = 4 << 20 }}, plan: func(c *config.StorageConfig) { c.Filesystem = "ext4" }, action: Format,
		},
		"another mount in the plan, still mounted": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, plan: func(c *config.StorageConfig) { c.Mount = "/srv/new" },
			change: []func(e *EntryFacts){func(e *EntryFacts) { e.MountedAt = []string{"/srv/vms"} }}, err: "umount /srv/vms",
		},
		"another mount in the plan": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, plan: func(c *config.StorageConfig) { c.Mount = "/srv/new" },
			action: Mount, uuid: uuidA, leaves: "/srv/vms",
		},
		"another link to the same disk": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, plan: func(c *config.StorageConfig) { c.Device = "/dev/disk/by-id/scsi-1" },
			action: Mount, uuid: uuidA,
		},
		"another name for a file system of the deployer": {
			facts: xfsFacts(uuidA), known: []Entry{{Name: "old", UUID: uuidA, Filesystem: "xfs", Mount: "/srv/vms", Formatted: true}}, err: "storage[old]",
		},
		"another name and adopt": {
			facts: xfsFacts(uuidA), known: []Entry{{Name: "old", UUID: uuidA, Filesystem: "xfs", Mount: "/srv/vms", Formatted: true}}, plan: adopt,
			action: Adopt, uuid: uuidA,
		},
		"two records, the disk has that of the node": {
			facts: xfsFacts(uuidA), known: []Entry{record(uuidA, false)}, conflict: new(record(uuidB, true)), action: Mount, uuid: uuidA,
		},
		"two records, the disk has that beside the plan": {
			facts: xfsFacts(uuidB), known: []Entry{record(uuidA, true)}, conflict: new(record(uuidB, false)), action: Mount, uuid: uuidB,
		},
		"two records, the disk is empty, one was formatted": {
			facts: emptyFacts(), known: []Entry{record(uuidA, false)}, conflict: new(record(uuidB, true)), err: "name different file systems",
		},
		"two records, the disk is empty, the other was formatted": {
			facts: emptyFacts(), known: []Entry{record(uuidA, true)}, conflict: new(record(uuidB, false)), err: "name different file systems",
		},
		"two records, none was formatted": {
			facts: emptyFacts(), known: []Entry{record(uuidA, false)}, conflict: new(record(uuidB, false)), action: Format, uuid: uuidA,
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, change := range tc.change {
				change(tc.facts.Entries["vms"])
			}
			c := vmsEntry()
			if tc.plan != nil {
				tc.plan(c)
			}
			known := Known{Entries: tc.known}
			if tc.conflict != nil {
				known.Conflicts = map[string][2]Entry{"vms": {tc.known[0], *tc.conflict}}
			}
			d := Decide(c, known, tc.facts)
			if tc.err != "" {
				if d.Err == nil || !strings.Contains(d.Err.Error(), tc.err) || d.Action != "" {
					t.Fatalf("want an error with %q, got %+v", tc.err, d)
				}
				return
			}
			if d.Err != nil || d.Action != tc.action || d.Entry.UUID != tc.uuid || d.Leaves != tc.leaves {
				t.Fatalf("got %+v", d)
			}
			if want := tc.action != Format; d.Entry.Formatted != want {
				t.Errorf("formatted is %v", d.Entry.Formatted)
			}
			if d.Entry.Mount != c.Mount || d.Entry.Device != c.Device || d.Entry.Adopted != (tc.action == Adopt) {
				t.Errorf("the record is %+v", d.Entry)
			}
		})
	}
}

// A UUID belongs to one entry and to one disk.
func TestDecide_OneUUIDOneDisk(t *testing.T) {
	const other = "/dev/disk/by-id/scsi-1"
	adopt := func(c *config.StorageConfig) { c.Adopt = true }
	unknown := func(f *Facts) { f.UUIDsUnknown = true }
	mounted := func(f *Facts) {
		f.Entries["vms"].Under = "locked"
		f.Entries["vms"].At = &MountPoint{Number: "8:16", Root: "/", Type: "xfs", Source: "/dev/sdb"}
	}
	elsewhere := record(uuidA, false)
	elsewhere.Device = other
	for name, tc := range map[string]struct {
		facts  *Facts
		uuids  map[string]string // of the disks of the node
		known  []Entry
		plan   func(c *config.StorageConfig)
		change func(f *Facts)

		action Action
		uuid   string
		warns  bool
		err    string
	}{
		"another disk after a format was tried": {facts: emptyFacts(), known: []Entry{elsewhere}, action: Format},
		"the first disk got the UUID": {facts: emptyFacts(), known: []Entry{elsewhere}, uuids: map[string]string{"sdc": uuidA},
			err: "the disk /dev/sdc has it now"},
		"the first disk got it, and the link leads to another one": {facts: emptyFacts(), known: []Entry{record(uuidA, false)}, uuids: map[string]string{"sdc": uuidA},
			err: "the disk /dev/sdc has it now"},
		"the same disk by another link":  {facts: xfsFacts(uuidA), known: []Entry{elsewhere}, uuids: map[string]string{"sdb": uuidA}, action: Mount, uuid: uuidA},
		"a copy of the disk":             {facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, uuids: map[string]string{"sdb": uuidA, "sdc1": uuidA}, err: "/dev/sdb and /dev/sdc1 have the same file system"},
		"a copy of one to take over":     {facts: xfsFacts(uuidA), plan: adopt, uuids: map[string]string{"sdb": uuidA, "sdc": uuidA}, err: "have the same file system"},
		"a copy of one that is mounted":  {facts: xfsFacts(uuidA), plan: adopt, change: mounted, uuids: map[string]string{"sdc": uuidA}, err: "have the same file system"},
		"a copy, and all is mounted":     {facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, change: mounted, uuids: map[string]string{"sdc": uuidA}, action: Keep, uuid: uuidA, warns: true},
		"no answer about the others":     {facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, change: unknown, err: "lsblk gave no answer"},
		"no answer, and an empty disk":   {facts: emptyFacts(), change: unknown, err: "lsblk gave no answer"},
		"no answer, and all is mounted":  {facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, change: func(f *Facts) { mounted(f); unknown(f) }, action: Keep, uuid: uuidA, warns: true},
		"the single paths of the disk":   {facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, uuids: map[string]string{"sdb": uuidA, "sdx": uuidA}, change: func(f *Facts) { f.Entries["vms"].Below = []string{"sdb", "sdx"} }, action: Mount, uuid: uuidA},
		"other file systems of the node": {facts: xfsFacts(uuidA), known: []Entry{record(uuidA, true)}, uuids: map[string]string{"sdb": uuidA, "sda1": uuidB}, action: Mount, uuid: uuidA},
	} {
		t.Run(name, func(t *testing.T) {
			tc.facts.UUIDs = tc.uuids
			if tc.change != nil {
				tc.change(tc.facts)
			}
			c := vmsEntry()
			if tc.plan != nil {
				tc.plan(c)
			}
			d := Decide(c, Known{Entries: tc.known}, tc.facts)
			if tc.err != "" {
				if d.Err == nil || !strings.Contains(d.Err.Error(), tc.err) || d.Action != "" {
					t.Fatalf("want an error with %q, got %+v", tc.err, d)
				}
				return
			}
			if d.Err != nil || d.Action != tc.action || d.Entry.UUID != tc.uuid || len(d.Warnings) > 0 != tc.warns {
				t.Fatalf("got %+v", d)
			}
		})
	}
}

// A file system that is mounted already hides a directory that nobody locked.
func TestDecide_DirectoryBelow(t *testing.T) {
	for state, tc := range map[string]struct {
		locks bool
		warns string
	}{
		"locked": {}, "open": {locks: true}, "full": {warns: "has files below the mount (a file)"},
		"unknown": {warns: "nobody can say whether"}, "": {warns: "nobody can say whether"},
	} {
		for _, adopt := range []bool{false, true} {
			f, c, known := xfsFacts(uuidA), vmsEntry(), Known{Entries: []Entry{record(uuidA, true)}}
			if c.Adopt = adopt; adopt {
				known = Known{}
			}
			e := f.Entries["vms"]
			e.At, e.Under, e.UnderDetail = &MountPoint{Number: "8:16", Root: "/", Type: "xfs", Source: "/dev/sdb"}, state, "a file"
			d := Decide(c, known, f)
			if d.Err != nil || d.Locks != tc.locks || (len(d.Warnings) > 0) != (tc.warns != "") || !strings.Contains(strings.Join(d.Warnings, ""), tc.warns) {
				t.Errorf("%q, adopt %t: %+v", state, adopt, d)
			}
		}
	}
}

// Whatever is combined: a disk is formatted only if all checks said ok, it has
// no tags, and no record says that it was formatted.
func TestDecide_FormatNeedsAllProofs(t *testing.T) {
	type change func(f *Facts, e *EntryFacts, k *Known, c *config.StorageConfig)
	changes := map[string]change{
		"adopt":       func(_ *Facts, _ *EntryFacts, _ *Known, c *config.StorageConfig) { c.Adopt = true },
		"other mount": func(_ *Facts, _ *EntryFacts, _ *Known, c *config.StorageConfig) { c.Mount = "/srv/new" },
		"record": func(_ *Facts, _ *EntryFacts, k *Known, _ *config.StorageConfig) {
			k.Entries = []Entry{record(uuidA, true)}
		},
		"stopped record": func(_ *Facts, _ *EntryFacts, k *Known, _ *config.StorageConfig) {
			k.Entries = append(k.Entries, record(uuidB, false))
		},
		"tags": func(_ *Facts, e *EntryFacts, _ *Known, _ *config.StorageConfig) {
			e.Tags = map[string]string{"UUID": uuidB, "TYPE": "xfs"}
		},
		"missing": func(f *Facts, _ *EntryFacts, _ *Known, _ *config.StorageConfig) { f.Missing = []string{"wipefs"} },
		"at": func(_ *Facts, e *EntryFacts, _ *Known, _ *config.StorageConfig) {
			e.At = &MountPoint{Number: "8:16", Root: "/"}
		},
		"check failed": func(_ *Facts, e *EntryFacts, _ *Known, _ *config.StorageConfig) {
			e.Checks["last"] = CheckResult{State: "failed"}
		},
	}
	harmless := map[string]bool{"other mount": true, "stopped record": true}
	names := make([]string, 0, len(changes))
	for n := range maps.Keys(changes) {
		names = append(names, n)
	}
	for set := range 1 << len(names) {
		f, k, c, bad := emptyFacts(), Known{}, vmsEntry(), false
		var with []string
		for i, n := range names {
			if set&(1<<i) != 0 {
				changes[n](f, f.Entries["vms"], &k, c)
				bad = bad || !harmless[n]
				with = append(with, n)
			}
		}
		if d := Decide(c, k, f); (d.Action == Format) == bad {
			t.Errorf("%v: %+v", with, d)
		}
	}
}
