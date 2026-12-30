// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The scripts that change something. Each prints result lines as the steps do
// (log, warn, error), and log only for what it did.

const changeHead = `set -u
log() { printf 'log %s\n' "$*"; }
warn() { printf 'warn %s\n' "$*"; }
refuse() { printf 'error %s\n' "$*"; exit 1; }
`

// disk finds the disk behind the link again.
const disk = `
disk=$(readlink -f "$link") || disk=
if [ ! -L "$link" ] || [ -z "$disk" ] || ! is_block "$disk"; then refuse "the disk $link is not there any more"; fi
`

// RecordCommand writes the record on the node. Somebody else can have applied from
// another computer since this run read the record, and what that apply wrote
// must not be lost: without it nobody knows that a disk was formatted. So the script takes
// a lock and writes only if the record still has the text that this run knows.
func RecordCommand(text string, rec *Record) string {
	return recordCommand(nodeRoots, RecordPath, text, rec)
}

func recordCommand(at roots, record, text string, rec *Record) string {
	q := connector.ShellQuote
	body := "record=" + q(record) + "\nold=" + q(strings.TrimRight(text, "\n")) + "\nnew=" + q(strings.TrimRight(rec.Text(), "\n")) + "\n" + `
umask 077
mkdir -p "${record%/*}" || refuse "${record%/*} cannot be made"
exec 8<"${record%/*}"
take_lock 8 || refuse "another apply writes the record $record: nothing was changed. Apply again when it has ended"
now=
if [ -e "$record" ]; then now=$(cat "$record") || refuse "the record $record cannot be read"; fi
if [ "$now" != "$old" ]; then
  refuse "another apply changed the record $record since this one read it, so its disks are not touched. Apply again"
fi
{ printf '%s\n' "$new" >"$record.new" && mv -f "$record.new" "$record"; } 2>/dev/null || refuse "the record $record cannot be written"
`
	return "# storage: write the record\n" + changeHead + at.vars() + step.UsedFunctions(functions+lockFunctions, body) + body
}

const lockFunctions = `
# take_lock NUMBER takes the lock of an open file, for which it waits half a minute.
take_lock() {
  o_tries=0
  until flock -n -x "$1"; do
    o_tries=$((o_tries + 1))
    if [ "$o_tries" -ge 30 ]; then return 1; fi
    sleep 1
  done
}
`

// FormatCommand makes the file system of an entry on an empty disk. It takes the
// lock of the disk, does all checks of an empty disk again, and only then calls
// the tool, without its option to force. mkfs.xfs then looks for an old file system
// once more. mkfs.ext4 does that only at a terminal: for ext4 the checks here are
// the only ones, together with the exclusive open of the disk. The record on the node must have the
// UUID already: without it a run that stops here would leave a file system that
// nobody knows.
func FormatCommand(e *Entry) string { return formatCommand(nodeRoots, RecordPath, e) }

func formatCommand(at roots, record string, e *Entry) string {
	q := connector.ShellQuote
	mkfs := `mkfs.xfs -q -m uuid="$uuid" "$disk"`
	if e.Filesystem == config.FilesystemExt4 {
		mkfs = `mkfs.ext4 -q -U "$uuid" "$disk"`
	}
	body := "link=" + q(e.Device) + "\nuuid=" + q(e.UUID) + "\nrecord=" + q(record) + "\nempty=" + q(allOK()) + "\n" + disk + `
exec 9<"$disk"
take_lock 9 || refuse "another program holds the lock of $disk"
if [ "$(readlink -f "$link")" != "$disk" ]; then refuse "$link leads to another disk now"; fi
grep -qF "\"$uuid\"" "$record" || refuse "the record $record does not have the UUID $uuid, so nothing is formatted"
# This script has the disk open itself, for the lock.
found=$(exec 9<&-; disk_checks "$disk")
if [ "$found" != "$empty" ]; then
  refuse "$link ($disk) is not empty now: $(printf '%s\n' "$found" | grep -v ' ok$' | text)"
fi
if ! out=$(` + mkfs + ` </dev/null 2>&1); then
  refuse "the format of $link ($disk) failed: $(printf '%s' "$out" | text)"
fi
now=$(limited blkid -p -o value -s UUID "$disk")
if [ "$now" != "$uuid" ]; then refuse "$link ($disk) has the UUID $now after the format, not $uuid"; fi
log "$link formatted as ` + e.Filesystem + ` (UUID $uuid)"
`
	return "# storage: format an empty disk\n" + changeHead + at.vars() + step.UsedFunctions(functions+lockFunctions, body) + body
}

// lockDir makes a directory in which nobody can write while nothing is mounted
// there: also root cannot, if the file system knows the immutable flag.
const lockDir = `
# lock_dir DIR makes a directory and locks it. It must be empty.
lock_dir() {
  (umask 022 && mkdir -p "$1") || refuse "$1 cannot be made"
  d_state=$(dir_state "$1")
  if [ "$d_state" != empty ]; then refuse "$1 is not an empty directory: $d_state"; fi
  unlock_dir "$1"
  chmod 0000 "$1" || refuse "the mode of $1 cannot be changed"
  chattr +i "$1" 2>/dev/null ||
    warn "$1 cannot get the immutable flag (chattr): if the disk is missing one day, root can write into the directory on the system disk"
}

# unlock_dir DIR takes the lock from a directory.
unlock_dir() { chattr -i "$1" 2>/dev/null; chmod 0755 "$1"; }

# leave_dir DIR takes the lock from a directory where nothing is mounted any
# more, and removes it if it is empty. It fails if nobody can say what is mounted.
leave_dir() {
  if [ ! -d "$1" ] || [ -L "$1" ]; then return 0; fi
  v_point=$(mount_point "$1") || return 1
  if [ -z "$v_point" ]; then
    unlock_dir "$1"
    rmdir "$1" 2>/dev/null
  fi
  return 0
}
`

// LockCommand makes and locks the directory of an entry that is not mounted yet. It
// comes before the line in /etc/fstab: a node that starts between the two steps
// mounts the file system by itself, and then nobody would lock what is below.
func LockCommand(dir string) string { return lockCommand(nodeRoots, dir) }

func lockCommand(at roots, dir string) string {
	body := "dir=" + connector.ShellQuote(dir) + `
at=$(mount_point "$dir") || refuse "the mounts of the node cannot be read"
if [ -n "$at" ]; then refuse "something was mounted at $dir since the checks: $at"; fi
lock_dir "$dir"
`
	return "# storage: lock the directory\n" + changeHead + at.vars() + step.UsedFunctions(functions+lockDir, body) + body
}

// LockBelowCommand locks the directory below a file system that is mounted.
func LockBelowCommand(dir string) string { return lockBelowCommand(nodeRoots, dir) }

func lockBelowCommand(at roots, dir string) string {
	body := "dir=" + connector.ShellQuote(dir) + `
if below_mount "$dir" lock; then
  log "the directory below the mount $dir is locked"
else
  warn "the directory below the mount $dir cannot be locked: if the disk is missing one day, programs can write into it, and fill the disk of the system"
fi
`
	return "# storage: lock the directory below a mount\n" + changeHead + at.vars() + step.UsedFunctions(functions, body) + body
}

// MountCommand mounts an entry whose line is in /etc/fstab. leaves is the
// directory where it was mounted before, "" for none. With selinux the root of
// the file system gets the label of the policy.
func MountCommand(e *Entry, leaves string, selinux bool) string {
	return mountCommand(nodeRoots, e, leaves, selinux)
}

func mountCommand(at roots, e *Entry, leaves string, selinux bool) string {
	q := connector.ShellQuote
	label := ""
	if selinux {
		label = `if command -v restorecon >/dev/null 2>&1; then
  restorecon "$dir" ` + FstabPath + ` || warn "the SELinux label of $dir is not restored"
else
  warn "SELinux is on, but restorecon (policycoreutils) is missing: the label of $dir is not restored"
fi
`
	}
	old := ""
	if leaves != "" {
		old = "leave_dir " + q(leaves) + " || warn " + q("the mounts of the node cannot be read, so the old directory "+leaves+" stays as it is") + "\n"
	}
	body := "link=" + q(e.Device) + "\nuuid=" + q(e.UUID) + "\ndir=" + q(e.Mount) + "\n" + disk + `
now=$(limited blkid -p -o value -s UUID "$disk")
if [ "$now" != "$uuid" ]; then refuse "$link ($disk) has the UUID $now, not $uuid"; fi
# /etc/fstab names the file system by its UUID: with two of them nobody can say which one is mounted.
others=$(twins "${disk##*/}" "$uuid") || refuse "the UUIDs of the other disks cannot be read: nothing was mounted"
others=$(printf '%s' "$others" | text)
if [ -n "$others" ]; then refuse "the node has the file system $uuid on $disk and also on $others: nothing was mounted"; fi
at=$(mount_point "$dir") || refuse "the mounts of the node cannot be read"
number=$(cat "$norca_sys/class/block/${disk##*/}/dev")
# Once it is mounted, the directory is the root of the file system.
if [ -z "$at" ]; then
  lock_dir "$dir"
elif [ "${at%% *}" != "$number" ]; then
  refuse "something else is mounted at $dir: $at"
fi
if ! who=$(opened_by "$number"); then refuse "the open files of the node cannot be read"; fi
if [ -n "$who" ]; then refuse "$link ($disk) is open in $who: nothing was mounted"; fi
if [ -d /run/systemd/system ]; then systemctl daemon-reload || refuse "systemctl daemon-reload failed"; fi
# The name of the disk by its UUID, for which systemd waits.
if command -v udevadm >/dev/null 2>&1; then
  udevadm trigger --action=change "$norca_sys/class/block/${disk##*/}" 2>/dev/null
  udevadm settle --timeout=30 2>/dev/null
fi
out=$(mount "$dir" 2>&1)
rc=$?
at=$(mount_point "$dir")
# systemd can have mounted it in the meantime. Then mount fails, and all is well.
if [ "$rc" != 0 ] && [ "${at%% *}" != "$number" ]; then
  refuse "$dir cannot be mounted: $(printf '%s' "$out" | text)"
fi
if [ "${at%% *}" != "$number" ]; then
  umount "$dir"
  refuse "at $dir something else than $disk was mounted: $at"
fi
` + label + old + `log "$link mounted at $dir"
`
	return "# storage: mount\n" + changeHead + at.vars() + step.UsedFunctions(functions+lockDir, body) + body
}

// ReloadCommand has systemd read /etc/fstab again.
const ReloadCommand = "if [ -d /run/systemd/system ]; then systemctl daemon-reload; fi"

// Run runs one of the scripts that change something. what is the change in
// words, for a preview. The logs and warnings are for the user.
func Run(conn connector.Connector, what, script string) (logs, warnings []string, err error) {
	out, err := connector.Change(conn, what, script)
	var refused []string
	for line := range strings.Lines(out) {
		switch key, rest, _ := strings.Cut(strings.TrimSpace(line), " "); key {
		case "log":
			logs = append(logs, rest)
		case "warn":
			warnings = append(warnings, rest)
		case "error":
			refused = append(refused, rest)
		}
	}
	switch {
	case len(refused) > 0:
		err = errors.New(strings.Join(refused, "; "))
	case err != nil:
		err = fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out))
	}
	return logs, warnings, err
}

// NewUUID is a random UUID (version 4) for a new file system.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // it never fails
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// storagePackage is the package of a command, "" for one that no package of
// the deployer brings.
func storagePackage(tool string) string {
	switch tool {
	case "lsblk", "blkid", "wipefs", "flock", "blockdev", "mount", "umount":
		return "util-linux"
	case "xargs":
		return "findutils"
	case "mkfs.xfs":
		return "xfsprogs"
	case "mkfs.ext4":
		return "e2fsprogs"
	}
	return ""
}

// Packages are the packages that bring the missing commands. The error names a
// command that none of them brings.
func Packages(tools []string) ([]string, error) {
	var res []string
	for _, name := range []string{"util-linux", "findutils", "xfsprogs", "e2fsprogs"} {
		for _, t := range tools {
			if storagePackage(t) == name {
				res = append(res, name)
				break
			}
		}
	}
	for _, t := range tools {
		if storagePackage(t) == "" {
			return nil, fmt.Errorf("the node has no command %s", t)
		}
	}
	return res, nil
}

// InstallCommand installs packages from the repositories that the node has.
func InstallCommand(manager string, packages []string) (string, error) {
	names := strings.Join(packages, " ")
	switch manager {
	case config.PackageManagerApt:
		return "export DEBIAN_FRONTEND=noninteractive\n" +
			"apt-get -q -o DPkg::Lock::Timeout=300 update &&\n" +
			"apt-get -q -y -o DPkg::Lock::Timeout=300 install --no-install-recommends " + names, nil
	case config.PackageManagerDnf:
		return "dnf -q -y --setopt=install_weak_deps=False install " + names, nil
	case config.PackageManagerApk:
		return "apk add -q --wait 300 --update-cache " + names, nil
	}
	return "", fmt.Errorf("the node has no package manager that the deployer knows: install the packages %s by hand", names)
}

// The uninstall of a node deletes directories, and with purge_data also those of
// the data. The data on a disk of the storage block must stay whatever happens: so
// the script unmounts its file systems, then looks at all mounts of the node, and
// deletes nothing as long as one of these file systems can be in the way. It
// knows them by the disk that is mounted and not by the directory of the
// record, because the user can have mounted the disk elsewhere, or a second time.

// RemoveFragment unmounts the file systems of a node that leaves and removes
// their lines from /etc/fstab, as a part of the script that uninstalls Norca
// (UninstallScript): after the end of its tasks, and before anything is deleted. It
// never deletes what is on a file system. It ends the script when one is in use,
// and when one could still be mounted at, above or below a directory of deletes, the
// ones that the script deletes. dataDir is the directory of the agent, in which
// mounts of its tasks can be left.
func RemoveFragment(entries []Entry, dataDir string, deletes []string) string {
	return removeFragment(FstabPath, entries, dataDir, deletes)
}

func removeFragment(fstab string, entries []Entry, dataDir string, deletes []string) string {
	q := connector.ShellQuote
	// What is mounted deeper has to go first.
	entries = slices.SortedStableFunc(slices.Values(entries), func(a, b Entry) int { return cmp.Compare(b.Mount, a.Mount) })
	var b strings.Builder
	if slices.Contains(deletes, dataDir) || slices.ContainsFunc(entries, func(e Entry) bool { return dataDir == e.Mount || strings.HasPrefix(dataDir, e.Mount+"/") }) {
		b.WriteString("unmount_below " + q(dataDir))
		for i := range entries {
			b.WriteString(" " + q(entries[i].Mount))
		}
		b.WriteString("\n")
	}
	if len(entries) == 0 {
		return b.String()
	}
	for i := range entries {
		b.WriteString("storage_leaves " + q(entries[i].Mount) + " " + q(entries[i].UUID) + "\n")
	}
	for _, dir := range deletes {
		b.WriteString("storage_clear " + q(uuids(entries)) + " " + q(dir) + "\n")
	}
	b.WriteString("storage_fstab " + q(fstab) + "\n")
	return b.String()
}

// DeleteLine deletes a directory with what is in it, but nothing on another file
// system, and nothing on one of the entries. keep is a file that stays, "" for none.
func DeleteLine(entries []Entry, dir, keep string) string {
	q := connector.ShellQuote
	return "delete_dir " + q(uuids(entries)) + " " + q(dir) + " " + q(keep) + "\n"
}

func uuids(entries []Entry) string {
	var res []string
	for i := range entries {
		res = append(res, entries[i].UUID)
	}
	return strings.Join(res, " ")
}

// UninstallScript completes a script with the functions that RemoveFragment and
// DeleteLine call.
func UninstallScript(body string) string { return uninstallScript(nodeRoots, body) }

func uninstallScript(at roots, body string) string {
	return at.vars() + step.UsedFunctions(functions+lockDir+leaveFunctions, body) + body
}

// placeAwk has awk write the directory n_dir as the kernel writes the place of a mount into
// mountinfo, to d. It goes by each character: what gsub does with a backslash is not the same in
// each awk.
const placeAwk = `BEGIN {
      n = ENVIRON["n_dir"]
      for (i = 1; i <= length(n); i++) {
        c = substr(n, i, 1)
        if (c == "\\") c = "\\134"; else if (c == " ") c = "\\040"; else if (c == "\t") c = "\\011"; else if (c == "\n") c = "\\012"
        d = d "" c
      }
    }`

const leaveFunctions = `
# shellcheck disable=SC2016 # the variables are those of awk
# mounts_at DIR prints the mounts at a directory and above it, and mounts_below
# DIR those below it: MAJOR:MINOR=TYPE=PLACE, the place as mountinfo writes it.
# They fail if the mounts cannot be read.
mounts_at() { mounts_near "$1" '$5 == "/" || index(d "/", $5 "/") == 1'; }
# shellcheck disable=SC2016
mounts_below() { mounts_near "$1" 'index($5, d "/") == 1'; }
mounts_near() {
  n_dir=${1%/}
  # A link above the directory leads to another place, and one at its end is deleted itself. The
  # shell takes the line breaks from the end of an answer, so there is a dot behind them.
  n_up=$(cd -P "${n_dir%/*}/" 2>/dev/null && pwd -P && echo .) || return 1
  n_up=${n_up%??}
  n_dir=${n_up%/}/${n_dir##*/}
  n_dir=${n_dir%/} awk '` + placeAwk + ` $5 == "/" { root = 1 }
    '"$2"' { for (i = 7; i < NF && $i != "-"; i++); print $3 "=" $(i + 1) "=" $5 } END { exit !root }' "$norca_proc/self/mountinfo" 2>/dev/null
}

# unmount_below DIR PLACE... unmounts what tasks left below a directory, but not
# what is mounted at one of the places.
unmount_below() {
  b_dir=$1
  shift
  mounts_below "$b_dir" 2>/dev/null | cut -d = -f 3- | sort -r | while read -r b_at; do
    # A line break at the end of the name must stay, or this is another place.
    b_at=$(printf '%b.' "$(printf '%s' "$b_at" | sed 's/\\\([0-7][0-7][0-7]\)/\\0\1/g')")
    b_at=${b_at%.}
    for b_place in "$@"; do
      if [ "$b_place" = "$b_at" ]; then continue 2; fi
    done
    umount -l "$b_at" 2>/dev/null
  done
}

# storage_leaves DIR UUID unmounts the file system, if it is this one.
storage_leaves() {
  l_tries=0
  while :; do
    if ! l_point=$(mount_point "$1"); then
      echo "error the mounts of the node cannot be read, so nothing was deleted: find out why, and apply again"
      exit 1
    fi
    if [ -z "$l_point" ]; then break; fi
    if [ "$(fs_uuid "${l_point%% *}")" != "$2" ]; then
      # Something of the user can have been mounted there before.
      if [ "$l_tries" != 0 ]; then break; fi
      echo "error at $1 is another file system than $2 ($l_point): nothing was deleted. Unmount it by hand, and apply again"
      exit 1
    fi
    l_tries=$((l_tries + 1))
    if ! l_out=$(umount "$1" 2>&1) || [ "$l_tries" -gt 9 ]; then
      echo "error $1 cannot be unmounted, so nothing was deleted: $(printf '%s' "$l_out" | text). Stop the programs that use it, and apply again"
      exit 1
    fi
  done
  if [ "$l_tries" != 0 ]; then echo "log $1 is unmounted: the file system $2 stays on its disk with all its data"; fi
  leave_dir "$1"
}

# storage_clear UUIDS DIR ends the script if one of the file systems is mounted at,
# above or below a directory that will be deleted, or if nobody can say so.
storage_clear() {
  if [ ! -e "$2" ] && [ ! -L "$2" ]; then return; fi
  if ! k_near=$(mounts_at "$2" && mounts_below "$2"); then
    echo "error the mounts of the node cannot be read, so $2 is not deleted: find out why, and apply again"
    exit 1
  fi
  # A file system of the storage block is never the one at /, and nobody can unmount that.
  k_top=" $(printf '%s\n' "$k_near" | sed -n 's|=[^=]*=/$||p' | tr '\n' ' ')"
  set -f # a * in the name of a place is no pattern
  for k_one in $k_near; do
    set +f
    k_num=${k_one%%=*}
    k_at=${k_one#*=}
    case "$k_top" in *" $k_num "*) continue ;; esac
    # The storage block has no other types.
    case "${k_at%%=*}" in xfs | ext[234]) ;; *) continue ;; esac
    k_at=${k_at#*=}
    k_uuid=$(fs_uuid "$k_num")
    case "$k_uuid" in
    '')
      echo "error the UUID of the file system at $k_at (device $k_num) cannot be read, and it could be one of the storage block: so $2 is not deleted. Unmount it by hand if it is, and apply again"
      exit 1
      ;;
    esac
    case " $1 " in
    *" $k_uuid "*)
      echo "error the file system $k_uuid of the storage block is still mounted at $k_at, so $2 is not deleted. Unmount it by hand (umount $k_at), and apply again"
      exit 1
      ;;
    esac
  done
  set +f
}

# delete_dir UUIDS DIR KEEP deletes a directory. It asks for the mounts right
# before: one that came in the meantime, or that could not be unmounted, stops
# it. find then stays on the file system of the directory in any case (busybox does
# it since 1.37, and Alpine 3.22 has this one).
delete_dir() {
  if [ ! -e "$2" ] && [ ! -L "$2" ]; then return; fi
  if [ -n "$3" ] && [ -L "$2" ]; then
    # Only the directory of the deployer has a file that stays. If it is a link, what is in it
    # has to go, and the link stays. A link that leads nowhere has nothing.
    d_real=$(cd -P "$2" 2>/dev/null && pwd -P) || return 0
    set -- "$1" "$d_real" "$d_real/${3##*/}"
  fi
  if [ -n "$1" ]; then storage_clear "$1" "$2"; fi
  if ! d_below=$(mounts_below "$2"); then
    echo "error the mounts of the node cannot be read, so $2 is not deleted"
    return
  fi
  if [ -n "$d_below" ]; then
    echo "error $2 is not deleted, because something is mounted in it: $(printf '%s\n' "$d_below" | cut -d = -f 3- | text)"
    return
  fi
  if [ -z "$3" ]; then
    delete_tree "$2"
  else
    find "$2" -xdev -mindepth 1 -depth ! -path "$3" -delete
    rmdir "$2" 2>/dev/null
  fi
}

# delete_tree DIR deletes a directory in which nothing is mounted. A btrfs subvolume (it has the
# inode 256) has a device number of its own without a mount, so find leaves it. A task chose the
# names in the directory, so find gives each one to the other shell as it is: in a text, a name
# with a line break would be the path of something else.
delete_tree() {
  if find "$1" -xdev -depth -delete 2>/dev/null && [ ! -d "$1" ]; then return; fi
  # find puts the path in place of each {} of what it runs, also in the middle of a text. So the
  # text of the script, which has one, is a variable that the other shell reads.
  # shellcheck disable=SC2016 # the other shell expands them
  norca_tree='
    top=$(pwd -P && echo .) || exit
    top=${top%??}
    up=${1%/*}
    name=${1##*/}
    # Somebody can have put a link in the way since find saw the path. So this goes to the
    # directory above, looks where it is, and takes only the name from there on.
    cd -P "$up/" 2>/dev/null && here=$(pwd -P && echo .) || exit
    here=${here%??}
    if [ "${here%/}" != "${top%/}${up#.}" ] || [ -L "./$name" ] || [ ! -d "./$name" ]; then exit; fi
    if [ "$(stat -f -c %t "./$name")" != 9123683e ]; then exit; fi
    # The top of a btrfs that somebody mounted since has the inode 256 too.
    if ! n_dir=${here%/}/$name awk "$norca_awk" "$norca_proc/self/mountinfo" 2>/dev/null; then
      echo "error something is mounted in $(printf %s "$here/$name" | tr "\n\t" "  "), or nobody can say so: it is not deleted"
      exit
    fi
    find "./$name" -xdev -depth -delete 2>/dev/null
    if [ ! -d "./$name" ]; then exit; fi
    find "./$name" -xdev -mindepth 1 -type d -inum 256 -exec sh -c "eval \"\$norca_tree\"" sh {} \;
    find "./$name" -xdev -depth -delete
  '
  # shellcheck disable=SC2016 # the variables are those of awk
  norca_awk='` + placeAwk + ` $5 == "/" { root = 1 } $5 == d || index($5, d "/") == 1 { there = 1 } END { exit there || !root }'
  export norca_tree norca_awk norca_proc
  # shellcheck disable=SC2016
  (cd -P "${1%/*}/" 2>/dev/null && find "./${1##*/}" -xdev -mindepth 1 -type d -inum 256 -exec sh -c 'eval "$norca_tree"' sh {} \; 2>/dev/null)
  if [ -e "$1" ] || [ -L "$1" ]; then find "$1" -xdev -depth -delete; fi
}

# storage_fstab FILE removes the lines of the deployer. They stay if their end
# is not there, because nobody can say then which lines are its own.
storage_fstab() {
  if ! grep -qxF '` + fstabBegin + `' "$1" 2>/dev/null; then return; fi
  if cp -p "$1" "$1.norca" &&
    awk '$0 == "` + fstabBegin + `" { inside = 1; next } $0 == "` + fstabEnd + `" && inside { inside = 0; next } !inside { print } END { exit inside }' "$1" >"$1.norca" &&
    mv -f "$1.norca" "$1"; then
    if [ -d /run/systemd/system ]; then systemctl daemon-reload; fi
    return
  fi
  rm -f "$1.norca"
  echo "error the lines of the deployer cannot be removed from $1, so nothing was deleted. Remove them by hand, and apply again"
  exit 1
}
`
