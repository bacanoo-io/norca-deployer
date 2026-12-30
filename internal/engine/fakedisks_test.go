// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
)

// fakeDisk is a disk of a fake host.
type fakeDisk struct {
	link, name, number, serial string
	uuid, fs                   string // of the file system on it
	dirty                      bool   // something else is on it
}

// fakeDisks answers the scripts of the package disks for a fake host, as a node
// with these disks does.
type fakeDisks struct {
	h *equivHost
	// wrote is called for each script that changes something.
	wrote   func()
	mu      sync.Mutex
	disks   []*fakeDisk
	mounts  map[string]*fakeDisk
	locked  map[string]bool
	full    map[string]string // directories that have something in them
	missing []string          // commands
	// formats are the disks that were formatted, in order.
	formats []string
	// fail makes a script fail whose first line has it.
	fail string
	// records counts how often the record was written.
	records int
	// onRecord is called before that.
	onRecord func()
	log      []string // the first lines of the scripts that change something
}

const byID = "/dev/disk/by-id/"

func newFakeDisks(h *equivHost, links ...string) *fakeDisks {
	f := &fakeDisks{h: h, wrote: func() {}, mounts: map[string]*fakeDisk{}, locked: map[string]bool{}, full: map[string]string{}}
	for i, link := range links {
		f.disks = append(f.disks, &fakeDisk{link: byID + link, name: "sd" + string(rune('b'+i)), number: fmt.Sprintf("8:%d", 16*(i+1)), serial: link})
	}
	return f
}

// withDisks gives a host disks with the names of their links.
func withDisks(h *previewHost, links ...string) *fakeDisks {
	f := newFakeDisks(h.equivHost, links...)
	f.wrote = func() { // a preview must not do it
		h.mu.Lock()
		defer h.mu.Unlock()
		h.writes++
	}
	answerFirst(h, func(cmd string) (string, error, bool) {
		out, err, ok := f.answer(cmd)
		if ok {
			h.record(cmd)
		}
		return out, err, ok
	})
	return f
}

var (
	probeLineRe = regexp.MustCompile(`(?m)^probe '([^']+)' '([^']+)' '([^']+)' (yes|no) '([^']*)'$`)
	varLineRe   = regexp.MustCompile(`(?m)^(link|uuid|dir)='([^']+)'$`)
	recordRe    = regexp.MustCompile(`(?m)^old='([^']*)'\nnew='([^']*)'$`)
	placesRe    = regexp.MustCompile(`(?m)^places_of '([^']+)'$`)
	leavesRe    = regexp.MustCompile(`(?m)^storage_leaves '([^']+)' '([^']+)'$`)
)

func (f *fakeDisks) answer(cmd string) (string, error, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	header, _, _ := strings.Cut(cmd, "\n")
	vars := map[string]string{}
	for _, m := range varLineRe.FindAllStringSubmatch(cmd, -1) {
		vars[m[1]] = m[2]
	}
	refuse := func(text string) (string, error, bool) {
		return "error " + text + "\n", errors.New("exit status 1"), true
	}
	switch {
	case header == "# storage: read the disks":
		if f.fail == "read" {
			return "", errors.New("a timeout"), true
		}
		return f.read(cmd), nil, true
	case header == "# storage: where is it mounted":
		if f.fail == "mounts" {
			return "", errors.New("the mounts of the node cannot be read"), true
		}
		var b strings.Builder
		for _, m := range placesRe.FindAllStringSubmatch(cmd, -1) {
			for dir, d := range f.mounts {
				if d.uuid == m[1] {
					fmt.Fprintf(&b, "at %s %s\n", d.uuid, dir)
				}
			}
		}
		if f.fail == "cut" {
			return b.String(), nil, true
		}
		return b.String() + "end of the mounts\n", nil, true
	case header == "# storage: write the record":
		f.wrote()
		now, _ := f.h.file(disks.RecordPath)
		switch m := recordRe.FindStringSubmatch(cmd); {
		case m == nil:
			return refuse("the script has no record")
		case f.fail == "record":
			return refuse("the record cannot be written")
		case strings.TrimSpace(string(now)) != m[1]:
			return refuse("another apply changed the record")
		default:
			if f.onRecord != nil {
				f.onRecord()
			}
			f.records++
			f.setFile(disks.RecordPath, m[2]+"\n")
		}
		return "", nil, true
	case strings.Contains(cmd, "apt-get -q -y") && strings.Contains(cmd, "util-linux"), strings.Contains(cmd, "apt-get -q -y") && strings.Contains(cmd, "xfsprogs"):
		f.changes("install")
		f.missing = nil
		return "", nil, true
	case header == "# storage: format an empty disk":
		f.changes("format")
		d := f.disk(vars["link"])
		rec, _ := f.h.file(disks.RecordPath)
		switch {
		case f.fail == "format":
			return refuse("mkfs failed")
		case d == nil:
			return refuse("the disk is not there any more")
		case !strings.Contains(string(rec), `"`+vars["uuid"]+`"`):
			return refuse("the record does not have the UUID")
		case d.uuid != "" || d.dirty || f.mountOf(d) != "":
			return refuse("it is not empty now")
		}
		d.uuid, d.fs = vars["uuid"], "xfs"
		if strings.Contains(cmd, "out=$(mkfs.ext4 ") {
			d.fs = "ext4"
		}
		f.formats = append(f.formats, d.link)
		return "log " + d.link + " formatted\n", nil, true
	case header == "# storage: lock the directory", header == "# storage: lock the directory below a mount":
		f.wrote()
		below, dir := strings.HasSuffix(header, "mount"), vars["dir"]
		switch {
		case (f.mounts[dir] != nil) != below:
			return refuse("something was mounted or unmounted")
		case f.full[dir] != "":
			return refuse("the directory is not empty")
		}
		f.locked[dir] = true
		return "", nil, true
	case header == "# storage: mount":
		f.changes("mount")
		d, dir := f.disk(vars["link"]), vars["dir"]
		fstab, _ := f.h.file(disks.FstabPath)
		switch {
		case f.fail == "mount":
			return refuse("mount failed")
		case d == nil || d.uuid != vars["uuid"]:
			return refuse("it has another UUID")
		case slices.ContainsFunc(f.disks, func(o *fakeDisk) bool { return o != d && o.uuid == d.uuid }):
			return refuse("two disks have the UUID")
		case f.full[dir] != "" || f.mounts[dir] != nil:
			return refuse("the directory is not empty")
		case !strings.Contains(string(fstab), "UUID="+d.uuid+" "+dir+" "+d.fs+" "):
			return refuse("mount: " + dir + " is not in fstab")
		}
		f.mounts[dir], f.locked[dir] = d, true
		return "log " + d.link + " mounted at " + dir + "\n", nil, true
	case leavesRe.MatchString(cmd):
		for _, m := range leavesRe.FindAllStringSubmatch(cmd, -1) {
			if f.fail == "umount" && f.mounts[m[1]] != nil {
				return refuse(m[1] + " cannot be unmounted")
			}
			delete(f.mounts, m[1])
		}
		return "", nil, false // the rest of the script
	}
	return "", nil, false
}

// changes notes a script that changes the node.
func (f *fakeDisks) changes(what string) {
	f.log = append(f.log, what)
	f.wrote()
}

func (f *fakeDisks) disk(link string) *fakeDisk {
	if i := slices.IndexFunc(f.disks, func(d *fakeDisk) bool { return d.link == link }); i >= 0 {
		return f.disks[i]
	}
	return nil
}

func (f *fakeDisks) mountOf(d *fakeDisk) string {
	for dir, m := range f.mounts {
		if m == d {
			return dir
		}
	}
	return ""
}

func (f *fakeDisks) read(cmd string) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	for _, m := range f.missing {
		line("missing %s", m)
	}
	line("systemd")
	if _, ok := f.h.file(disks.FstabPath); ok {
		line("fstab 644")
	}
	for _, d := range f.disks {
		line("disk %s", d.name)
		line("serial %s %s", d.name, d.serial)
		line(`lsblk NAME="%s" SIZE="2000398934016" MODEL="ACME Disk" SERIAL="%s" WWN=""`, d.name, d.serial)
	}
	for _, m := range probeLineRe.FindAllStringSubmatch(cmd, -1) {
		name, link, dir := m[1], m[2], m[3]
		line("entry %s", name)
		switch at := f.mounts[dir]; {
		case at != nil:
			line("at %s / %s /dev/%s", at.number, at.fs, at.name)
		case f.full[dir] != "":
			line("dir full %s", f.full[dir])
		default:
			line("dir absent")
		}
		if d := f.disk(link); d == nil {
			line("nodevice the node has no such link")
		} else {
			line("device /dev/%s", d.name)
			line("number %s", d.number)
			switch at := f.mounts[dir]; {
			case at != d:
			case f.full[dir] != "":
				line("under full %s", f.full[dir])
			case f.fail == "unshare":
				line("under unknown")
			case f.locked[dir]:
				line("under locked")
			default:
				line("under open")
			}
			line("below %s", d.name)
			line(`shown SIZE="2000398934016" MODEL="ACME Disk" SERIAL="%s"`, d.serial)
			at := f.mountOf(d)
			if at != "" {
				line("mountedat %s", at)
			}
			noBlkid := slices.Contains(f.missing, "blkid")
			if slices.Contains(f.missing, "lsblk") {
				line("uuids unknown")
			}
			for _, o := range f.disks {
				if o != d && o.uuid != "" && !noBlkid && (o.uuid == d.uuid || o.uuid == m[5]) {
					line("uuid %s %s", o.name, o.uuid)
				}
			}
			if d.uuid != "" && !noBlkid {
				line("tag UUID=%s", d.uuid)
				line("tag TYPE=%s", d.fs)
			}
			for _, c := range disks.Checks {
				switch {
				case at != "":
				case noBlkid && (c == "blkid" || c == "wipefs"):
					line("check %s failed there is no %s", c, c)
				case (d.uuid != "" || d.dirty) && (c == "blkid" && d.uuid != "" || c == "first"):
					line("check %s found something", c)
				default:
					line("check %s ok", c)
				}
			}
		}
		line("done %s", name)
	}
	line("end of the disks")
	return b.String()
}

// fstab is the table of the host.
func (f *fakeDisks) fstab() string {
	data, _ := f.h.file(disks.FstabPath)
	return string(data)
}

// setFile puts a file on the host, as if it was there before.
func (f *fakeDisks) setFile(p, text string) {
	f.h.mu.Lock()
	defer f.h.mu.Unlock()
	f.h.files[p], f.h.modes[p] = []byte(text), os.FileMode(0o644)
}

// diskHosts gives each node of a cluster disks of its own.
func diskHosts(t *testing.T, c *readCluster) map[string]*fakeDisks {
	t.Helper()
	res := map[string]*fakeDisks{}
	for host, h := range c.hosts {
		agreeHost(h)
		res[host] = withDisks(h, "sys-"+host, "data-"+host)
		res[host].setFile(disks.FstabPath, "UUID=1 / ext4 defaults 0 1\n")
	}
	return res
}

// diskConn is the connection to a host without a function for answers.
type diskConn struct {
	*equivHost
	disks *fakeDisks
}

func (c diskConn) ExecuteCommand(cmd string) (string, error) {
	if out, err, ok := c.disks.answer(cmd); ok {
		c.record(cmd)
		return out, err
	}
	return c.equivHost.ExecuteCommand(cmd)
}

func fastHealthPolls(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
}
