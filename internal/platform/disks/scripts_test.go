// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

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
echo "blkid $*" >>$dir/calls
if [ "$3" = value ]; then cat $dir/fs 2>/dev/null; exit 0; fi
if [ -e $dir/blkid.out ]; then cat $dir/blkid.out; exit "$(cat $dir/blkid.rc)"; fi
if [ -e $dir/fs ]; then printf 'DEVNAME=x\nUUID=%s\nTYPE=xfs\n' "$(cat $dir/fs)"; exit 0; fi
exit 2`,
	"wipefs": `case "$1" in --version) echo "wipefs from util-linux 2.40"; exit 0 ;; esac
echo "wipefs $*" >>$dir/calls
if [ -e $dir/wipefs.out ]; then cat $dir/wipefs.out; exit "$(cat $dir/wipefs.rc)"; fi`,
	"blockdev": `case "$1" in --version) echo "blockdev from util-linux 2.40"; exit 0 ;; esac
if [ -e $dir/blockdev.rc ]; then exit 1; fi`,
	"lsblk": `case "$1" in --version) echo "lsblk from util-linux 2.40"; exit 0 ;; esac
echo 'NAME="sdb" SIZE="4194304" MODEL="Big\x20Disk" SERIAL="S1" WWN="0x5000c500a1b2c3d4"'`,
	"flock": `echo "flock $*" >>$dir/calls
if [ -e $dir/flock.rc ]; then exit 1; fi
if [ -e $dir/on-lock ]; then . $dir/on-lock; fi`,
	"mkfs.xfs": `echo "mkfs.xfs $*" >>$dir/calls
if [ -e $dir/mkfs.rc ]; then echo "mkfs.xfs: no space"; exit 1; fi
if [ -e $dir/mkfs.uuid ]; then cp $dir/mkfs.uuid $dir/fs; exit 0; fi
for a in "$@"; do case "$a" in uuid=*) echo "${a#uuid=}" >$dir/fs ;; esac; done`,
	"mkfs.ext4": `echo "mkfs.ext4 $*" >>$dir/calls
echo "$3" >$dir/fs`,
	"mount": `echo "mount $*" >>$dir/calls
if [ -e $dir/mount.rc ]; then echo "mount: bad superblock"; exit 32; fi
echo "31 1 $(cat $dir/mount.number 2>/dev/null || echo 8:16) / $1 rw - xfs /dev/sdb rw" >>$dir/proc/self/mountinfo
if [ -e $dir/mount.twice ]; then echo "mount: already mounted"; exit 32; fi`,
	"umount": `echo "umount $*" >>$dir/calls
if [ -e $dir/umount.rc ]; then echo "umount: target is busy"; exit 32; fi
grep -v " / $1 " $dir/proc/self/mountinfo >$dir/mounts.new
cat $dir/mounts.new >$dir/proc/self/mountinfo`,
	"chattr":     `echo "chattr $*" >>$dir/calls; if [ -e $dir/chattr.rc ]; then exit 1; fi`,
	"chmod":      `echo "chmod $*" >>$dir/calls`,
	"systemctl":  `echo "systemctl $*" >>$dir/calls`,
	"udevadm":    `exit 0`,
	"restorecon": `echo "restorecon $*" >>$dir/calls`,
	"sleep":      `exit 0`,
	"timeout": `shift
if [ -e $dir/timeout.rc ] && [ "$1" = "$(cat $dir/timeout.rc)" ]; then exit 124; fi
exec "$@"`,
}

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
	n.write("proc/self/mountinfo", "20 1 8:1 / / rw - ext4 /dev/sda1 rw\n")
	n.write("proc/1/mountinfo", "20 1 8:1 / / rw - ext4 /dev/sda1 rw\n")
	n.write("proc/swaps", "Filename\tType\tSize\tUsed\tPriority\n")
	n.mkdir("srv")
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

func (n *fakeNode) roots() roots { return roots{sys: n.posix + "/sys", proc: n.posix + "/proc"} }

func (n *fakeNode) entry() *Entry {
	return &Entry{Name: "vms", Device: n.posix + "/by-id/disk", UUID: uuidA, Filesystem: "xfs", Mount: n.posix + "/srv/vms"}
}

func (n *fakeNode) probe() *Facts {
	n.t.Helper()
	e := n.entry()
	reqs := []Request{{Name: e.Name, Device: e.Device, Mount: e.Mount, Empty: true}}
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
		if d := Decide(c, Known{}, f); d.Action != Format {
			t.Errorf("an empty disk: %+v", d)
		}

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
		"swap":            {"swap", func(n *fakeNode) { n.write("proc/swaps", "Filename Type\n"+n.posix+"/by-id/disk partition 1 0 -2\n") }},
		"no swaps":        {"swap", func(n *fakeNode) { n.write("proc/swaps", "") }},
		"a signature":     {"blkid", func(n *fakeNode) { n.write("fs", uuidB) }},
		"two signatures":  {"blkid", func(n *fakeNode) { n.write("blkid.out", ""); n.write("blkid.rc", "8") }},
		"blkid says 0":    {"blkid", func(n *fakeNode) { n.write("blkid.out", ""); n.write("blkid.rc", "0") }},
		"blkid warns":     {"blkid", func(n *fakeNode) { n.write("blkid.out", "error: cannot open\n"); n.write("blkid.rc", "2") }},
		"blkid hangs":     {"blkid", func(n *fakeNode) { n.write("timeout.rc", "blkid") }},
		"wipefs finds":    {"wipefs", func(n *fakeNode) { n.write("wipefs.out", "sdb 0x1fe dos\n"); n.write("wipefs.rc", "0") }},
		"wipefs fails":    {"wipefs", func(n *fakeNode) { n.write("wipefs.out", ""); n.write("wipefs.rc", "1") }},
		"wipefs hangs":    {"wipefs", func(n *fakeNode) { n.write("timeout.rc", "wipefs") }},
		"no flush":        {"first", func(n *fakeNode) { n.write("blockdev.rc", "1") }},
		"dd hangs":        {"last", func(n *fakeNode) { n.write("timeout.rc", "dd") }},
		"the first MiB":   {"first", func(n *fakeNode) { n.poke(1<<20 - 1) }},
		"the last MiB":    {"last", func(n *fakeNode) { n.poke(3 << 20) }},
		"the last byte":   {"last", func(n *fakeNode) { n.poke(4<<20 - 1) }},
		"a shorter disk":  {"last", func(n *fakeNode) { n.write("sys/class/block/sdb/size", "8193") }},
		"a far too short": {"last", func(n *fakeNode) { n.write("sys/class/block/sdb/size", gib) }},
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
		out, err := n.format(n.entry())
		if err != nil || !strings.Contains(out, "log "+n.entry().Device+" formatted as xfs (UUID "+uuidA+")") {
			t.Fatalf("%v\n%s", err, out)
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
		if out, err := n.format(e); err != nil || !strings.Contains(n.read("calls"), "mkfs.ext4 -q -U "+uuidA+" "+n.posix+"/dev/sdb\n") {
			t.Errorf("ext4: %v\n%s\n%s", err, out, n.read("calls"))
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

func TestMountCommand_Refuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(n *fakeNode)
		want    string
		mounted bool // mount is called
	}{
		"another file system":    {func(n *fakeNode) { n.write("fs", uuidB) }, "has the UUID " + uuidB, false},
		"the directory is full":  {func(n *fakeNode) { n.write("srv/vms/a file", "") }, "is not an empty directory: full a file", false},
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

func TestDirState(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newFakeNode(t, shell)
		n.mkdir("srv/empty")
		n.write("srv/full/.hidden", "")
		n.write("srv/file", "")
		n.mkdir("srv/real/below")
		n.link("srv/real", "srv/link")
		for dir, want := range map[string]string{
			"srv/a/b/c": "absent", "srv/empty": "empty", "srv/full": "full .hidden", "srv/file": "file", "srv/file/below": "file",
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
	if RemoveFragment(nil, "/data") != "" {
		t.Error("a node without file systems gets a script")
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
		"not mounted":          {func(n *fakeNode) { n.write("proc/self/mountinfo", "20 1 8:1 / / rw - ext4 /dev/sda1 rw\n") }, "", true},
		"in use":               {func(n *fakeNode) { n.write("umount.rc", "1") }, "umount: target is busy", false},
		"something else":       {func(n *fakeNode) { n.link("dev/sda", "by-uuid/"+uuidA) }, "is another file system than", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				t.Parallel()
				n := newFakeNode(t, shell)
				n.mkdir("srv/vms")
				n.mkdir("by-uuid")
				n.link("dev/sdb", "by-uuid/"+uuidA)
				n.write("proc/self/mountinfo", "20 1 8:1 / / rw - ext4 /dev/sda1 rw\n31 1 8:16 / "+n.entry().Mount+" rw - xfs /dev/sdb rw\n")
				n.write("proc/mounts", "tmpfs "+n.entry().Mount+"/data/alloc/a/secrets tmpfs rw 0 0\ntmpfs /run tmpfs rw 0 0\n")
				n.write("fstab", own+section+"# more\n")
				tc.change(n)
				before := n.read("fstab")
				script := strings.ReplaceAll(removeFragment(n.roots(), n.posix+"/fstab", []Entry{*n.entry()}, n.entry().Mount+"/data"), "/dev/disk/by-uuid", n.posix+"/by-uuid")
				out, err := n.run(script + "echo goes on\n")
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
	got, err := Packages([]string{"mkfs.xfs", "wipefs", "lsblk"})
	if err != nil || !slices.Equal(got, []string{"util-linux", "xfsprogs"}) {
		t.Errorf("%v %v", got, err)
	}
	if _, err := Packages([]string{"awk"}); err == nil {
		t.Error("a command that no package brings: no error")
	}
}
