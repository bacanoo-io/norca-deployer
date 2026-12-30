// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import "strings"

// Checks are the checks of an empty disk, in the order in which disk_checks
// prints them. A disk is empty only if each of them says ok: one that is
// missing, that failed or that did not end counts as a disk with data.
var Checks = []string{"kind", "size", "partitions", "holders", "mounts", "swap", "programs", "blkid", "wipefs", "first", "last"}

// allOK is what disk_checks prints for an empty disk, and nothing else.
func allOK() string {
	lines := make([]string, 0, len(Checks))
	for _, c := range Checks {
		lines = append(lines, "check "+c+" ok")
	}
	return strings.Join(lines, "\n")
}

// roots are the directories that the functions read. Tests have their own.
type roots struct{ sys, proc, mnt string }

var nodeRoots = roots{sys: "/sys", proc: "/proc", mnt: "/mnt"}

// vars are the variables of the functions. A login without the directories of
// the system programs on its PATH must not look like a node without tools.
func (r roots) vars() string {
	return "PATH=$PATH:/usr/sbin:/sbin\n" +
		"# shellcheck disable=SC2034 # not each script needs all of them\n" +
		"norca_sys='" + r.sys + "' norca_proc='" + r.proc + "' norca_mnt='" + r.mnt + "'\nLC_ALL=C\nexport LC_ALL\n"
}

// functions are the POSIX sh functions of the probe and of the scripts that
// change a disk: the check right before a format is the text of the first one.
// They print each value with printf. The echo of dash makes a line break of a \012,
// and a task can choose the name of a mount or of a file.
const functions = `# limited runs a command that only reads, for at most a minute. The timeout of busybox
# leaves a process behind for up to a second. It must not keep the locks of the script,
# or the next apply says that a format still runs.
limited() { timeout 60 "$@" 8<&- 9<&-; }

is_block() { [ -b "$1" ]; }

# text prints its input as one short line.
text() { tr -s '\n\t ' '   ' | cut -c 1-200 | sed 's/^ *//; s/ *$//'; }

# result CHECK ok|found|failed [DETAIL] prints one line, whatever the detail is.
result() {
  if [ "$2" = ok ]; then printf 'check %s ok\n' "$1"; return; fi
  printf 'check %s %s %s\n' "$1" "$2" "$(printf '%s' "$3" | text)"
}

# mounted_at NUMBER prints where a device (MAJOR:MINOR) is mounted, also for
# the programs with mounts of their own, as those in containers. It fails if the
# mounts cannot be read: every node has one at /.
mounted_at() {
  cat "$norca_proc"/self/mountinfo "$norca_proc"/[0-9]*/mountinfo 2>/dev/null |
    awk -v n="$1" '$5 == "/" { root = 1 } $3 == n && !($5 in seen) { seen[$5] = 1; print $5 } END { exit !root }'
}

# opened_by NUMBER prints the programs that have a disk (MAJOR:MINOR) open, except
# this script. A virtual machine or a storage server has a raw disk open, and the kernel
# shows neither a mount nor a holder for it. The name of the file says nothing: such a
# program can have its own /dev. It fails if the open files cannot be read.
opened_by() {
  o_dev=$(printf '%x:%x' "${1%%:*}" "${1##*:}") || return 1
  # Programs that only look at a disk, as those of udev, close it at once.
  for o_try in 1 2 3; do
    if [ "$o_try" != 1 ]; then sleep 1; fi
    # The limit is around stat itself: the timeout of busybox stops only the program that it
    # starts, and not the children. stat gives 1 for the files of programs that end in the
    # meantime, and 255 ends xargs.
    # shellcheck disable=SC2016 # the other shell expands them
    o_list=$(printf '%s\n' "$norca_proc"/[0-9]*/fd/* |
      xargs sh -c 'timeout 60 stat -L -c "%F|%t:%T|%n" "$@"; if [ "$?" -gt 1 ]; then exit 255; fi' sh 2>/dev/null) || return 1
    if [ -z "$o_list" ]; then return 1; fi
    o_found=$(printf '%s\n' "$o_list" | grep -F "block special file|$o_dev|" |
      while read -r o_file; do
        o_pid=${o_file%/fd/*}
        o_pid=${o_pid##*/}
        if [ "$o_pid" != "$$" ]; then
          printf '%s (%s) ' "$(cat "$norca_proc/$o_pid/comm" 2>/dev/null)" "$o_pid"
        fi
      done)
    if [ -z "$o_found" ]; then return 0; fi
  done
  printf '%s\n' "$o_found"
}

# mebibyte DEVICE SECTOR says whether the MiB from this sector on is zero.
mebibyte() {
  m_out=$(limited dd if="$1" bs=512 skip="$2" count=2048 2>/dev/null | od -An -v -tx1 |
    awk '{ bytes += NF } /[1-9a-f]/ { data = 1 } END { print bytes + 0, data + 0 }')
  case "$m_out" in
  "1048576 0") echo ok ;;
  "1048576 1") echo "found it is not zero" ;;
  *) echo "failed it could not be read" ;;
  esac
}

# disk_checks DEVICE prints the result of each check, always all of them in the
# same order. DEVICE is the path without links.
disk_checks() {
  c_dev=$1
  c_name=${1##*/}
  c_dir=$norca_sys/class/block/$c_name

  c_num=$(cat "$c_dir/dev" 2>/dev/null)
  c_ro=$(cat "$c_dir/ro" 2>/dev/null)
  c_dm=
  if [ -e "$c_dir/dm" ]; then c_dm=$(cat "$c_dir/dm/uuid" 2>/dev/null) || c_dm=unknown; fi
  if [ -z "$c_num" ] || [ -z "$c_ro" ]; then
    result kind failed "$c_dir cannot be read"
  elif [ -e "$c_dir/partition" ]; then
    result kind found "it is a partition"
  elif [ -e "$c_dir/md" ]; then
    result kind found "it is a RAID"
  elif [ "$c_ro" != 0 ]; then
    result kind found "it can only be read"
  elif [ -e "$c_dir/dm" ]; then
    case "$c_dm" in
    LVM-*-*) result kind found "it is a part of a logical volume" ;;
    LVM-?*) result kind ok ;;
    *) result kind found "it is a volume of the device mapper, and no logical volume" ;;
    esac
  else
    result kind ok
  fi

  c_size=$(cat "$c_dir/size" 2>/dev/null)
  case "$c_size" in
  '' | *[!0-9]*) c_size=0; result size failed "the size cannot be read" ;;
  *) if [ "$c_size" -ge 4096 ]; then result size ok; else result size found "it is smaller than 2 MiB"; fi ;;
  esac

  c_found=
  for c_part in "$c_dir/$c_name"*; do
    if [ -e "$c_part/partition" ]; then c_found="$c_found ${c_part##*/}"; fi
  done
  if [ ! -d "$c_dir" ]; then
    result partitions failed "$c_dir cannot be read"
  elif [ -n "$c_found" ]; then
    result partitions found "it has the partitions$c_found"
  else
    result partitions ok
  fi

  if ! c_found=$(ls -A "$c_dir/holders" 2>/dev/null); then
    result holders failed "$c_dir/holders cannot be read"
  elif [ -n "$c_found" ]; then
    result holders found "it is used by $c_found"
  else
    result holders ok
  fi

  if ! c_found=$(mounted_at "$c_num"); then
    result mounts failed "the mounts of the node cannot be read"
  elif [ -n "$c_found" ]; then
    result mounts found "it is mounted at $c_found"
  else
    result mounts ok
  fi

  c_found=failed
  if [ -r "$norca_proc/swaps" ]; then
    while read -r c_file _; do
      if [ "$c_file" = Filename ]; then
        c_found=ok
      elif [ "$(readlink -f "$c_file")" = "$c_dev" ]; then
        c_found=swap
        break
      fi
    done <"$norca_proc/swaps"
  fi
  case "$c_found" in
  ok) result swap ok ;;
  swap) result swap found "it is swap space" ;;
  *) result swap failed "the swap space of the node cannot be read" ;;
  esac

  if ! c_found=$(opened_by "$c_num"); then
    result programs failed "the open files of the node cannot be read"
  elif [ -n "$c_found" ]; then
    result programs found "it is open in $c_found"
  else
    result programs ok
  fi

  c_found=$(limited blkid -p -o export "$c_dev" 2>&1)
  c_rc=$?
  if [ "$c_rc" = 2 ] && [ -z "$c_found" ]; then
    result blkid ok
  elif [ "$c_rc" = 0 ] && [ -n "$c_found" ]; then
    result blkid found "$c_found"
  elif [ "$c_rc" = 8 ]; then
    result blkid found "it has several signatures"
  else
    result blkid failed "blkid ended with $c_rc $c_found"
  fi

  c_found=$(limited wipefs -n "$c_dev" 2>&1)
  c_rc=$?
  if [ "$c_rc" != 0 ]; then
    result wipefs failed "wipefs ended with $c_rc $c_found"
  elif [ -n "$c_found" ]; then
    result wipefs found "$c_found"
  else
    result wipefs ok
  fi

  # Another node can have written to the disk after this one read it.
  if [ "$c_size" -ge 4096 ] && limited blockdev --flushbufs "$c_dev" >/dev/null 2>&1; then
    c_found=$(mebibyte "$c_dev" 0)
    result first "${c_found%% *}" "the first MiB: ${c_found#* }"
    c_found=$(mebibyte "$c_dev" $((c_size - 2048)))
    result last "${c_found%% *}" "the last MiB: ${c_found#* }"
  else
    result first failed "the first MiB could not be read"
    result last failed "the last MiB could not be read"
  fi
}

# mount_point DIR prints what is mounted at a directory: MAJOR:MINOR, the root
# in the file system, its type and the source. Of several it is the last one. It
# fails if the mounts cannot be read: nothing at all is not "not mounted".
mount_point() {
  awk -v d="$1" '$5 == "/" { root = 1 } $5 == d { for (i = 7; i < NF && $i != "-"; i++); found = $3 " " $4 " " $(i + 1) " " $(i + 2) } END { if (found != "") print found; exit !root }' \
    "$norca_proc/self/mountinfo" 2>/dev/null
}

# dir_state DIR says what a directory is: absent, empty, full NAME, file, link
# (the directory or one above it) or failed.
dir_state() {
  s_dir=$1
  while [ ! -e "$s_dir" ] && [ ! -L "$s_dir" ]; do
    s_dir=${s_dir%/*}
    if [ -z "$s_dir" ]; then s_dir=/; fi
  done
  if [ -e "$s_dir" ] && [ ! -d "$s_dir" ] && [ ! -L "$s_dir" ]; then echo file; return; fi
  s_real=$(cd -P "$s_dir" 2>/dev/null && pwd -P) || { echo failed; return; }
  if [ "$s_real" != "$s_dir" ]; then printf '%s\n' "link $s_real"; return; fi
  if [ "$s_dir" != "$1" ]; then echo absent; return; fi
  # Without the dot, the shell takes a name of line breaks from the end of the list.
  if ! s_list=$(ls -A "$s_dir" 2>/dev/null && echo .); then echo failed; return; fi
  if [ "$s_list" = . ]; then echo empty; return; fi
  s_list=$(printf '%s' "${s_list%.}" | text)
  printf '%s\n' "full ${s_list:-a file without a readable name}"
}

# dev_uuid NAME prints the UUID of what is on a disk, a partition or a volume, by
# its name in /sys, and nothing if it cannot be read.
dev_uuid() { limited blkid -p -o value -s UUID "/dev/$(printf '%s' "$1" | tr '!' /)" 2>/dev/null; }

# fs_uuid NUMBER is dev_uuid for a device (MAJOR:MINOR).
fs_uuid() {
  for u_file in "$norca_sys"/class/block/*/dev; do
    if [ "$(cat "$u_file" 2>/dev/null)" = "$1" ]; then
      u_name=${u_file%/dev}
      dev_uuid "${u_name##*/}"
      return
    fi
  done
}

# below NAME prints the disks and volumes that a volume is directly on, the disk
# for a partition, and all_below NAME also those that these are on.
below() {
  for b_slave in "$norca_sys/class/block/$1/slaves"/*; do
    [ -e "$b_slave" ] || continue
    b_name=${b_slave##*/}
    if [ -e "$norca_sys/class/block/$b_name/partition" ]; then
      b_name=$(readlink -f "$norca_sys/class/block/$b_name/..")
      b_name=${b_name##*/}
    fi
    printf '%s\n' "$b_name"
  done
}
all_below() {
  a_more=$(below "$1")
  while [ -n "$a_more" ]; do
    printf '%s\n' "$a_more"
    a_next=
    for a_one in $a_more; do a_next="$a_next $(below "$a_one")"; done
    # shellcheck disable=SC2086 # the words are names
    a_more=$(printf '%s\n' $a_next)
  done
}

# twins NAME UUID prints the other disks, partitions and volumes of the node with this
# UUID. The single paths of a disk and the disks of a volume are no other ones. It
# fails if nobody can say so. lsblk asks udev, so a disk that does not answer any more
# does not hold it up. Only one that udev names is read: udev can be late.
twins() {
  t_own=" $(all_below "$1" | tr '\n' ' ') $1 "
  t_all=$(limited lsblk -n -r -o KNAME,UUID 2>/dev/null) || return 1
  printf '%s\n' "$t_all" | tr / '!' | sort -u | while read -r t_name t_uuid; do
    if [ "$t_uuid" != "$2" ]; then continue; fi
    case "$t_own" in *" $t_name "*) continue ;; esac
    if [ "$(cat "$norca_sys/class/block/$t_name/hidden" 2>/dev/null)" = 1 ]; then continue; fi
    if [ "$(dev_uuid "$t_name")" = "$2" ]; then printf '%s\n' "$t_name"; fi
  done
}

# below_mount DIR look|lock looks at the directory that a mount at DIR hides, or
# locks it. It does so with mounts of its own (a mount namespace), so no other
# program notices anything: there it binds the directory above to another place,
# where the mounts in it do not show. look prints locked, open or full NAME. It fails if
# the node cannot do this.
below_mount() {
  h_own=$(readlink "$norca_proc/self/ns/mnt") || return 1
  if [ -z "$h_own" ] || [ ! -d "$norca_mnt" ]; then return 1; fi
  # shellcheck disable=SC2016 # the other shell expands them
  unshare -m sh -c '
    # A mount must never reach the node: these are not the mounts of the node, and none is shared with it.
    own=$(readlink "$3/self/ns/mnt") && [ -n "$own" ] && [ "$own" != "$2" ] || exit 1
    mount --make-rprivate / && mount --bind "${1%/*}/" "$4" || exit 1
    dir=$4/${1##*/}
    if [ ! -d "$dir" ] || [ -L "$dir" ]; then exit 1; fi
    list=$(ls -A "$dir" && echo .) || exit 1
    if [ "$5" = lock ]; then
      [ "$list" = . ] && chmod 0000 "$dir" && chattr +i "$dir"
      exit
    fi
    if [ "$list" != . ]; then
      list=$(printf %s "${list%.}" | tr -s "\n" " " | cut -c 1-200)
      if [ "$list" = " " ]; then list="a file without a readable name"; fi
      printf "%s\n" "full $list"
      exit 0
    fi
    # Not each file system knows the flag.
    flags=$(lsattr -d "$dir" 2>/dev/null)
    case "$(stat -c %a "$dir") ${flags%% *}" in "0 " | "0 "*i*) echo locked ;; *) echo open ;; esac
  ' sh "$1" "$h_own" "$norca_proc" "$norca_mnt" "$2" 2>/dev/null
}

# util_linux COMMAND says whether a command is the one of util-linux: that of
# busybox has the same name and does not know all options.
util_linux() { command -v "$1" >/dev/null 2>&1 && "$1" --version 2>&1 | grep -q util-linux; }
`
