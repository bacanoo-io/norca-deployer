// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"strings"
	"testing"
)

func TestFstab(t *testing.T) {
	const own = "# /etc/fstab\nUUID=99 / ext4 errors=remount-ro 0 1\n"
	head := fstabBegin + "\n# Managed by norca-deployer (the storage block of the plan): an apply writes these lines again.\n"
	section := head + "UUID=" + uuidA + " /srv/vms xfs defaults,nofail,x-systemd.before=norca.service 0 0\n" + fstabEnd + "\n"
	entries := []Entry{record(uuidA, true)}
	for name, tc := range map[string]struct {
		text, want string
		entries    []Entry
		openrc     bool
		err        string
	}{
		"added":                         {text: own, want: own + section, entries: entries},
		"a file without a last newline": {text: strings.TrimSuffix(own, "\n"), want: own + section, entries: entries},
		"the same again":                {text: own + section, want: own + section, entries: entries},
		"it stays where it is":          {text: own + section + "# more\n", want: own + section + "# more\n", entries: entries},
		"old lines go":                  {text: own + head + "UUID=1 /old xfs defaults 0 0\n" + fstabEnd + "\n", want: own + section, entries: entries},
		"ext4 without systemd": {
			text: "", openrc: true, entries: []Entry{{Name: "vms", UUID: uuidA, Mount: "/srv/vms", Filesystem: "ext4", Formatted: true}},
			want: head + "UUID=" + uuidA + " /srv/vms ext4 defaults,nofail 0 2\n" + fstabEnd + "\n",
		},
		"not formatted yet":         {text: own, want: own, entries: []Entry{record(uuidA, false)}},
		"the last one goes":         {text: own + section, want: own},
		"nothing to do":             {text: "no newline", want: "no newline"},
		"no end line":               {text: own + fstabBegin + "\nUUID=1 /old xfs defaults 0 0\n", entries: entries, err: "do not belong together"},
		"two begin lines":           {text: fstabBegin + "\n" + fstabBegin + "\n" + fstabEnd + "\n", entries: entries, err: "do not belong together"},
		"a line for the directory":  {text: "/dev/sdb1 /srv/vms/ ext4 defaults 0 0\n", entries: entries, err: "a line of its own for storage[vms]"},
		"a line for the UUID":       {text: `UUID="` + uuidA + `" /other xfs defaults 0 0` + "\n", entries: entries, err: "a line of its own"},
		"a line for the by-uuid":    {text: "/dev/disk/by-uuid/" + uuidA + " /other xfs defaults 0 0\n", entries: entries, err: "a line of its own"},
		"a line for the link":       {text: testLink + "\t/other\txfs defaults 0 0\n", entries: entries, err: "a line of its own"},
		"a comment about the mount": {text: "# /srv/vms is on a disk\n", want: "# /srv/vms is on a disk\n" + section, entries: entries},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Fstab(tc.text, tc.entries, !tc.openrc)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("want an error with %q, got %v", tc.err, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("%v\n%s\nwant\n%s", err, got, tc.want)
			}
		})
	}
}

func TestFstabEntries(t *testing.T) {
	text, err := Fstab("UUID=99 / ext4 defaults 0 1\n", []Entry{record(uuidA, true)}, true)
	if err != nil {
		t.Fatal(err)
	}
	got := FstabEntries(text + "UUID=98 /home ext4 defaults 0 1\n")
	if len(got) != 1 || got[0].UUID != uuidA || got[0].Mount != "/srv/vms" || got[0].Filesystem != "xfs" {
		t.Errorf("%+v", got)
	}
}

func TestPutAndMerge(t *testing.T) {
	old := Entry{Name: "old", UUID: uuidB, Mount: "/srv/vms", Formatted: true}
	other := Entry{Name: "other", UUID: "3", Mount: "/srv/o"}
	got := Put([]Entry{old, other}, record(uuidA, false))
	if len(got) != 2 || got[0] != other || got[1] != record(uuidA, false) {
		t.Errorf("the entry of the same directory stays: %+v", got)
	}
	if got = Put(got, record(uuidA, true)); len(got) != 2 || !got[1].Formatted {
		t.Errorf("the entry is not replaced: %+v", got)
	}
	if got = Put([]Entry{{Name: "old", UUID: uuidA, Mount: "/x"}}, record(uuidA, true)); len(got) != 1 || got[0].Name != "vms" {
		t.Errorf("the entry of the same file system stays: %+v", got)
	}

	merged, conflicts := Merge([]Entry{record(uuidA, false), other}, []Entry{record(uuidA, true), old})
	if len(merged) != 3 || !merged[0].Formatted || merged[2] != old || len(conflicts) != 0 {
		t.Errorf("merged: %+v, conflicts %+v", merged, conflicts)
	}
	_, conflicts = Merge([]Entry{record(uuidA, false)}, []Entry{record(uuidB, true)})
	if c := conflicts["vms"]; c[0].UUID != uuidA || c[1].UUID != uuidB {
		t.Errorf("conflicts: %+v", conflicts)
	}
}
