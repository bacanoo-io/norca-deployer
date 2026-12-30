// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package disks makes file systems on empty disks of a Linux node and mounts
// them (the storage block of a plan).
//
// A format cannot be undone, so the package has one rule above all: what is
// not known counts as data. Decide says what happens with a disk, from what the
// probe read, and needs a proof for each part of "empty". The script that
// formats does the same checks again under a lock, and the tools run without
// their option to force.
package disks

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// FstabPath is the table of the file systems of a node.
const FstabPath = "/etc/fstab"

// Disk is a disk that a node sees.
type Disk struct {
	Name string `json:"name"` // of the kernel: sdb
	// WWNs and Serials are its identities, in the spelling of compareID. The
	// kernel and lsblk can each know another one.
	WWNs    []string `json:"wwns,omitempty"`
	Serials []string `json:"serials,omitempty"`
	Model   string   `json:"model,omitempty"`
	// Serial is the serial number as the disk has it, for a person.
	Serial string `json:"serial,omitempty"`
	Size   int64  `json:"size,omitempty"` // bytes
}

// CheckResult is what a check of an empty disk said.
type CheckResult struct{ State, Detail string }

// The states of a CheckResult.
const (
	checkOK     = "ok"
	checkFound  = "found"
	checkFailed = "failed"
)

// MountPoint is what is mounted at a directory.
type MountPoint struct{ Number, Root, Type, Source string }

// Facts are what the probe read on a node.
type Facts struct {
	// Missing are the commands that the node lacks.
	Missing []string
	Systemd bool
	// FstabMode is the mode of FstabPath, 0 if it is not there.
	FstabMode uint32
	Disks     []Disk
	Entries   map[string]*EntryFacts
	// UUIDs are the other disks, partitions and volumes with a UUID of an entry, by their
	// names. With UUIDsUnknown nobody can say whether there are any.
	UUIDs        map[string]string
	UUIDsUnknown bool
	complete     bool
}

// EntryFacts are what the probe read for one entry.
type EntryFacts struct {
	// Device is the path of the disk without links, "" if the link leads to
	// none, and NoDevice says why.
	Device, NoDevice string
	Number           string // MAJOR:MINOR
	// Below are the disks in Facts.Disks that the device is on: itself, or
	// those of a logical volume.
	Below  []string
	Model  string
	Serial string
	Size   int64
	Checks map[string]CheckResult
	// Tags are what blkid knows: TYPE, UUID, LABEL, PTTYPE. BlkidError says
	// that it could not tell.
	Tags       map[string]string
	BlkidError string
	// MountedAt are the directories where the device is mounted. MountsUnknown:
	// the mounts of the node could not be read.
	MountedAt     []string
	MountsUnknown bool
	// Locked: another program has the lock of the disk.
	Locked bool
	// At is what is mounted at the directory of the entry, nil for nothing.
	At *MountPoint
	// Dir is the state of the directory (dir_state): absent, empty, full,
	// file, link or failed. DirDetail says more.
	Dir, DirDetail string
	// Under is the state of the directory below the mount of the entry (below_mount): locked,
	// open, full, or unknown.
	Under, UnderDetail string
	done               bool
}

// Request is an entry to ask a node for. Empty asks for the checks of an
// empty disk too, which read from the disk.
type Request struct {
	Name, Device, Mount string
	Empty               bool
	// UUID is the one of the record, "" for none.
	UUID string
}

// probeText is the part of the probe for the node: its tools and its disks.
const probeText = `
for p_tool in timeout awk od dd readlink ls stat xargs flock mount umount; do
  command -v "$p_tool" >/dev/null 2>&1 || printf '%s\n' "missing $p_tool"
done
for p_tool in lsblk blkid wipefs blockdev; do util_linux "$p_tool" || printf '%s\n' "missing $p_tool"; done
for p_tool in mkfs.xfs mkfs.ext4 chattr; do command -v "$p_tool" >/dev/null 2>&1 || printf '%s\n' "missing $p_tool"; done
if [ -d /run/systemd/system ]; then echo systemd; fi
if [ -e "$norca_fstab" ]; then printf '%s\n' "fstab $(stat -L -c %a "$norca_fstab")"; fi

for p_dir in "$norca_sys"/block/*; do
  p_name=${p_dir##*/}
  case "$p_name" in loop* | ram* | zram* | sr* | fd* | dm-* | md* | '*') continue ;; esac
  # The kernel hides the single paths of a disk that it reaches over several.
  if [ "$(cat "$p_dir/hidden" 2>/dev/null)" = 1 ]; then continue; fi
  printf '%s\n' "disk $p_name"
  for p_file in wwid device/wwid; do
    if [ -r "$p_dir/$p_file" ]; then printf '%s\n' "wwn $p_name $(text <"$p_dir/$p_file")"; fi
  done
  for p_file in serial device/serial; do
    if [ -r "$p_dir/$p_file" ]; then printf '%s\n' "serial $p_name $(text <"$p_dir/$p_file")"; fi
  done
done
limited lsblk -d -n -b -P -o NAME,SIZE,MODEL,SERIAL,WWN 2>/dev/null | sed 's/^/lsblk /'
`

// entriesText is the part of the probe for the entries.
const entriesText = `
# probe NAME LINK DIR EMPTY UUID reads what an entry needs. UUID is the one of its record.
probe() {
  printf '%s\n' "entry $1"
  p_point=$(mount_point "$3") || echo "mounts unknown"
  if [ -n "$p_point" ]; then printf '%s\n' "at $p_point"; else printf '%s\n' "dir $(dir_state "$3")"; fi
  p_dev=$(readlink -f "$2" 2>/dev/null)
  if [ ! -L "$2" ]; then
    echo "nodevice the node has no such link"
  elif [ -z "$p_dev" ] || ! is_block "$p_dev"; then
    echo "nodevice the link leads to no disk"
  else
    p_name=${p_dev##*/}
    p_num=$(cat "$norca_sys/class/block/$p_name/dev" 2>/dev/null)
    printf '%s\n' "device $p_dev"
    printf '%s\n' "number $p_num"
    if [ -n "$p_num" ] && [ "${p_point%% *}" = "$p_num" ]; then
      if p_under=$(below_mount "$3" look) && [ -n "$p_under" ]; then printf '%s\n' "under $p_under"; else echo "under unknown"; fi
    fi
    p_below=$(all_below "$p_name")
    for p_one in ${p_below:-$p_name}; do printf '%s\n' "below $p_one"; done
    limited lsblk -d -n -b -P -o SIZE,MODEL,SERIAL "$p_dev" 2>/dev/null | sed 's/^/shown /'
    if p_mounts=$(mounted_at "$p_num"); then
      printf '%s\n' "$p_mounts" | sed -n 's/^\(..*\)$/mountedat \1/p'
    else
      echo "mounts unknown"
    fi
    p_tags=$(limited blkid -p -o export "$p_dev" 2>&1)
    p_rc=$?
    case "$p_rc" in
    0) printf '%s\n' "$p_tags" | sed -n 's/^\([A-Z][A-Z_]*=\)/tag \1/p' ;;
    2) ;;
    *) printf '%s\n' "blkid it ended with $p_rc $(printf '%s' "$p_tags" | text)" ;;
    esac
    for p_uuid in $(printf '%s\n' "$p_tags" | sed -n 's/^UUID=//p') $5; do
      if p_twins=$(twins "$p_name" "$p_uuid"); then
        for p_one in $p_twins; do printf '%s\n' "uuid $p_one $p_uuid"; done
      else
        echo "uuids unknown"
      fi
    done
    # The format has the lock of the disk, also if its apply is gone.
    if command -v flock >/dev/null 2>&1 && ! (exec 8<"$p_dev" && flock -n -s 8) 2>/dev/null; then echo locked; fi
    if [ "$4" = yes ] && [ -z "$p_mounts" ]; then disk_checks "$p_dev"; fi
  fi
  printf '%s\n' "done $1"
}
`

// ProbeCommand is the command that reads the facts of a node for the entries. It
// changes nothing.
func ProbeCommand(reqs []Request) string { return probeCommand(nodeRoots, FstabPath, reqs) }

func probeCommand(at roots, fstab string, reqs []Request) string {
	q := connector.ShellQuote
	var b strings.Builder
	b.WriteString(probeText)
	if len(reqs) > 0 {
		b.WriteString(entriesText)
	}
	for _, r := range reqs {
		empty := "no"
		if r.Empty {
			empty = "yes"
		}
		b.WriteString("probe " + q(r.Name) + " " + q(r.Device) + " " + q(r.Mount) + " " + empty + " " + q(r.UUID) + "\n")
	}
	b.WriteString("echo 'end of the disks'")
	body := b.String()
	return "# storage: read the disks\n" + at.vars() + "norca_fstab=" + q(fstab) + "\n" + step.UsedFunctions(functions, body) + body
}

// Probe reads the facts of a node.
func Probe(conn connector.Connector, reqs []Request) (*Facts, error) {
	out, err := connector.QueryStdout(conn, ProbeCommand(reqs))
	if err != nil {
		return nil, fmt.Errorf("the disks of the node cannot be read: %w", err)
	}
	return Parse(out, reqs)
}

// Places says where the file systems with these UUIDs are mounted on a node. It finds them
// by what is mounted, because the user can have mounted one at another place than
// the one of the record. An error means that nobody can say so.
func Places(conn connector.Connector, uuids []string) (map[string][]string, error) {
	out, err := connector.QueryStdout(conn, PlacesCommand(uuids))
	if err == nil && !strings.HasSuffix(strings.TrimSpace(out), "end of the mounts") {
		err = errors.New("the answer has no end")
	}
	if err != nil {
		return nil, fmt.Errorf("the mounts of the node cannot be read: %w", err)
	}
	res := map[string][]string{}
	for line := range strings.Lines(out) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "at "); ok {
			uuid, place, _ := strings.Cut(rest, " ")
			res[uuid] = append(res[uuid], place)
		}
	}
	return res, nil
}

// PlacesCommand is the command of Places. It changes nothing.
func PlacesCommand(uuids []string) string { return placesCommand(nodeRoots, uuids) }

func placesCommand(at roots, uuids []string) string {
	var b strings.Builder
	for _, u := range uuids {
		b.WriteString("places_of " + connector.ShellQuote(u) + "\n")
	}
	b.WriteString("echo 'end of the mounts'")
	body := b.String()
	return "# storage: where is it mounted\n" + at.vars() + step.UsedFunctions(functions+placesFunctions, body) + body
}

const placesFunctions = `
# places_of UUID prints the places at which a file system is mounted. It ends the script
# if the mounts cannot be read, or the UUID of one that could be a file system of the
# storage block: this has only these types. The one at / is none of them.
places_of() {
  s_all=$(awk '$5 == "/" { root = 1; top[$3] = 1 }
    { for (i = 7; i < NF && $i != "-"; i++); if ($(i + 1) ~ /^(xfs|ext[234])$/) { n[++c] = $3; p[c] = $5 } }
    END { for (j = 1; j <= c; j++) if (!(n[j] in top)) print n[j] "=" p[j]; exit !root }' "$norca_proc/self/mountinfo") || exit 1
  set -f # a * in the name of a place is no pattern
  for s_one in $s_all; do
    set +f
    s_uuid=$(fs_uuid "${s_one%%=*}")
    if [ -z "$s_uuid" ]; then
      printf '%s\n' "the UUID of the file system at ${s_one#*=} cannot be read" >&2
      exit 1
    fi
    if [ "$s_uuid" = "$1" ]; then printf '%s\n' "at $1 ${s_one#*=}"; fi
  done
  set +f
}
`

// Parse reads the output of ProbeCommand. One that is cut is an error: a line
// that is missing must not look like a disk without something.
func Parse(out string, reqs []Request) (*Facts, error) {
	f := &Facts{Entries: map[string]*EntryFacts{}, UUIDs: map[string]string{}}
	var e *EntryFacts
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "end of the disks" {
			f.complete = true
			continue
		}
		key, rest, _ := strings.Cut(line, " ")
		switch key {
		case "entry":
			e = &EntryFacts{Checks: map[string]CheckResult{}, Tags: map[string]string{}}
			f.Entries[rest] = e
			continue
		case "done":
			if e != nil {
				e.done = true
			}
			e = nil
			continue
		case "uuid":
			name, uuid, _ := strings.Cut(rest, " ")
			f.UUIDs[name] = uuid
			continue
		case "uuids":
			f.UUIDsUnknown = true
			continue
		}
		if e == nil {
			f.line(key, rest)
		} else {
			e.line(key, rest)
		}
	}
	if !f.complete {
		return nil, fmt.Errorf("the disks of the node cannot be read: the answer has no end")
	}
	for _, r := range reqs {
		if e := f.Entries[r.Name]; e == nil || !e.done {
			return nil, fmt.Errorf("the disks of the node cannot be read: the answer has nothing about storage[%s]", r.Name)
		}
	}
	return f, nil
}

func (f *Facts) line(key, rest string) {
	switch key {
	case "missing":
		f.Missing = append(f.Missing, rest)
	case "systemd":
		f.Systemd = true
	case "fstab":
		if mode, err := strconv.ParseUint(rest, 8, 32); err == nil {
			f.FstabMode = uint32(mode)
		}
	case "disk":
		f.Disks = append(f.Disks, Disk{Name: rest})
	case "wwn", "serial":
		name, id, _ := strings.Cut(rest, " ")
		if d := f.disk(name); d != nil {
			d.add(key, id)
		}
	case "lsblk":
		pairs := parsePairs(rest)
		if d := f.disk(pairs["NAME"]); d != nil {
			d.add("wwn", pairs["WWN"])
			d.add("serial", pairs["SERIAL"])
			d.Model = pairs["MODEL"]
			d.Size, _ = strconv.ParseInt(pairs["SIZE"], 10, 64)
		}
	}
}

func (f *Facts) disk(name string) *Disk {
	for i := range f.Disks {
		if f.Disks[i].Name == name {
			return &f.Disks[i]
		}
	}
	return nil
}

func (e *EntryFacts) line(key, rest string) {
	switch key {
	case "device":
		e.Device = rest
	case "nodevice":
		e.NoDevice = rest
	case "number":
		e.Number = rest
	case "below":
		e.Below = append(e.Below, rest)
	case "shown":
		pairs := parsePairs(rest)
		e.Model, e.Serial = pairs["MODEL"], pairs["SERIAL"]
		e.Size, _ = strconv.ParseInt(pairs["SIZE"], 10, 64)
	case "check":
		name, res, _ := strings.Cut(rest, " ")
		state, detail, _ := strings.Cut(res, " ")
		if _, twice := e.Checks[name]; twice {
			state, detail = checkFailed, "it gave two answers"
		}
		e.Checks[name] = CheckResult{State: state, Detail: detail}
	case "tag":
		name, value, _ := strings.Cut(rest, "=")
		e.Tags[name] = value
	case "blkid":
		e.BlkidError = rest
	case "mountedat":
		e.MountedAt = append(e.MountedAt, rest)
	case "mounts":
		e.MountsUnknown = true
	case "locked":
		e.Locked = true
	case "at":
		w := strings.SplitN(rest, " ", 4)
		for len(w) < 4 {
			w = append(w, "")
		}
		e.At = &MountPoint{Number: w[0], Root: w[1], Type: w[2], Source: w[3]}
	case "dir":
		e.Dir, e.DirDetail, _ = strings.Cut(rest, " ")
	case "under":
		e.Under, e.UnderDetail, _ = strings.Cut(rest, " ")
	}
}

var (
	pairRe   = regexp.MustCompile(`([A-Z][A-Z:_-]*)="((?:[^"\\]|\\.)*)"`)
	escapeRe = regexp.MustCompile(`\\x([0-9a-fA-F]{2})`)
)

// parsePairs reads a line of lsblk -P: NAME="sdb" SIZE="1000".
func parsePairs(line string) map[string]string {
	res := map[string]string{}
	for _, m := range pairRe.FindAllStringSubmatch(line, -1) {
		value := escapeRe.ReplaceAllStringFunc(m[2], func(s string) string {
			n, _ := strconv.ParseUint(s[2:], 16, 8)
			return string(rune(n))
		})
		res[m[1]] = strings.TrimSpace(value)
	}
	return res
}

// add keeps an identity of the disk that says something: some disks have only
// zeros there.
func (d *Disk) add(kind, id string) {
	if kind == "serial" && d.Serial == "" {
		d.Serial = strings.TrimSpace(id)
	}
	id = compareID(id)
	if strings.Trim(id, "0 .-") == "" {
		return
	}
	list := &d.WWNs
	if kind == "serial" {
		list = &d.Serials
	}
	if !slices.Contains(*list, id) {
		*list = append(*list, id)
	}
}

// compareID is the spelling of an identity for a comparison: the kernel writes
// naa.5000c5 where lsblk writes 0x5000c5.
func compareID(id string) string {
	id = strings.ToLower(strings.Join(strings.Fields(id), " "))
	for _, prefix := range []string{"naa.", "eui.", "uuid.", "t10.", "0x"} {
		id = strings.TrimPrefix(id, prefix)
	}
	return id
}

// MkfsTool is the command that makes a file system.
func MkfsTool(filesystem string) string {
	if filesystem == config.FilesystemExt4 {
		return "mkfs.ext4"
	}
	return "mkfs.xfs"
}
