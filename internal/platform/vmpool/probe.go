// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package vmpool looks at the directories for the disks of VMs on a node (vm.pools
// of a plan) and makes them. A directory can be the place of a file system of its own,
// and then the same path without the mount is a directory on the disk of the system.
// VMs would fill that disk, so such a directory is never made or opened.
package vmpool

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// DirMode lets the user of QEMU pass the directory, and nobody but root list it.
const DirMode = 0o711

// Marker is the file that makes a directory a pool of the VM driver. Only an operator
// makes an empty one: it says that the pool has to be in this directory from now on.
const Marker = "norca-pool"

// limit is how long the look at the directories of a node can take. The disk or the server
// of a file system can be gone, and then whoever looks at it waits. An apply goes on after
// patience without the answer, because a process that waits for a disk cannot always be ended.
const limit = 60 * time.Second

var patience = limit + 5*time.Second

// Dir is what a node has at the path of a pool.
type Dir struct {
	Path string
	// Real is the path without links.
	Real string
	// Exists: there is a directory. Other: there is something else.
	Exists, Other bool
	// Mode and Owner ("0:0") are those of the directory.
	Mode  uint32
	Owner string
	// Mount is the place of the file system on which the directory is, or would be.
	Mount string
	// Lost is a directory of /etc/fstab, the path or one above it, where nothing is
	// mounted.
	Lost string
	// Pool: the driver of Norca uses the directory as a pool.
	Pool bool
	// Empty: it does, and its marker is empty.
	Empty bool
	// Newer: its marker was written after the record of the last apply.
	Newer bool
	// Has names something in a directory that is no pool.
	Has string
	// VMs is the number of VMs that have disks in it.
	VMs int
	// Closed is a directory above it that only its owner or its group can pass.
	Closed string
}

// Ready reports whether the directory has nothing to be done.
func (d *Dir) Ready() bool { return d.Exists && d.Mode == DirMode && d.Owner == "0:0" }

// Look is what a node has at the paths of its pools, and beside them.
type Look struct {
	Dirs map[string]*Dir
	// Real has the paths without links of the other directories that Probe was asked for.
	Real map[string]string
}

// Under reports whether a path is dir or in it.
func Under(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// roots are the files that the scripts read. Tests have their own.
type roots struct{ mountinfo, fstab, record string }

var nodeRoots = roots{mountinfo: "/proc/self/mountinfo", fstab: "/etc/fstab", record: RecordPath}

func (r roots) vars() string {
	return "PATH=$PATH:/usr/sbin:/sbin\nmountinfo='" + r.mountinfo + "' fstab='" + r.fstab + "'\n"
}

// functions find the place of a directory that can be missing.
const functions = `# real_of PATH prints the path without links. What is missing at its end stays as it is.
real_of() {
  up=$1
  while [ ! -d "$up" ]; do
    up=${up%/*}
    if [ -z "$up" ]; then up=/; fi
  done
  rest=${1#"$up"}
  up=$(cd "$up" && pwd -P) || return 1
  printf '%s%s\n' "${up%/}" "${rest:+/${rest#/}}"
}

# mount_of REAL prints the place of the file system where it is.
mount_of() {
  awk -v p="$1" '
    { m = $5; if (m == "/" || p == m || index(p, m "/") == 1) { if (length(m) >= length(best)) best = m } }
    END { if (best == "") exit 1; print best }' "$mountinfo"
}

# is_mounted REAL
is_mounted() { awk -v p="$1" '$5 == p { found = 1 } END { exit !found }' "$mountinfo"; }

# lost_of PATH REAL prints a directory of fstab, the path or one above it, where nothing
# is mounted.
lost_of() {
  if [ ! -e "$fstab" ]; then return; fi
  awk -v a="$1" -v b="$2" '
    $1 ~ /^#/ || $2 !~ /^\// || $3 == "swap" { next }
    { d = $2; sub(/\/+$/, "", d) }
    d != "" && (index(a "/", d "/") == 1 || index(b "/", d "/") == 1) { print d }' "$fstab" |
    while read -r d; do
      at=$(real_of "$d")
      if ! is_mounted "$at"; then
        printf '%s\n' "$d"
        break
      fi
    done
}
`

const look = `# look PATH
look() {
  dir=$1
  printf 'dir %s\n' "$dir"
  real=$(real_of "$dir") || return 1
  mount=$(mount_of "$real") || return 1
  printf 'real %s\nmount %s\n' "$real" "$mount"
  lost=$(lost_of "$dir" "$real") || return 1
  if [ -n "$lost" ]; then printf 'lost %s\n' "$lost"; fi

  set --
  above=${real%/*}
  while [ -n "$above" ]; do
    if [ -d "$above" ]; then set -- "$@" "$above"; fi
    above=${above%/*}
  done
  if [ $# -gt 0 ]; then
    stat -c '%a %n' "$@" | while read -r mode name; do
      case $mode in
        *[1357]) ;;
        *) printf 'closed %s\n' "$name" ;;
      esac
    done
  fi

  if [ ! -d "$dir" ]; then
    if [ -e "$dir" ] || [ -L "$dir" ]; then echo other; fi
    return 0
  fi
  about=$(stat -L -c '%a %u:%g' "$dir") || return 1
  printf 'exists %s\n' "$about"
  names=$(ls -A "$dir") || return 1
  if [ -L "$dir/norca-pool" ] || [ -e "$dir/norca-pool" ]; then
    echo pool
    if [ ! -L "$dir/norca-pool" ] && [ ! -s "$dir/norca-pool" ]; then echo empty; fi
    if [ -n "$(find "$dir/norca-pool" -prune -newer "$record" 2>/dev/null)" ]; then echo newer; fi
  else
    has=$(printf '%s\n' "$names" | grep -v -x 'lost+found' | head -n 1 | tr -d '[:cntrl:]' | cut -c 1-100)
    if [ -n "$has" ]; then printf 'has %s\n' "$has"; fi
  fi
  vms=0
  for d in "$dir"/vms/*/ "$dir"/vms/.[!.]*/; do
    if [ -d "$d" ]; then vms=$((vms + 1)); fi
  done
  printf 'vms %d\n' "$vms"
}
`

// beside prints a path, and the same without links.
const beside = `beside() {
  printf 'beside %s\n' "$1"
  other=$(real_of "$1") || return 1
  printf 'is %s\n' "$other"
}
`

const (
	probeEnd  = "norca-end"
	probeLate = "norca-late"
)

// ProbeCommand looks at the directories of pools and at others, and changes nothing.
func ProbeCommand(pools, others []string) string {
	return probeCommand(nodeRoots, limit, pools, others)
}

func probeCommand(at roots, limit time.Duration, pools, others []string) string {
	return "# vm: look at the pools\n# shellcheck disable=SC2016 # the other shell expands them\n" +
		fmt.Sprintf("timeout -s KILL %d sh -c ", int(limit.Seconds())) + connector.ShellQuote(probeScript(at, pools, others)) +
		" || { code=$?; case $code in 124 | 137 | 143) echo " + probeLate + ` ;; *) exit "$code" ;; esac; }`
}

// ProbeScript is what the other shell of ProbeCommand runs. A test that reads scripts sees
// only a text in quotes there.
func ProbeScript(pools, others []string) string { return probeScript(nodeRoots, pools, others) }

func probeScript(at roots, pools, others []string) string {
	var sb strings.Builder
	sb.WriteString("set -u\n" + at.vars() + "record='" + at.record + "'\n" + functions + look + beside)
	for _, p := range pools {
		sb.WriteString("look " + connector.ShellQuote(p) + " || exit 1\n")
	}
	for _, p := range others {
		sb.WriteString("beside " + connector.ShellQuote(p) + " || exit 1\n")
	}
	sb.WriteString("echo " + probeEnd)
	return sb.String()
}

// lateError says which directory does not answer, as far as the node said it.
type lateError struct{ paths []string }

func (e *lateError) Error() string {
	what := "the directory " + e.paths[0] + " does"
	if len(e.paths) > 1 {
		what = "one of the directories " + strings.Join(e.paths, ", ") + " does"
	}
	return fmt.Sprintf("%s not answer within %s. The disk or the file server of its file system can be gone. "+
		"Repair it, or unmount the file system (umount -l), and apply again", what, limit)
}

// Probe looks at the directories of the pools of a node. Of the others it only finds out
// where they are without links.
func Probe(conn connector.Connector, pools, others []string) (*Look, error) {
	if len(pools) == 0 {
		return &Look{}, nil
	}
	type answer struct {
		out string
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		out, err := connector.QueryStdout(conn, ProbeCommand(pools, others))
		answered <- answer{out, err}
	}()
	fail := func(err error) (*Look, error) {
		return nil, fmt.Errorf("the directories of the VM pools (%s) cannot be read: %w", strings.Join(pools, ", "), err)
	}
	select {
	case a := <-answered:
		if a.err != nil {
			return fail(fmt.Errorf("%w (output: %s)", a.err, strings.TrimSpace(a.out)))
		}
		res, err := parse(a.out, pools, others)
		if err != nil {
			return fail(err)
		}
		return res, nil
	case <-time.After(patience):
		return fail(&lateError{pools})
	}
}

func parse(out string, pools, others []string) (*Look, error) {
	res := &Look{Dirs: map[string]*Dir{}, Real: map[string]string{}}
	var d *Dir
	var last string // the path that the node looks at
	ended := false
	for line := range strings.Lines(out) {
		key, rest, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		switch key {
		case "dir":
			d, last = &Dir{Path: rest}, rest
			res.Dirs[rest] = d
			continue
		case "beside":
			d, last = nil, rest
		case "is":
			res.Real[last] = rest
		case probeEnd:
			ended = true
		case probeLate:
			if last == "" {
				return nil, &lateError{pools}
			}
			return nil, &lateError{[]string{last}}
		}
		if d == nil {
			continue
		}
		switch key {
		case "real":
			d.Real = rest
		case "mount":
			d.Mount = rest
		case "lost":
			d.Lost = rest
		case "closed":
			d.Closed = rest // the last one is the highest: the others can be behind it
		case "other":
			d.Other = true
		case "exists":
			mode, owner, _ := strings.Cut(rest, " ")
			m, err := strconv.ParseUint(mode, 8, 32)
			if err != nil {
				return nil, fmt.Errorf("the node answered %q", line)
			}
			d.Exists, d.Mode, d.Owner = true, uint32(m), owner
		case "pool":
			d.Pool = true
		case "newer":
			d.Newer = true
		case "empty":
			d.Empty = true
		case "has":
			d.Has = rest
		case "vms":
			n, err := strconv.Atoi(rest)
			if err != nil {
				return nil, fmt.Errorf("the node answered %q", line)
			}
			d.VMs = n
		}
	}
	complete := ended
	for _, p := range pools {
		d := res.Dirs[p]
		complete = complete && d != nil && d.Mount != "" && d.Real != ""
	}
	for _, p := range others {
		complete = complete && res.Real[p] != ""
	}
	if !complete {
		return nil, errors.New("the answer of the node is not complete")
	}
	return res, nil
}

// MakeCommand makes a directory for root with DirMode, or gives an existing one these
// rights. mount is the place of its file system when the node was asked: the command
// looks again, because a file system can go in the meantime.
func MakeCommand(path, mount string) string { return makeCommand(nodeRoots, path, mount) }

func makeCommand(at roots, path, mount string) string {
	q := connector.ShellQuote
	return "# vm: make the directory of a pool\nset -eu\n" + at.vars() + functions +
		"dir=" + q(path) + "\nreal=$(real_of \"$dir\")\nnow=$(mount_of \"$real\")\n" +
		"if [ \"$now\" != " + q(mount) + " ]; then\n" +
		"  printf 'the file system of %s is that of %s now, and was that of %s\\n' \"$dir\" \"$now\" " + q(mount) + "\n  exit 1\nfi\n" +
		// The user of QEMU has to pass the directories above it too.
		"umask 022\nmkdir -p \"$dir\"\n" +
		fmt.Sprintf("chown 0:0 \"$dir\"\nchmod %04o \"$dir\"", DirMode)
}
