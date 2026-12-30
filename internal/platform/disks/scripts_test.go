// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// fakeNode is a directory with a disk /dev/sdb of a node: a file for the disk,
// the files of /sys and /proc that the scripts read, and stubs of the tools that
// need a real disk. The stubs write what they were called with to calls.
type fakeNode struct {
	t     *testing.T
	shell []string
	dir   string // as this machine names it
	posix string // as the shell names it
	bin   string
}

// stubs of the tools. $dir is the directory of the node. A file NAME.out and a
// file NAME.rc there replace the answer of a tool.
var stubs = map[string]string{
	"blkid": `case "$1" in --version) echo "blkid from util-linux 2.40"; exit 0 ;; esac
printf '%s\n' "blkid $*" >>$dir/calls
for last in "$@"; do :; done
if [ -e "$dir/fs.${last##*/}" ]; then cat "$dir/fs.${last##*/}"; exit 0; fi
case "$last" in */sdb) ;; *) exit 2 ;; esac
if [ "$3" = value ]; then cat $dir/fs 2>/dev/null; exit 0; fi
if [ -e $dir/blkid.out ]; then cat $dir/blkid.out; exit "$(cat $dir/blkid.rc)"; fi
if [ -e $dir/fs ]; then printf 'DEVNAME=x\nUUID=%s\nTYPE=xfs\n' "$(cat $dir/fs)"; exit 0; fi
exit 2`,
	"wipefs": `case "$1" in --version) echo "wipefs from util-linux 2.40"; exit 0 ;; esac
printf '%s\n' "wipefs $*" >>$dir/calls
if [ -e $dir/wipefs.out ]; then cat $dir/wipefs.out; exit "$(cat $dir/wipefs.rc)"; fi`,
	"blockdev": `case "$1" in --version) echo "blockdev from util-linux 2.40"; exit 0 ;; esac
if [ -e $dir/blockdev.rc ]; then exit 1; fi`,
	"lsblk": `case "$1" in --version) echo "lsblk from util-linux 2.40"; exit 0 ;; esac
if [ "$4" = KNAME,UUID ]; then # as udev knows them
  if [ -e $dir/lsblk.rc ]; then exit 1; fi
  for file in $dir/fs $dir/fs.*; do
    case "$file" in *'*') continue ;; */fs) name=sdb ;; *) name=${file##*/fs.} ;; esac
    if [ -d "$dir/sys/class/block/$name" ]; then echo "$name $(cat "$dir/udev.$name" 2>/dev/null || cat "$file")"; fi
  done
  echo "sdz "
  exit 0
fi
echo 'NAME="sdb" SIZE="4194304" MODEL="Big\x20Disk" SERIAL="S1" WWN="0x5000c500a1b2c3d4"'`,
	"flock": `printf '%s\n' "flock $*" >>$dir/calls
if [ -e $dir/flock.rc ]; then exit 1; fi
if [ -e $dir/on-lock ]; then . $dir/on-lock; fi`,
	// A format goes on when the connection is lost. Only the lock that it has then keeps the
	// next apply away from the disk.
	"mkfs.xfs": `printf '%s\n' "mkfs.xfs $*" >>$dir/calls
if (: <&9) 2>/dev/null; then echo >$dir/mkfs.locked; fi
if [ -e $dir/mkfs.rc ]; then echo "mkfs.xfs: no space"; exit 1; fi
if [ -e $dir/mkfs.uuid ]; then cp $dir/mkfs.uuid $dir/fs; exit 0; fi
for a in "$@"; do case "$a" in uuid=*) echo "${a#uuid=}" >$dir/fs ;; esac; done`,
	"mkfs.ext4": `printf '%s\n' "mkfs.ext4 $*" >>$dir/calls
if (: <&9) 2>/dev/null; then echo >$dir/mkfs.locked; fi
echo "$3" >$dir/fs`,
	"mount": `printf '%s\n' "mount $*" >>$dir/calls
case "$1" in
--make-rprivate) if [ -e $dir/shared ]; then exit 1; fi; exit 0 ;;
--bind) # what is below the mounts of a directory is in the directory under
  rmdir "$3"; MSYS=winsymlinks:sys exec ln -s "$dir/under" "$3" ;;
esac
if [ -e $dir/mount.rc ]; then echo "mount: bad superblock"; exit 32; fi
echo "31 1 $(cat $dir/mount.number 2>/dev/null || echo 8:16) / $1 rw - xfs /dev/sdb rw" >>$dir/proc/self/mountinfo
if [ -e $dir/mount.twice ]; then echo "mount: already mounted"; exit 32; fi`,
	"umount": `printf '%s\n' "umount $*" >>$dir/calls
if [ -e $dir/umount.rc ]; then echo "umount: target is busy"; exit 32; fi
if [ "$1" = -l ]; then shift; fi
if [ "$1" = "$(cat $dir/umount.fails 2>/dev/null)" ]; then exit 32; fi
awk -v d="$1" '{ line[NR] = $0 } $5 == d { last = NR } END { for (i = 1; i <= NR; i++) if (i != last) print line[i] }' $dir/proc/self/mountinfo >$dir/mounts.new
cat $dir/mounts.new >$dir/proc/self/mountinfo`,
	"chattr": `printf '%s\n' "chattr $*" >>$dir/calls; if [ -e $dir/chattr.rc ]; then exit 1; fi`,
	"chmod":  `printf '%s\n' "chmod $*" >>$dir/calls`,
	// The mounts of a new namespace end with it.
	"unshare": `if [ -e $dir/unshare.rc ]; then exit 1; fi
shift
if [ ! -e $dir/unshare.same ]; then echo "mnt:[2]" >$dir/ns; fi
"$@"
rc=$?
echo "mnt:[1]" >$dir/ns
if [ -L $dir/mnt ]; then rm $dir/mnt; mkdir $dir/mnt; fi
exit $rc`,
	"readlink": `case "$1" in */ns/mnt) cat $dir/ns; exit ;; esac
for tool in /usr/bin/readlink /bin/readlink; do if [ -x $tool ]; then exec $tool "$@"; fi; done`,
	"stat": `if [ "$1" = -f ]; then cat $dir/fstype 2>/dev/null || echo ef53; exit; fi
if [ "$3" = "%F|%t:%T|%n" ]; then # the open files of programs
  # What the script opened for its lock is open in this one too, if nothing closed it.
  if (: <&9) 2>/dev/null; then echo "block special file|8:10|$dir/proc/$$/fd/9"; fi
  rc=0
  shift 3
  for file in "$@"; do
    if number=$(cat "${file%/*}/../rdev" 2>/dev/null); then echo "$number|$file"; else rc=1; fi
    if [ -e "${file%/*}/../once" ]; then rm "${file%/*}/../rdev"; fi
  done
  exit $rc
fi
if [ "$1" = -c ]; then cat $dir/mode; exit; fi
for tool in /usr/bin/stat /bin/stat; do if [ -x $tool ]; then exec $tool "$@"; fi; done`,
	// With the file subvolumes, each directory with @sub in its name is one of btrfs. It has a
	// device number of its own, so find does not go into it. With the file stuck, what has
	// immutable in its name stays, and with the file place, the directory itself. find.rc is
	// how find ends then: the one of busybox can end with 0.
	"find": `real=/usr/bin/find
if [ ! -x $real ]; then real=/bin/find; fi
start=$1
# Whatever a script does wrong, nothing outside of the directory of the test is deleted.
case "$start" in /*) from=$start ;; *) from=$(pwd -P)/$start ;; esac
case "$from" in
*/../* | */..) from= ;;
"$dir"/?*) ;;
*) from= ;;
esac
if [ -z "$from" ]; then printf '%s\n' "find starts at $start" >>$dir/outside; exit 1; fi
if [ ! -e $dir/subvolumes ] && [ ! -e $dir/stuck ]; then exec $real "$@"; fi
case " $* " in
*" -inum 256 "*)
  exec $real "$start" -mindepth 1 -type d -name '*@sub*' -prune
  ;;
esac
last= keep=
for a in "$@"; do
  if [ "$last" = -path ]; then keep=$a; fi
  last=$a
done
if [ -d "$start" ] && [ ! -L "$start" ]; then
  (cd "$start" && $real . -mindepth 1 -depth ! -path '*@sub*' ! -path '*immutable*' ! -path "./${keep##*/}" -delete)
fi
if [ -z "$keep" ] && [ ! -e $dir/place ]; then $real "$start" -maxdepth 0 -delete; fi
if [ -e "$start" ]; then echo "find: $start: Directory not empty" >&2; exit "$(cat $dir/find.rc)"; fi`,
	"lsattr":     `if [ -e $dir/flags ]; then cat $dir/flags; else exit 1; fi`,
	"systemctl":  `printf '%s\n' "systemctl $*" >>$dir/calls`,
	"udevadm":    `exit 0`,
	"restorecon": `printf '%s\n' "restorecon $*" >>$dir/calls`,
	"sleep":      `exit 0`,
	// The one of busybox leaves a process for a second, with all files that are open.
	"timeout": `if (: <&8) 2>/dev/null || (: <&9) 2>/dev/null; then printf '%s\n' "$*" >>$dir/keeps-the-lock; fi
shift
if [ -e $dir/timeout.rc ] && [ "$1" = "$(cat $dir/timeout.rc)" ]; then cat $dir/timeout.part 2>/dev/null; exit 124; fi
exec "$@"`,
}

const rootMount = "20 1 8:1 / / rw - ext4 /dev/sda1 rw\n"

func newFakeNode(t *testing.T, shell []string) *fakeNode {
	t.Helper()
	n := &fakeNode{t: t, shell: shell, dir: t.TempDir()}
	out, err := shelltest.Run(t, shell, "", "cd '"+shelltest.Path(n.dir)+"' && pwd -P")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	n.posix = strings.TrimSpace(out)
	bodies := map[string]string{}
	for name, body := range stubs {
		bodies[name] = "dir='" + n.posix + "'\n" + body
	}
	n.bin = shelltest.Commands(t, bodies)

	n.write("dev/sdb", strings.Repeat("\x00", 4<<20))
	for _, top := range []string{"sys/class/block/", "sys/block/"} {
		n.write(top+"sdb/dev", "8:16\n")
		n.write(top+"sdb/ro", "0\n")
		n.write(top+"sdb/size", "8192\n")
		n.write(top+"sdb/device/wwid", "naa.5000c500a1b2c3d4\n")
		n.mkdir(top + "sdb/holders")
	}
	n.write("sys/class/block/sda1/dev", "8:1\n")
	n.write("fs.sda1", "of-the-system")
	n.write("proc/self/mountinfo", rootMount)
	n.write("proc/1/mountinfo", "20 1 8:1 / / rw - ext4 /dev/sda1 rw\n")
	n.open(1, "character special file|1:3", "dev/null")
	n.write("proc/swaps", "Filename\tType\tSize\tUsed\tPriority\n")
	n.mkdir("srv")
	n.mkdir("mnt")
	n.write("ns", "mnt:[1]\n")
	n.mkdir("by-id")
	n.link("dev/sdb", "by-id/disk")
	return n
}

func (n *fakeNode) write(name, text string) {
	n.t.Helper()
	n.mkdir(filepath.Dir(name))
	if err := os.WriteFile(filepath.Join(n.dir, name), []byte(text), 0o600); err != nil {
		n.t.Fatal(err)
	}
}

// changesDirs says whether a tool changed the mode or the flag of a directory.
func changesDirs(calls string) bool {
	return strings.Contains(calls, "chmod ") || strings.Contains(calls, "chattr ")
}

func (n *fakeNode) has(name string) bool {
	_, err := os.Lstat(filepath.Join(n.dir, name))
	return err == nil
}

// stub replaces a tool.
func (n *fakeNode) stub(name, body string) {
	n.t.Helper()
	bodies := map[string]string{}
	for tool, text := range stubs {
		bodies[tool] = "dir='" + n.posix + "'\n" + text
	}
	bodies[name] = body
	n.bin = shelltest.Commands(n.t, bodies)
}

// open gives a program an open file. rdev is its kind and number, as stat prints them.
func (n *fakeNode) open(pid int, rdev, name string) {
	n.t.Helper()
	dir := fmt.Sprintf("proc/%d/", pid)
	n.mkdir(dir + "fd")
	n.write(dir+"comm", "a program\n")
	n.write(dir+"rdev", rdev+"\n")
	n.link(name, dir+"fd/7")
}

func (n *fakeNode) mkdir(name string) {
	n.t.Helper()
	if err := os.MkdirAll(filepath.Join(n.dir, name), 0o750); err != nil {
		n.t.Fatal(err)
	}
}

// link makes a link with the shell, because Windows gives no right for it to a
// program.
func (n *fakeNode) link(to, name string) {
	n.t.Helper()
	n.sh("rm -f '" + n.posix + "/" + name + "'; MSYS=winsymlinks:sys ln -s '" + n.posix + "/" + to + "' '" + n.posix + "/" + name + "'")
}

func (n *fakeNode) read(name string) string {
	n.t.Helper()
	data, err := os.ReadFile(filepath.Join(n.dir, name))
	if err != nil && !os.IsNotExist(err) {
		n.t.Fatal(err)
	}
	return string(data)
}

// run runs a script of the package. A file is the disk, so the question for a
// block device is another one here.
func (n *fakeNode) run(script string) (string, error) {
	n.t.Helper()
	const real = `is_block() { [ -b "$1" ]; }`
	return shelltest.Run(n.t, n.shell, n.bin, strings.ReplaceAll(script, real, `is_block() { [ -f "$1" ]; }`))
}

func (n *fakeNode) sh(script string) {
	n.t.Helper()
	if out, err := shelltest.Run(n.t, n.shell, "", script); err != nil {
		n.t.Fatalf("%v: %s", err, out)
	}
}

func (n *fakeNode) roots() roots {
	return roots{sys: n.posix + "/sys", proc: n.posix + "/proc", mnt: n.posix + "/mnt"}
}

func (n *fakeNode) entry() *Entry {
	return &Entry{Name: "vms", Device: n.posix + "/by-id/disk", UUID: uuidA, Filesystem: "xfs", Mount: n.posix + "/srv/vms"}
}

func (n *fakeNode) probe() *Facts {
	n.t.Helper()
	e := n.entry()
	reqs := []Request{{Name: e.Name, Device: e.Device, Mount: e.Mount, Empty: true, UUID: uuidA}}
	out, err := n.run(probeCommand(n.roots(), n.posix+"/fstab", reqs))
	if err != nil {
		n.t.Fatalf("%v\n%s", err, out)
	}
	f, err := Parse(out, reqs)
	if err != nil {
		n.t.Fatalf("%v\n%s", err, out)
	}
	return f
}

// format runs the format with a record that has the UUID.
func (n *fakeNode) format(e *Entry) (string, error) {
	n.t.Helper()
	n.write("record", `{"entries": [{"uuid": "`+uuidA+`"}]}`)
	return n.run(formatCommand(n.roots(), n.posix+"/record", e))
}

func TestProbe(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.write("fstab", "")
		// The kernel shows a single path of a disk beside the disk, and says so.
		n.write("sys/block/nvme0c0n1/hidden", "1\n")
		n.write("sys/block/nvme0c0n1/wwid", "eui.01\n")
		f := n.probe()
		e := f.Entries["vms"]
		if len(f.Missing) > 0 {
			t.Errorf("missing: %v", f.Missing)
		}
		if f.FstabMode == 0 {
			t.Error("the mode of fstab is not read")
		}
		if len(f.Disks) != 1 || !slices.Equal(f.Disks[0].WWNs, []string{"5000c500a1b2c3d4"}) || !slices.Equal(f.Disks[0].Serials, []string{"s1"}) ||
			f.Disks[0].Size != 4<<20 {
			t.Errorf("the disks: %+v", f.Disks)
		}
		if e.Device != n.posix+"/dev/sdb" || e.Number != "8:16" || !slices.Equal(e.Below, []string{"sdb"}) || e.Model != "Big Disk" ||
			e.Serial != "S1" || e.Size != 4<<20 || e.Dir != "absent" || e.At != nil || len(e.MountedAt) > 0 || e.MountsUnknown || len(e.Tags) > 0 {
			t.Errorf("the entry: %+v", e)
		}
		c := vmsEntry()
		c.Device, c.Mount = n.entry().Device, n.entry().Mount
		c.Filesystem = "ext4" // the disk of the test is too small for xfs
		if d := Decide(c, Known{}, f); d.Action != Format {
			t.Errorf("an empty disk: %+v", d)
		}

		n.write("flock.rc", "1")
		if d := Decide(c, Known{}, n.probe()); d.Err == nil || !strings.Contains(d.Err.Error(), "Perhaps the format of an earlier apply still runs") {
			t.Errorf("a disk with a lock: %+v", d)
		}
		n.sh("rm '" + n.posix + "/flock.rc'")

		// A logical volume is on the disks of its physical volumes, also over
		// a partition and over another volume.
		n.write("sys/class/block/sdb/dm/uuid", "LVM-abc")
		n.mkdir("sys/class/block/sdb/slaves/dm-7")
		n.mkdir("sys/class/block/dm-7/slaves/sdc")
		n.mkdir("sys/class/block/dm-7/slaves/sdd")
		n.mkdir("sys/class/block/sdc")
		n.mkdir("sys/class/block/sdd")
		n.poke(0)
		e = n.probe().Entries["vms"]
		if !slices.Equal(e.Below, []string{"dm-7", "sdc", "sdd"}) || e.Checks["kind"].State != "ok" || e.Checks["first"].State != "found" {
			t.Errorf("a logical volume: %+v", e)
		}
	})
}

// Each thing that can be on a disk, and each tool that fails, stops the check
// before the format. The probe does the same check (TestProbe).
func TestNotEmpty(t *testing.T) {
	const gib = "4194304"
	for name, tc := range map[string]struct {
		check  string // the check that has to see it
		change func(n *fakeNode)
	}{
		"a partition":          {"kind", func(n *fakeNode) { n.write("sys/class/block/sdb/partition", "1") }},
		"a RAID":               {"kind", func(n *fakeNode) { n.mkdir("sys/class/block/sdb/md") }},
		"read only":            {"kind", func(n *fakeNode) { n.write("sys/class/block/sdb/ro", "1") }},
		"a mapping":            {"kind", func(n *fakeNode) { n.write("sys/class/block/sdb/dm/uuid", "CRYPT-LUKS2-x") }},
		"no uuid of a mapping": {"kind", func(n *fakeNode) { n.mkdir("sys/class/block/sdb/dm") }},
		"a hidden volume":      {"kind", func(n *fakeNode) { n.write("sys/class/block/sdb/dm/uuid", "LVM-abc-tdata") }},
		"no ro":                {"kind", func(n *fakeNode) { n.write("sys/class/block/sdb/ro", "") }},
		"no size":              {"size", func(n *fakeNode) { n.write("sys/class/block/sdb/size", "") }},
		"a strange size":       {"size", func(n *fakeNode) { n.write("sys/class/block/sdb/size", "12x") }},
		"a small disk":         {"size", func(n *fakeNode) { n.write("sys/class/block/sdb/size", "4095") }},
		"partitions":           {"partitions", func(n *fakeNode) { n.write("sys/class/block/sdb/sdb1/partition", "1") }},
		"a holder":             {"holders", func(n *fakeNode) { n.mkdir("sys/class/block/sdb/holders/dm-0") }},
		"no holders":           {"holders", func(n *fakeNode) { n.sh("rmdir '" + n.posix + "/sys/class/block/sdb/holders'") }},
		"mounted in a container": {"mounts", func(n *fakeNode) {
			n.write("proc/1/mountinfo", "20 1 8:1 / / rw - ext4 /dev/sda1 rw\n40 1 8:16 / /data rw - xfs /dev/sdb rw\n")
		}},
		"no mounts": {"mounts", func(n *fakeNode) {
			n.write("proc/1/mountinfo", "")
			n.write("proc/self/mountinfo", "")
		}},
		"swap":                      {"swap", func(n *fakeNode) { n.write("proc/swaps", "Filename Type\n"+n.posix+"/by-id/disk partition 1 0 -2\n") }},
		"a virtual machine has it":  {"programs", func(n *fakeNode) { n.open(77, "block special file|8:10", "dev/sdb") }},
		"it has another name there": {"programs", func(n *fakeNode) { n.open(77, "block special file|8:10", "rootfs") }},
		"no open files":             {"programs", func(n *fakeNode) { n.sh("rm -r '" + n.posix + "/proc/1/fd'") }},
		"stat hangs":                {"programs", func(n *fakeNode) { n.write("timeout.rc", "stat"); n.write("timeout.part", "regular file|0:0|x\n") }},
		"no swaps":                  {"swap", func(n *fakeNode) { n.write("proc/swaps", "") }},
		"a signature":               {"blkid", func(n *fakeNode) { n.write("fs", uuidB) }},
		"two signatures":            {"blkid", func(n *fakeNode) { n.write("blkid.out", ""); n.write("blkid.rc", "8") }},
		"blkid says 0":              {"blkid", func(n *fakeNode) { n.write("blkid.out", ""); n.write("blkid.rc", "0") }},
		"blkid warns":               {"blkid", func(n *fakeNode) { n.write("blkid.out", "error: cannot open\n"); n.write("blkid.rc", "2") }},
		"blkid hangs":               {"blkid", func(n *fakeNode) { n.write("timeout.rc", "blkid") }},
		"wipefs finds":              {"wipefs", func(n *fakeNode) { n.write("wipefs.out", "sdb 0x1fe dos\n"); n.write("wipefs.rc", "0") }},
		"wipefs fails":              {"wipefs", func(n *fakeNode) { n.write("wipefs.out", ""); n.write("wipefs.rc", "1") }},
		"wipefs hangs":              {"wipefs", func(n *fakeNode) { n.write("timeout.rc", "wipefs") }},
		"no flush":                  {"first", func(n *fakeNode) { n.write("blockdev.rc", "1") }},
		"dd hangs":                  {"last", func(n *fakeNode) { n.write("timeout.rc", "dd") }},
		"the first MiB":             {"first", func(n *fakeNode) { n.poke(1<<20 - 1) }},
		"the last MiB":              {"last", func(n *fakeNode) { n.poke(3 << 20) }},
		"the last byte":             {"last", func(n *fakeNode) { n.poke(4<<20 - 1) }},
		"a shorter disk":            {"last", func(n *fakeNode) { n.write("sys/class/block/sdb/size", "8193") }},
		"a far too short":           {"last", func(n *fakeNode) { n.write("sys/class/block/sdb/size", gib) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				if runtime.GOOS == "windows" && strings.Contains(filepath.Base(shell[0]), "bash") {
					t.Skip("one shell is enough here: the tests are slow, and no node has it")
				}
				t.Parallel()
				n := newFakeNode(t, shell)
				tc.change(n)
				out, err := n.format(n.entry())
				if err == nil || !strings.Contains(out, "is not empty now") ||
					!strings.Contains(out, "check "+tc.check+" found") && !strings.Contains(out, "check "+tc.check+" failed") {
					t.Errorf("the check %s does not stop the format: %v\n%s", tc.check, err, out)
				}
				if calls := n.read("calls"); strings.Contains(calls, "mkfs") {
					t.Errorf("mkfs was called:\n%s", calls)
				}
			})
		})
	}
}

// poke writes a byte that is not zero to the disk.
func (n *fakeNode) poke(at int64) {
	n.t.Helper()
	f, err := os.OpenFile(filepath.Join(n.dir, "dev/sdb"), os.O_WRONLY, 0)
	if err != nil {
		n.t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0x10}, at); err != nil {
		n.t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		n.t.Fatal(err)
	}
}

func TestFormatCommand(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.open(77, "block special file|8:20", "dev/sdc")     // another disk
		n.open(78, "character special file|8:10", "dev/sdb") // no disk at all
		n.open(79, "block special file|8:10", "dev/sdb")     // udev, which only looks at it
		n.write("proc/79/once", "")
		out, err := n.format(n.entry())
		if err != nil || !strings.Contains(out, "log "+n.entry().Device+" formatted as xfs (UUID "+uuidA+")") {
			t.Fatalf("%v\n%s", err, out)
		}
		if !n.has("mkfs.locked") {
			t.Error("mkfs.xfs does not have the lock")
		}
		if n.has("keeps-the-lock") {
			t.Errorf("these have the lock after the script:\n%s", n.read("keeps-the-lock"))
		}
		calls := strings.Split(strings.TrimSpace(n.read("calls")), "\n")
		disk := n.posix + "/dev/sdb"
		if want := []string{"flock -n -x 9", "blkid -p -o export " + disk, "wipefs -n " + disk, "mkfs.xfs -q -m uuid=" + uuidA + " " + disk,
			"blkid -p -o value -s UUID " + disk}; !slices.Equal(calls, want) {
			t.Errorf("the calls:\n%s", strings.Join(calls, "\n"))
		}

		n = newFakeNode(t, shell)
		e := n.entry()
		e.Filesystem = "ext4"
		if out, err := n.format(e); err != nil || !strings.Contains(n.read("calls"), "mkfs.ext4 -q -U "+uuidA+" "+n.posix+"/dev/sdb\n") || !n.has("mkfs.locked") {
			t.Errorf("ext4: %v\n%s\n%s", err, out, n.read("calls"))
		}
	})
}

// The script has the disk open for its lock, and this does not count.
func TestFormatCommand_HasTheDiskOpen(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		e := n.entry()
		n.write("state/storage", (&Record{Entries: []Entry{*e}}).Text())
		n.write("on-lock", `mkdir -p $dir/proc/$PPID/fd; echo "block special file|8:10" >$dir/proc/$PPID/rdev; echo >$dir/proc/$PPID/fd/9; echo >$dir/opened`)
		if out, err := n.run(formatCommand(n.roots(), n.posix+"/state/storage", e)); err != nil || !n.has("opened") {
			t.Errorf("%v\n%s", err, out)
		}
	})
}

func TestFormatCommand_Refuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(n *fakeNode)
		want   string
		mkfs   bool // it is called
	}{
		"another program has the lock": {func(n *fakeNode) { n.write("flock.rc", "1") }, "holds the lock", false},
		"the disk is gone":             {func(n *fakeNode) { n.sh("rm '" + n.posix + "/by-id/disk'") }, "not there any more", false},
		"no link": {func(n *fakeNode) {
			n.sh("rm '" + n.posix + "/by-id/disk'; cp '" + n.posix + "/dev/sdb' '" + n.posix + "/by-id/disk'")
		}, "not there any more", false},
		"another disk while it waits": {func(n *fakeNode) {
			n.write("dev/sdc", "")
			n.write("on-lock", "rm $dir/by-id/disk; MSYS=winsymlinks:sys ln -s $dir/dev/sdc $dir/by-id/disk")
		}, "leads to another disk now", false},
		"data while it waits": {func(n *fakeNode) { n.write("on-lock", "echo "+uuidB+" >$dir/fs") }, "is not empty now", false},
		"mkfs fails":          {func(n *fakeNode) { n.write("mkfs.rc", "1") }, "mkfs.xfs: no space", true},
		"another UUID":        {func(n *fakeNode) { n.write("mkfs.uuid", uuidB) }, "after the format", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				tc.change(n)
				out, err := n.format(n.entry())
				if err == nil || !strings.Contains(out, "error ") || !strings.Contains(out, tc.want) {
					t.Errorf("%v\n%s", err, out)
				}
				// It waits half a minute for the lock, and not forever.
				if tries := strings.Count(n.read("calls"), "flock "); name == "another program has the lock" && tries != 30 {
					t.Errorf("it tried %d times", tries)
				}
				if called := strings.Contains(n.read("calls"), "mkfs"); called != tc.mkfs {
					t.Errorf("mkfs was called: %t", called)
				}
			})
		})
	}

	// Without the record nobody could tell later whose file system it is.
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		for _, record := range []string{"", `{"entries": [{"uuid": "` + uuidB + `"}]}`} {
			n.write("record", record)
			out, err := n.run(formatCommand(n.roots(), n.posix+"/record", n.entry()))
			if err == nil || !strings.Contains(out, "does not have the UUID") || strings.Contains(n.read("calls"), "mkfs") {
				t.Errorf("the record %q: %v\n%s", record, err, out)
			}
		}
	})
}

func TestRecordCommand(t *testing.T) {
	before, after := &Record{Entries: []Entry{record(uuidA, false)}}, &Record{Entries: []Entry{record(uuidA, true)}}
	for name, tc := range map[string]struct {
		change func(n *fakeNode)
		old    string
		want   string // of the error
	}{
		"no record yet": {},
		"a change":      {change: func(n *fakeNode) { n.write("state/storage", before.Text()) }, old: before.Text()},
		"another one wrote it": {change: func(n *fakeNode) { n.write("state/storage", before.Text()) },
			want: "another apply changed the record"},
		"another one wrote it while this one waits": {change: func(n *fakeNode) {
			n.write("theirs", before.Text())
			n.write("on-lock", "cp $dir/theirs $dir/state/storage")
		}, want: "another apply changed the record"},
		"the record is gone":           {old: before.Text(), want: "another apply changed the record"},
		"another program has the lock": {change: func(n *fakeNode) { n.write("flock.rc", "1") }, want: "another apply writes the record"},
		"it cannot be written":         {change: func(n *fakeNode) { n.mkdir("state/storage.new") }, want: "cannot be written"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				if tc.change != nil {
					tc.change(n)
				}
				had := n.read("state/storage")
				out, err := n.run(recordCommand(n.roots(), n.posix+"/state/storage", tc.old, after))
				if (err != nil) != (tc.want != "") || !strings.Contains(out, tc.want) {
					t.Errorf("%v\n%s", err, out)
				}
				want := after.Text()
				if tc.want != "" {
					want = had
				}
				if name == "another one wrote it while this one waits" {
					want = before.Text()
				}
				if got := n.read("state/storage"); got != want {
					t.Errorf("the record is\n%s", got)
				}
			})
		})
	}
}

// No command of the package forces a tool.
func TestNoForce(t *testing.T) {
	for _, fs := range []string{"xfs", "ext4"} {
		e := record(uuidA, false)
		e.Filesystem = fs
		for line := range strings.Lines(FormatCommand(&e)) {
			if strings.HasPrefix(line, "#") || !strings.Contains(line, "mkfs."+fs) {
				continue
			}
			for word := range strings.FieldsSeq(line) {
				if strings.HasPrefix(word, "-f") || strings.HasPrefix(word, "-F") || strings.HasPrefix(word, "--force") {
					t.Errorf("%s: %s", fs, line)
				}
			}
		}
	}
}

func TestMountCommand(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.write("fs", uuidA+"\n")
		n.mkdir("srv/old")
		out, err := n.run(mountCommand(n.roots(), n.entry(), n.posix+"/srv/old", true))
		if err != nil || !strings.Contains(out, "log "+n.entry().Device+" mounted at "+n.entry().Mount) || strings.Contains(out, "warn") {
			t.Fatalf("%v\n%s", err, out)
		}
		calls := n.read("calls")
		for _, want := range []string{"chmod 0000 " + n.entry().Mount + "\nchattr +i " + n.entry().Mount + "\n", "mount " + n.entry().Mount + "\n", "restorecon " + n.entry().Mount + " /etc/fstab\n"} {
			if !strings.Contains(calls, want) {
				t.Errorf("no %q in\n%s", want, calls)
			}
		}
		if _, err := os.Stat(filepath.Join(n.dir, "srv/old")); !os.IsNotExist(err) {
			t.Errorf("the old directory is still there: %v", err)
		}
		f := n.probe()
		if e := f.Entries["vms"]; e.At == nil || *e.At != (MountPoint{"8:16", "/", "xfs", "/dev/sdb"}) || !slices.Equal(e.MountedAt, []string{n.entry().Mount}) || e.Dir != "" {
			t.Errorf("the mount is not seen: %+v", e)
		}
	})
}

// The directory below a mount is looked at and locked in a namespace of its own. Without
// one nothing is mounted at all.
func TestBelowMount(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(n *fakeNode)
		state  string
		lock   bool // the lock works
		none   bool // no mount is made
	}{
		"open":                      {state: "open", lock: true},
		"only the mode":             {change: func(n *fakeNode) { n.write("mode", "0"); n.write("flags", "-------------e--- x\n") }, state: "open", lock: true},
		"only the flag":             {change: func(n *fakeNode) { n.write("mode", "755"); n.write("flags", "----i--------e--- x\n") }, state: "open", lock: true},
		"locked":                    {change: func(n *fakeNode) { n.write("mode", "0"); n.write("flags", "----i--------e--- x\n") }, state: "locked", lock: true},
		"locked, and no flags here": {change: func(n *fakeNode) { n.write("mode", "0") }, state: "locked", lock: true},
		"files below":               {change: func(n *fakeNode) { n.write("under/vms/a file", "") }, state: "full a file"},
		"a line break as a name": {change: func(n *fakeNode) {
			n.sh("d=$(printf '\\n.'); echo >'" + n.posix + "/under/vms/'\"${d%.}\"")
		}, state: "full a file without a readable name"},
		"no directory below": {change: func(n *fakeNode) { n.sh("rmdir '" + n.posix + "/under/vms'") }, state: "unknown"},
		"a link below": {change: func(n *fakeNode) {
			n.mkdir("elsewhere")
			n.sh("rmdir '" + n.posix + "/under/vms'")
			n.link("elsewhere", "under/vms")
		}, state: "unknown"},
		"no namespace":               {change: func(n *fakeNode) { n.write("unshare.rc", "1") }, state: "unknown", none: true},
		"the same namespace":         {change: func(n *fakeNode) { n.write("unshare.same", "1") }, state: "unknown", none: true},
		"mounts that are shared":     {change: func(n *fakeNode) { n.write("shared", "1") }, state: "unknown", none: true},
		"nobody names the namespace": {change: func(n *fakeNode) { n.write("ns", "") }, state: "unknown", none: true},
		"no place for the mount":     {change: func(n *fakeNode) { n.sh("rmdir '" + n.posix + "/mnt'") }, state: "unknown", none: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				n.write("fs", uuidA)
				n.write("mode", "755")
				n.mkdir("srv/vms")
				n.mkdir("under/vms")
				n.write("proc/self/mountinfo", rootMount+"31 1 8:16 / "+n.entry().Mount+" rw - xfs /dev/sdb rw\n")
				if tc.change != nil {
					tc.change(n)
				}
				e := n.probe().Entries["vms"]
				if got := strings.TrimSpace(e.Under + " " + e.UnderDetail); got != tc.state {
					t.Errorf("the probe says %q", got)
				}
				if calls := n.read("calls"); changesDirs(calls) || strings.Contains(calls, "--bind") == tc.none {
					t.Errorf("the calls of the probe:\n%s", calls)
				}
				n.write("calls", "")
				out, err := n.run(lockBelowCommand(n.roots(), n.entry().Mount))
				calls := n.read("calls")
				if err != nil || strings.Contains(out, "log the directory below") != tc.lock || strings.Contains(out, "warn ") == tc.lock {
					t.Errorf("%v\n%s", err, out)
				}
				if tc.lock && !strings.HasSuffix(calls, "chmod 0000 "+n.posix+"/mnt/vms\nchattr +i "+n.posix+"/mnt/vms\n") || !tc.lock && changesDirs(calls) {
					t.Errorf("the calls of the lock:\n%s", calls)
				}
			})
		})
	}
}

func TestLockCommand(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		dir := n.entry().Mount
		if out, err := n.run(lockCommand(n.roots(), dir)); err != nil || !strings.HasSuffix(n.read("calls"), "chmod 0000 "+dir+"\nchattr +i "+dir+"\n") {
			t.Errorf("%v\n%s\n%s", err, out, n.read("calls"))
		}
		n.write("proc/self/mountinfo", rootMount+"31 1 8:32 / "+dir+" rw - xfs /dev/sdc rw\n")
		n.write("calls", "")
		if out, err := n.run(lockCommand(n.roots(), dir)); err == nil || !strings.Contains(out, "something was mounted at") || n.read("calls") != "" {
			t.Errorf("a mount: %v\n%s", err, out)
		}
	})
}

func TestMountCommand_Refuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(n *fakeNode)
		want    string
		mounted bool // mount is called
	}{
		"another file system":   {func(n *fakeNode) { n.write("fs", uuidB) }, "has the UUID " + uuidB, false},
		"the directory is full": {func(n *fakeNode) { n.write("srv/vms/a file", "") }, "is not an empty directory: full a file", false},
		"a program has it":      {func(n *fakeNode) { n.open(77, "block special file|8:10", "dev/sdb") }, "is open in a program (77)", false},
		"no open files":         {func(n *fakeNode) { n.sh("rm -r '" + n.posix + "/proc/1/fd'") }, "the open files of the node cannot be read", false},
		"another one is there": {func(n *fakeNode) {
			n.write("proc/self/mountinfo", rootMount+"31 1 8:32 / "+n.entry().Mount+" rw - xfs /dev/sdc rw\n")
		}, "something else is mounted at", false},
		"mount fails":            {func(n *fakeNode) { n.write("mount.rc", "1") }, "mount: bad superblock", true},
		"another one is mounted": {func(n *fakeNode) { n.write("mount.number", "8:32") }, "something else", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				n.write("fs", uuidA)
				tc.change(n)
				out, err := n.run(mountCommand(n.roots(), n.entry(), "", false))
				if err == nil || !strings.Contains(out, tc.want) {
					t.Errorf("%v\n%s", err, out)
				}
				calls := n.read("calls")
				if called := strings.Contains(calls, "mount "+n.entry().Mount); called != tc.mounted {
					t.Errorf("mount was called: %t", called)
				}
				if name == "another one is mounted" && !strings.Contains(calls, "umount ") {
					t.Error("it stays mounted")
				}
			})
		})
	}

	// systemd can be faster, once udev names the disk by its UUID.
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.write("fs", uuidA)
		n.write("mount.twice", "1")
		if out, err := n.run(mountCommand(n.roots(), n.entry(), "", false)); err != nil || !strings.Contains(out, " mounted at ") {
			t.Errorf("mounted by systemd: %v\n%s", err, out)
		}
		// Now the directory is the root of the file system, and must not get the lock.
		n.write("calls", "")
		if out, err := n.run(mountCommand(n.roots(), n.entry(), "", false)); err != nil || !strings.Contains(out, " mounted at ") || changesDirs(n.read("calls")) {
			t.Errorf("mounted before the script: %v\n%s\n%s", err, out, n.read("calls"))
		}
	})

	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.write("fs", uuidA)
		n.write("chattr.rc", "1")
		out, err := n.run(mountCommand(n.roots(), n.entry(), "", false))
		if err != nil || !strings.Contains(out, "warn "+n.entry().Mount+" cannot get the immutable flag") {
			t.Errorf("without the flag: %v\n%s", err, out)
		}
	})
}

// Nobody can say that nothing is mounted, if the mounts cannot be read.
func TestMountPoint_Unreadable(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.mkdir("srv/vms")
		n.write("proc/self/mountinfo", "")
		if e := n.probe().Entries["vms"]; !e.MountsUnknown {
			t.Errorf("the probe says %+v", e)
		}
		n.write("calls", "")
		out, err := n.run(n.roots().vars() + functions + lockDir + "leave_dir '" + n.posix + "/srv/vms' && echo left")
		if err == nil || strings.Contains(out, "left") || n.read("calls") != "" || !n.has("srv/vms") {
			t.Errorf("%v %s\n%s", err, out, n.read("calls"))
		}
	})
}

// The probe and the mount see each file system with the UUID, but not the
// single paths of the disk itself.
func TestTwins(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.write("fs", uuidA)
		disk := func(name, uuid string) {
			n.write("sys/class/block/"+name+"/dev", "9:9\n")
			n.write("fs."+name, uuid)
		}
		disk("sdc", uuidB)
		disk("sdd", uuidA) // a path of sdb over dm-7
		disk("dm-7", uuidA)
		n.mkdir("sys/class/block/sdb/slaves/dm-7")
		n.mkdir("sys/class/block/dm-7/slaves/sdd")
		mount := func() (string, error) { return n.run(mountCommand(n.roots(), n.entry(), "", false)) }
		if out, err := mount(); err != nil || !strings.Contains(out, " mounted at ") {
			t.Fatalf("one disk: %v\n%s", err, out)
		}
		n.write("proc/self/mountinfo", rootMount)
		disk("sde1", uuidA)
		disk("sdf", uuidB)
		n.write("udev.sdf", uuidA) // it had this file system before
		disk("sdg", uuidA)
		n.write("sys/class/block/sdg/hidden", "1\n")
		n.write("calls", "")
		if out, err := mount(); err == nil || !strings.Contains(out, "and also on sde1: nothing was mounted") || strings.Contains(n.read("calls"), "mount ") {
			t.Errorf("two disks: %v\n%s", err, out)
		}
		n.write("calls", "")
		if got, want := n.probe().UUIDs, map[string]string{"sde1": uuidA}; !maps.Equal(got, want) {
			t.Errorf("the probe says %v", got)
		}
		// A device that does not answer must not hold up the node, so nobody reads the others.
		if calls := n.read("calls"); strings.Contains(calls, "/dev/sdc") || strings.Contains(calls, "/dev/sda1") {
			t.Errorf("the calls:\n%s", calls)
		}
		// Another disk has the UUID of the record, and that of the entry is empty.
		n.sh("rm '" + n.posix + "/fs'")
		if got, want := n.probe().UUIDs, map[string]string{"sde1": uuidA}; !maps.Equal(got, want) {
			t.Errorf("the probe says %v", got)
		}
		n.write("fs", uuidA)
		n.write("lsblk.rc", "1")
		if out, err := mount(); err == nil || !strings.Contains(out, "cannot be read: nothing was mounted") {
			t.Errorf("without an answer of lsblk: %v\n%s", err, out)
		}
		if f := n.probe(); !f.UUIDsUnknown || len(f.UUIDs) > 0 {
			t.Errorf("without an answer of lsblk: %+v", f)
		}
	})
}

func TestPlaces(t *testing.T) {
	const others = "31 1 0:40 / /tmp rw - tmpfs none rw\n32 1 8:48 / /boot rw - vfat /dev/x rw\n33 1 8:1 /x /bind rw - ext4 /dev/sda1 rw\n"
	for name, tc := range map[string]struct {
		mounts, want string
		fails        bool
	}{
		"not mounted":                {mounts: rootMount + others, want: "end\n"},
		"mounted twice":              {mounts: rootMount + others + "34 1 8:16 / /srv/a rw - xfs /dev/sdb rw\n35 1 8:16 /x /srv/b rw shared:1 - ext4 /dev/sdb rw\n", want: "at " + uuidA + " /srv/a\nat " + uuidA + " /srv/b\nend\n"},
		"a disk without an answer":   {mounts: rootMount + "34 1 8:64 / /srv/a rw - xfs /dev/x rw\n", want: "the UUID of the file system at /srv/a cannot be read\n", fails: true},
		"no mount at /":              {mounts: "34 1 8:32 / /srv/a rw - tmpfs none rw\n", fails: true},
		"nobody can read the mounts": {fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				n.write("fs", uuidA)
				n.write("fs.sda1", "") // the system disk can have several signatures
				n.write("proc/self/mountinfo", tc.mounts)
				out, err := n.run(placesCommand(n.roots(), []string{uuidA}))
				if (err != nil) != tc.fails || strings.ReplaceAll(out, "end of the mounts", "end") != tc.want {
					t.Errorf("%v\n%s", err, out)
				}
			})
		})
	}
}

func TestDirState(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.mkdir("srv/empty")
		n.write("srv/full/.hidden", "")
		n.write("srv/file", "")
		n.mkdir("srv/real/below")
		n.link("srv/real", "srv/link")
		n.sh("d=$(printf '\\n.'); mkdir '" + n.posix + "/srv/odd' && echo >'" + n.posix + "/srv/odd/'\"${d%.}\"")
		for dir, want := range map[string]string{
			"srv/a/b/c": "absent", "srv/empty": "empty", "srv/full": "full .hidden", "srv/odd": "full a file without a readable name", "srv/file": "file", "srv/file/below": "file",
			"srv/link": "link " + n.posix + "/srv/real", "srv/link/below": "link " + n.posix + "/srv/real/below", "srv/link/new": "link " + n.posix + "/srv/real",
		} {
			out, err := n.run(n.roots().vars() + functions + "dir_state '" + n.posix + "/" + dir + "'")
			if err != nil || strings.TrimSpace(out) != want {
				t.Errorf("%s: %v %q, want %q", dir, err, out, want)
			}
		}
	})
}

func TestRemoveFragment(t *testing.T) {
	if got := RemoveFragment(nil, "/data", []string{"/other"}); got != "" {
		t.Errorf("a node without file systems gets a script: %s", got)
	}
	const own = "UUID=1 / ext4 defaults 0 1\n"
	section := fstabBegin + "\nUUID=" + uuidA + " /srv/vms xfs defaults,nofail 0 0\n" + fstabEnd + "\n"
	for name, tc := range map[string]struct {
		change func(n *fakeNode)
		err    string
		gone   bool // the directory
	}{
		"no end line in fstab": {func(n *fakeNode) { n.write("fstab", own+fstabBegin+"\nUUID=1 /home xfs defaults 0 0\n") }, "the lines of the deployer cannot be removed", true},
		"mounted":              {func(*fakeNode) {}, "", true},
		"not mounted": {func(n *fakeNode) {
			n.write("proc/self/mountinfo", rootMount+"32 1 0:30 / "+n.entry().Mount+"/data/alloc/a/secrets rw - tmpfs tmpfs rw\n")
		}, "", true},
		"in use":         {func(n *fakeNode) { n.write("umount.rc", "1") }, "umount: target is busy", false},
		"something else": {func(n *fakeNode) { n.write("fs", uuidB) }, "is another file system than", false},
		"no UUID":        {func(n *fakeNode) { n.write("timeout.rc", "blkid") }, "is another file system than", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				n.mkdir("srv/vms")
				n.write("fs", uuidA)
				n.write("proc/self/mountinfo", rootMount+"31 1 8:16 / "+n.entry().Mount+" rw - xfs /dev/sdb rw\n"+
					"32 1 0:30 / "+n.entry().Mount+"/data/alloc/a/secrets rw - tmpfs tmpfs rw\n33 1 0:31 / /run rw - tmpfs tmpfs rw\n")
				n.write("fstab", own+section+"# more\n")
				tc.change(n)
				before := n.read("fstab")
				script := removeFragment(n.posix+"/fstab", []Entry{*n.entry()}, n.entry().Mount+"/data", []string{n.posix + "/log"}) + "echo goes on\n"
				out, err := n.run(uninstallScript(n.roots(), script))
				if (err != nil) != (tc.err != "") || !strings.Contains(out, tc.err) || strings.Contains(out, "goes on") != (tc.err == "") {
					t.Errorf("%v\n%s", err, out)
				}
				if _, err := os.Stat(filepath.Join(n.dir, "srv/vms")); os.IsNotExist(err) != tc.gone {
					t.Errorf("the directory: %v", err)
				}
				// A mount that a task left there would hold the file system.
				if calls := n.read("calls"); strings.Count(calls, "umount -l ") != 1 || !strings.HasPrefix(calls, "umount -l "+n.entry().Mount+"/data/alloc/a/secrets\n") {
					t.Errorf("the calls:\n%s", calls)
				}
				want := before
				if tc.err == "" {
					want = own + "# more\n"
				}
				if got := n.read("fstab"); got != want {
					t.Errorf("fstab:\n%s", got)
				}
			})
		})
	}
}

// The uninstall deletes nothing that can be on a disk of the storage block, wherever
// somebody mounted it, and nothing at all if nobody can say what is mounted.
func TestUninstall_KeepsTheData(t *testing.T) {
	const own = "UUID=1 / ext4 defaults 0 1\n"
	mounted := func(n *fakeNode, lines ...string) {
		text := rootMount
		for _, l := range lines {
			number, rest, _ := strings.Cut(l, " ")
			root, rest, _ := strings.Cut(rest, " ")
			dir, kind, _ := strings.Cut(rest, " ")
			text += "31 20 " + number + " " + root + " " + n.posix + dir + " rw shared:1 - " + kind + " /dev/x rw\n"
		}
		n.write("proc/self/mountinfo", text)
	}
	for name, tc := range map[string]struct {
		data   string // the directory of the agent, "" for that on the disk
		real   string // without links
		change func(n *fakeNode)
		err    string
		stays  bool // the data; else it is deleted
	}{
		"nothing is mounted": {},
		// Nobody can unmount it, and the block has no file system there.
		"the system disk has no UUID": {change: func(n *fakeNode) {
			mounted(n, "8:16 / /srv/vms xfs", "8:1 /x /lib ext4")
			n.write("fs.sda1", "")
		}, data: "/lib"},
		// A test has no real mount: what is deleted here is the directory below it.
		"on the disk":               {change: func(n *fakeNode) { mounted(n, "8:16 / /srv/vms xfs") }},
		"a second mount at data":    {change: func(n *fakeNode) { mounted(n, "8:16 / /srv/vms xfs", "8:16 /data /lib xfs") }, data: "/lib", err: "is still mounted at DIR/lib", stays: true},
		"a second mount above data": {change: func(n *fakeNode) { mounted(n, "8:16 / /srv/new xfs") }, data: "/srv/new/data", err: "is still mounted at DIR/srv/new", stays: true},
		"a second mount below data": {change: func(n *fakeNode) {
			mounted(n, "8:16 / /srv/vms xfs", "8:16 /x /lib/x xfs")
			n.write("umount.fails", n.posix+"/lib/x")
		}, data: "/lib", err: "is still mounted at DIR/lib/x", stays: true},
		"mounted by a link above": {change: func(n *fakeNode) {
			mounted(n, "8:16 / /srv/new xfs")
			n.mkdir("srv/new")
			n.link("srv/new", "way")
		}, data: "/way/data", real: "srv/new/data", err: "is still mounted at DIR/srv/new", stays: true},
		"a name with a space": {change: func(n *fakeNode) { mounted(n, `8:16 / /srv/a\040b xfs`) }, data: "/srv/a b/data", err: "is still mounted at", stays: true},
		"twice at one place":  {change: func(n *fakeNode) { mounted(n, "8:16 / /srv/vms xfs", "8:16 / /srv/vms xfs") }},
		"over one of the user": {change: func(n *fakeNode) {
			mounted(n, "8:32 / /srv/vms xfs", "8:16 / /srv/vms xfs")
			n.write("sys/class/block/sdc/dev", "8:32\n")
			n.write("fs.sdc", "other")
		}},
		"mounts that cannot be read": {change: func(n *fakeNode) {
			n.sh("rm '" + n.posix + "/proc/self/mountinfo'")
		}, err: "the mounts of the node cannot be read", stays: true},
		"no mount at /": {change: func(n *fakeNode) { n.write("proc/self/mountinfo", "31 1 8:16 / /x rw - xfs /dev/sdb rw\n") },
			err: "the mounts of the node cannot be read", stays: true},
		"awk fails": {change: func(n *fakeNode) {
			mounted(n, "8:16 / /srv/vms xfs")
			n.stub("awk", "exit 137")
		}, err: "the mounts of the node cannot be read", stays: true},
		"a disk that is gone": {change: func(n *fakeNode) { mounted(n, "8:48 / /lib xfs") }, data: "/lib", err: "the UUID of the file system at DIR/lib (device 8:48) cannot be read", stays: true},
		"ext4 at data":        {change: func(n *fakeNode) { mounted(n, "8:16 / /lib ext4") }, data: "/lib", err: "is still mounted at DIR/lib", stays: true},
		"another file system": {change: func(n *fakeNode) {
			mounted(n, "8:32 / /lib xfs", "0:44 / /lib/a tmpfs")
			n.write("sys/class/block/sdc/dev", "8:32\n")
			n.write("fs.sdc", "other")
		}, data: "/lib"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				n.write("fs", uuidA)
				n.write("fstab", own)
				data := tc.data
				if data == "" {
					data = "/srv/vms/data"
				}
				if tc.change != nil {
					tc.change(n)
				}
				n.sh("mkdir -p '" + n.posix + data + "'")
				n.write(cmp.Or(tc.real, data)+"/alloc/file", "")
				n.write("log/file", "")
				entries := []Entry{*n.entry()}
				deletes := []string{n.posix + data, n.posix + "/log"}
				script := removeFragment(n.posix+"/fstab", entries, deletes[0], deletes) + "echo goes on\n"
				for _, d := range deletes {
					script += DeleteLine(entries, d, "")
				}
				out, err := n.run(uninstallScript(n.roots(), script))
				if (err != nil) != (tc.err != "") || !strings.Contains(out, strings.ReplaceAll(tc.err, "DIR", n.posix)) || strings.Contains(out, "goes on") != (tc.err == "") {
					t.Errorf("%v\n%s", err, out)
				}
				for _, d := range []string{cmp.Or(tc.real, data) + "/alloc/file", "log/file"} {
					if there := n.has(d); there != tc.stays {
						t.Errorf("%s is there: %t\n%s", d, there, out)
					}
				}
				// Nothing is touched below a mount that nobody can see.
				if calls := n.read("calls"); strings.HasPrefix(tc.err, "the mounts") && changesDirs(calls) {
					t.Errorf("the calls:\n%s", calls)
				}
				if left := n.read("proc/self/mountinfo"); tc.err == "" && strings.Contains(left, " 8:16 ") {
					t.Errorf("mounted are\n%s", left)
				}
			})
		})
	}
}

// The last guard: a mount that came after the check, or that could not be
// unmounted, is not emptied, whatever file system it is.
func TestDeleteDir(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(n *fakeNode)
		uuids  bool
		err    string
	}{
		"nothing is mounted":  {},
		"with a storage disk": {uuids: true},
		"the storage disk came back": {uuids: true, err: "is still mounted at DIR/lib", change: func(n *fakeNode) {
			n.write("proc/self/mountinfo", rootMount+"31 20 8:16 / "+n.posix+"/lib rw - xfs /dev/sdb rw\n")
		}},
		"something of the user is in it": {err: "something is mounted in it: DIR/lib/home", change: func(n *fakeNode) {
			n.write("proc/self/mountinfo", rootMount+"31 20 8:1 /home "+n.posix+"/lib/home rw - ext4 /dev/sda1 rw\n")
		}},
		"the mounts cannot be read": {err: "the mounts of the node cannot be read", change: func(n *fakeNode) { n.write("proc/self/mountinfo", "") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				n.write("fs", uuidA)
				n.write("lib/home/file", "")
				n.write("lib/.keep", "")
				if tc.change != nil {
					tc.change(n)
				}
				var entries []Entry
				if tc.uuids {
					entries = []Entry{*n.entry()}
				}
				del := func(keep string) (string, bool) {
					out, _ := n.run(uninstallScript(n.roots(), DeleteLine(entries, n.posix+"/lib", keep)))
					return out, strings.Contains(out, strings.ReplaceAll(tc.err, "DIR", n.posix)) && (tc.err != "" || out == "")
				}
				if out, ok := del(n.posix + "/lib/.keep"); !ok || !n.has("lib/.keep") || n.has("lib/home/file") != (tc.err != "") {
					t.Errorf("with a file that stays: %s", out)
				}
				if out, ok := del(""); !ok || n.has("lib") != (tc.err != "") {
					t.Errorf("%s", out)
				}
			})
		})
	}
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		del := func(keep string) string {
			out, _ := n.run(uninstallScript(n.roots(), DeleteLine(nil, n.posix+"/lib", keep)))
			return out
		}
		// The directory of the deployer is a link: what is in it goes, and nothing mounted there.
		n.write("real/more/file", "")
		n.write("real/.keep", "")
		n.link("real", "lib")
		n.write("proc/self/mountinfo", rootMount+"31 20 8:16 / "+n.posix+"/real/more rw - xfs /dev/sdb rw\n")
		if out := del(n.posix + "/lib/.keep"); !strings.Contains(out, "something is mounted in it: "+n.posix+"/real/more") || !n.has("real/more/file") {
			t.Errorf("a mount behind the link: %s", out)
		}
		n.write("proc/self/mountinfo", rootMount)
		if out := del(n.posix + "/lib/.keep"); out != "" || n.has("real/more") || !n.has("real/.keep") || !n.has("lib") {
			t.Errorf("a link: %s", out)
		}
		// Any other directory that is a link: only the link goes, as with rm.
		if out := del(""); out != "" || n.has("lib") || !n.has("real/.keep") {
			t.Errorf("a link that goes: %s", out)
		}

	})
	if s := uninstallScript(nodeRoots, DeleteLine(nil, "/x", "")); strings.Contains(s, "rm -r") || len(regexp.MustCompile(`find "[^"]+" `).FindAllString(s, -1)) != strings.Count(s, " -xdev ") || strings.Count(s, " -delete") != 2 {
		t.Errorf("a deletion can leave the file system:\n%s", s)
	}
}

// What find leaves is an error with its reason, however find ends.
func TestDeleteDir_Leaves(t *testing.T) {
	const cause = "error DIR/lib is not deleted completely. "
	for name, tc := range map[string]struct {
		files, marks []string
		keep, btrfs  bool
		want         string // "" is no error
	}{
		"a subvolume":                {files: []string{"lib/a/@sub/x/file"}, marks: []string{"subvolumes"}, btrfs: true, want: cause + "A btrfs subvolume is in it, and the deployer does not delete subvolumes. Look for them (btrfs subvolume list -o DIR/lib)"},
		"a subvolume, with a keep":   {files: []string{"lib/a/@sub/x/file"}, marks: []string{"subvolumes"}, btrfs: true, keep: true, want: cause + "A btrfs subvolume is in it"},
		"another file system":        {files: []string{"lib/a/@sub/x/file"}, marks: []string{"subvolumes"}, want: cause + "Something in it cannot be deleted"},
		"immutable":                  {files: []string{"lib/a/immutable"}, marks: []string{"stuck"}, want: cause + "Something in it cannot be deleted"},
		"immutable on btrfs":         {files: []string{"lib/a/immutable"}, marks: []string{"stuck"}, btrfs: true, want: cause + "Something in it cannot be deleted"},
		"immutable, with a keep":     {files: []string{"lib/immutable"}, marks: []string{"stuck"}, keep: true, want: cause + "Something in it cannot be deleted"},
		"only the keep":              {marks: []string{"stuck"}, keep: true},
		"all of it":                  {marks: []string{"stuck"}},
		"only the place of a mount":  {marks: []string{"stuck", "place"}},
		"nobody can look what is in": {marks: []string{"stuck", "place", "ls.rc"}, want: cause + "Something in it cannot be deleted"},
	} {
		for _, rc := range []string{"0", "1"} {
			t.Run(name+", find ends with "+rc, func(t *testing.T) {
				t.Parallel()
				shelltest.Each(t, func(t *testing.T, shell []string) {
					t.Parallel()
					n := newFakeNode(t, shell)
					n.write("find.rc", rc)
					n.write("lib/a/file", "")
					for _, f := range append(tc.files, tc.marks...) {
						n.write(f, "")
					}
					if tc.btrfs {
						n.write("fstype", "9123683e\n")
					}
					if slices.Contains(tc.marks, "ls.rc") {
						n.stub("ls", "exit 1")
					}
					keep := ""
					if tc.keep {
						keep = n.posix + "/lib/.keep"
						n.write("lib/.keep", "")
					}
					out, err := n.run(uninstallScript(n.roots(), DeleteLine(nil, n.posix+"/lib", keep)+"true\n"))
					if err != nil || n.has("outside") || n.has("lib/a/file") || tc.keep && !n.has("lib/.keep") {
						t.Errorf("%v\n%s", err, out)
					}
					for _, f := range tc.files {
						if !n.has(f) {
							t.Errorf("%s is gone", f)
						}
					}
					if want := strings.ReplaceAll(tc.want, "DIR", n.posix); !strings.Contains(out, want) || strings.Count(out, "error ") != strings.Count(want, "error ") {
						t.Errorf("%s\nwant %s", out, want)
					}
				})
			})
		}
	}
}

// oddNames are names that a task can give to a file or a directory. The shell must not
// take them for several names, for options or for a pattern.
func oddNames() []string {
	names := []string{"a\nb", "end\n", " a  b ", "-rf", "*", "[a]", "$(x)`y`'\""}
	if runtime.GOOS != "windows" { // it takes this for a part of the path
		names = append(names, `a\b`, `\012`, `\`)
	}
	return names
}

// inMountinfo is a path as the kernel writes it into mountinfo.
func inMountinfo(path string) string {
	return strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace(path)
}

// makeFile makes a directory with a file. The shell does it, because Windows does not take each
// name from a program.
func (n *fakeNode) makeFile(dir string) {
	n.t.Helper()
	q := "'" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
	n.sh("mkdir -p " + q + " && echo x >" + q + "/file")
}

// The fake find is what keeps these tests away from the files of this computer.
func TestFakeFind_StaysInside(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.write("file", "")
		for _, start := range []string{"/", "'" + n.posix + "'", "'" + n.posix + "/..'", "'" + n.posix + "/srv/../../x'", ".", "''", "/no-such-directory"} {
			if out, err := n.run("cd /\nfind " + start + " -maxdepth 0"); err == nil || !n.has("outside") {
				t.Errorf("find started at %s: %s", start, out)
			}
			n.sh("rm -f '" + n.posix + "/outside'")
		}
		if out, err := n.run("find '" + n.posix + "/file' -maxdepth 0"); err != nil || !strings.Contains(out, "/file") {
			t.Errorf("%v %s", err, out)
		}
	})
}

// A task chooses the names in its directory, and root deletes them: nothing outside of the
// directory goes, whatever they are.
func TestDeleteDir_Names(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		t.Parallel()
		n := newFakeNode(t, shell)
		n.write("home@sub/file", "")
		n.write("file", "")
		n.stub("x", ": >'"+n.posix+"/ran'") // a name has it in $( )
		fill := func(end string) {
			for _, name := range oddNames() {
				n.makeFile(n.posix + "/lib/" + name + "/" + end + name)
			}
			// As lines, this is the directory beside.
			n.makeFile(n.posix + "/lib/a\n" + n.posix + "/home" + end)
		}
		del := func() string {
			out, err := n.run(uninstallScript(n.roots(), DeleteLine(nil, n.posix+"/lib", "")))
			if err != nil {
				t.Errorf("%v\n%s", err, out)
			}
			if !n.has("home@sub/file") || !n.has("file") || n.has("outside") {
				t.Errorf("something outside of the directory is gone, or was to go: %s", n.read("outside"))
			}
			if n.has("ran") {
				t.Error("the shell runs a name")
			}
			return out
		}
		fill("")
		if out := del(); out != "" || n.has("lib") {
			t.Errorf("the directory is there: %t\n%s", n.has("lib"), out)
		}
		// Subvolumes stay, and no name of a task is in the message.
		n.write("subvolumes", "")
		n.write("find.rc", "0")
		n.write("fstype", "9123683e\n")
		fill("@sub")
		out := del()
		_, said, found := strings.Cut(out, "error ")
		said, _, _ = strings.Cut(said, "\n")
		if !found || !n.has("lib") || !strings.Contains(said, "A btrfs subvolume is in it") || strings.Contains(said, "@sub") {
			t.Errorf("the directory is there: %t\n%s", n.has("lib"), out)
		}
	})
}

func TestPlaceAwk(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for _, name := range append(oddNames(), "/a/b", `a\b`, `\012`, `\\`, "a\tb", "&", "") {
			script := "export LC_ALL=C\nn_dir=" + connector.ShellQuote(name) + " awk '" + placeAwk + " END { printf \"%s.\", d }' </dev/null"
			if out, err := shelltest.Run(t, shell, "", script); err != nil || out != inMountinfo(name)+"." {
				t.Errorf("%q: %v %q", name, err, out)
			}
		}
	})
}

// The kernel escapes some characters of the place of a mount.
func TestMounts_Names(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		t.Parallel()
		n := newFakeNode(t, shell)
		n.write("fs", uuidA)
		mount := func(dir string) string {
			return "31 20 0:44 / " + inMountinfo(dir) + " rw - tmpfs none rw\n"
		}
		// What tasks left is unmounted by its real name, but not the place that stays.
		stays := n.posix + "/lib/end"
		mounts := rootMount + mount(stays)
		for _, name := range oddNames() {
			mounts += mount(n.posix + "/lib/" + name)
		}
		n.write("proc/self/mountinfo", mounts)
		if out, err := n.run(uninstallScript(n.roots(), "unmount_below '"+n.posix+"/lib' '"+stays+"'\n")); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
		calls := n.read("calls")
		for _, name := range oddNames() {
			if !strings.Contains("\n"+calls, "\numount -l "+n.posix+"/lib/"+name+"\n") {
				t.Errorf("%q is not unmounted:\n%s", name, calls)
			}
		}
		if strings.Count(calls, "umount ") != len(oddNames()) {
			t.Errorf("the calls:\n%s", calls)
		}

		// A mount in a directory with such a name is found.
		for _, name := range oddNames() {
			dir := n.posix + "/odd/" + name
			n.makeFile(dir + "/" + name)
			line := connector.ShellQuote(dir + "/" + name)
			n.write("proc/self/mountinfo", rootMount+mount(dir+"/"+name+"/x"))
			out, _ := n.run(uninstallScript(n.roots(), "delete_dir '' "+line+" ''\n"))
			if !strings.Contains(out, "something is mounted in it: ") {
				t.Errorf("%q: a mount in it is not seen: %s", name, out)
			}
		}
		n.write("proc/self/mountinfo", rootMount+mount(n.posix+"/x"))
		// This only reads: a test never deletes anything at /.
		if out, err := n.run(uninstallScript(n.roots(), "mounts_below /\n")); err != nil || !strings.Contains(out, "="+n.posix+"/x\n") {
			t.Errorf("the mounts in /: %v\n%s", err, out)
		}

		// The kernel writes a line break as \012. The answers have it like this too, or it makes a
		// line of its own. The echo of dash does.
		n.mkdir("srv/a")
		odd := n.posix + "/srv/a/x\nat " + uuidA + " /other"
		n.write("proc/self/mountinfo", rootMount+"31 20 8:16 / "+inMountinfo(odd)+" rw - xfs /dev/sdb rw\n")
		if out, err := n.run(placesCommand(n.roots(), []string{uuidA})); err != nil || !strings.Contains(out, "at "+uuidA+" "+inMountinfo(odd)+"\nend") {
			t.Errorf("a place with a line break: %v\n%s", err, out)
		}
		if out, err := n.run(uninstallScript(n.roots(), "storage_clear '"+uuidA+"' '"+n.posix+"/srv/a'\n")); err == nil || !strings.Contains(out, "is still mounted at "+inMountinfo(odd)+", so") {
			t.Errorf("a place with a line break: %v\n%s", err, out)
		}

		// A * in the place of a mount is no pattern.
		for _, name := range []string{"one", "two"} {
			n.makeFile(n.posix + "/8:16=xfs=" + n.posix + "/srv/a/" + name)
			n.makeFile(n.posix + "/8:16=" + n.posix + "/srv/a/" + name)
		}
		n.mkdir("srv/a")
		n.write("proc/self/mountinfo", rootMount+"31 20 8:16 / "+n.posix+"/srv/a/* rw - xfs /dev/sdb rw\n")
		if out, err := n.run("cd '" + n.posix + "'\n" + uninstallScript(n.roots(), "storage_clear '"+uuidA+"' '"+n.posix+"/srv/a'\n")); err == nil || !strings.Contains(out, "is still mounted at "+n.posix+"/srv/a/*,") {
			t.Errorf("%v\n%s", err, out)
		}
		if out, err := n.run("cd '" + n.posix + "'\n" + placesCommand(n.roots(), []string{uuidA})); err != nil || !strings.Contains(out, "at "+uuidA+" "+n.posix+"/srv/a/*\nend") {
			t.Errorf("%v\n%s", err, out)
		}
	})
}

// The upper one of two file systems is busy as long as the other one is mounted.
func TestRemoveFragment_DeepestFirst(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		upper, lower := *n.entry(), *n.entry()
		lower.Mount += "/data/more"
		n.write("fs", uuidA)
		n.write("proc/self/mountinfo", rootMount+"31 1 8:16 / "+upper.Mount+" rw - xfs /dev/sdb rw\n32 1 8:16 / "+lower.Mount+" rw - xfs /dev/sdb rw\n")
		script := removeFragment(n.posix+"/fstab", []Entry{upper, lower}, upper.Mount+"/data", nil)
		out, err := n.run(uninstallScript(n.roots(), script))
		calls := strings.Split(n.read("calls"), "\n")
		calls = slices.DeleteFunc(calls, func(c string) bool { return !strings.HasPrefix(c, "umount ") })
		if want := []string{"umount " + lower.Mount, "umount " + upper.Mount}; err != nil || !slices.Equal(calls, want) {
			t.Errorf("%v\n%s\n%s", err, out, strings.Join(calls, "\n"))
		}
	})
}

// An answer that is cut is no answer.
func TestParse_Cut(t *testing.T) {
	reqs := []Request{{Name: "vms"}}
	const full = "entry vms\ndevice /dev/sdb\ncheck kind ok\ndone vms\nend of the disks\n"
	if _, err := Parse(full, reqs); err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(full, "\n")
	for i := range len(lines) - 1 {
		if _, err := Parse(strings.Join(lines[:i], ""), reqs); err == nil {
			t.Errorf("cut after %d lines: no error", i)
		}
	}
	if _, err := Parse("entry vms\nend of the disks\n", reqs); err == nil {
		t.Error("an entry without an end: no error")
	}
	if _, err := Parse(full, []Request{{Name: "other"}}); err == nil {
		t.Error("an entry without an answer: no error")
	}
	f, err := Parse("entry vms\ncheck kind ok\ncheck kind ok\ndone vms\nend of the disks\n", reqs)
	if err != nil || f.Entries["vms"].Checks["kind"].State != checkFailed {
		t.Errorf("a check that answers twice: %v %+v", err, f)
	}
}

func TestPackages(t *testing.T) {
	got, err := Packages([]string{"mkfs.xfs", "xargs", "wipefs", "lsblk"})
	if err != nil || !slices.Equal(got, []string{"util-linux", "findutils", "xfsprogs"}) {
		t.Errorf("%v %v", got, err)
	}
	if _, err := Packages([]string{"awk"}); err == nil {
		t.Error("a command that no package brings: no error")
	}
}
