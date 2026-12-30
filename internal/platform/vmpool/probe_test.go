// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package vmpool

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// node is a directory of this machine with a mountinfo and an fstab of its own.
type node struct {
	root string // as the shells name it, without links
	at   roots
}

func newNode(t *testing.T, shell []string) *node {
	t.Helper()
	dir := t.TempDir()
	out, err := shelltest.Run(t, shell, "", "cd '"+shelltest.Path(dir)+"' && pwd -P")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	root := strings.TrimSpace(out)
	n := &node{root: root, at: roots{mountinfo: root + "/mountinfo", fstab: root + "/fstab"}}
	n.write(t, dir)
	return n
}

// write makes the files of the node. mounts are below its root.
func (n *node) write(t *testing.T, dir string) {
	t.Helper()
	for _, d := range []string{"srv", "pool/vms/a", "pool/vms/b", "pool/images", "full", "lost/lost+found"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	line := func(place string) string { return "36 25 8:1 / " + place + " rw,relatime shared:1 - ext4 /dev/x rw\n" }
	for name, text := range map[string]string{
		"file":            "",
		"full/home movie": "",
		"pool/norca-pool": "x",
		"mountinfo":       line("/") + line(n.root+"/pool") + line(n.root+"/pool2") + line(n.root+"/srv/mounted"),
		"fstab": "# " + n.root + "/srv/comment\nUUID=1 / ext4 defaults 0 1\nUUID=2 none swap sw 0 0\n" +
			"UUID=3 " + n.root + "/srv/gone xfs nofail 0 0\nUUID=4 " + n.root + "/srv/mounted/ xfs nofail 0 0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (n *node) look(t *testing.T, shell []string, names ...string) []*Dir {
	t.Helper()
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = n.root + "/" + name
	}
	out, err := shelltest.Run(t, shell, "", probeCommand(n.at, paths))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	res, err := parse(out, paths)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	dirs := make([]*Dir, len(paths))
	for i, p := range paths {
		dirs[i] = res[p]
	}
	return dirs
}

func TestProbe(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newNode(t, shell)
		names := []string{"pool", "new/deep", "full", "lost", "file", "file/x",
			"srv/gone", "srv/gone/pool", "srv/goner", "srv/mounted/pool", "srv/comment", "pool2/x", "poolside/x"}
		dirs := n.look(t, shell, names...)
		at := func(name string) string { return n.root + "/" + name }
		for i, want := range []Dir{
			{Exists: true, Mount: at("pool"), Pool: true, VMs: 2},
			{Mount: "/"},
			{Exists: true, Mount: "/", Has: "home movie"},
			{Exists: true, Mount: "/"},
			{Other: true, Mount: "/"},
			{Mount: "/"},
			{Mount: "/", Lost: at("srv/gone")},
			{Mount: "/", Lost: at("srv/gone")},
			{Mount: "/"},
			{Mount: at("srv/mounted")},
			{Mount: "/"},
			{Mount: at("pool2")},
			{Mount: "/"},
		} {
			got := *dirs[i]
			if got.Exists != (got.Owner != "") || got.Path != at(names[i]) {
				t.Errorf("%s: %+v", names[i], got)
			}
			want.Path, want.Owner, want.Mode, want.Closed = got.Path, got.Owner, got.Mode, got.Closed
			if got != want {
				t.Errorf("%s: %+v, want %+v", names[i], got, want)
			}
		}
	})
}

// Without fstab, as in a container, nothing is missing.
func TestProbe_NoFstab(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newNode(t, shell)
		n.at.fstab = n.root + "/none"
		if d := n.look(t, shell, "srv/gone")[0]; d.Lost != "" || d.Mount != "/" {
			t.Errorf("%+v", d)
		}
	})
}

func TestProbe_LinksAndModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs links and modes of POSIX")
	}
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newNode(t, shell)
		for link, to := range map[string]string{"link": "pool", "nowhere": "none"} {
			if err := os.Symlink(n.root+"/"+to, filepath.Join(n.root, link)); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(os.Chmod(n.root+"/pool", 0o711), os.Mkdir(n.root+"/shut", 0o750)); err != nil {
			t.Fatal(err)
		}
		dirs := n.look(t, shell, "link", "link/inner", "nowhere", "shut/pool")
		if d := dirs[0]; !d.Exists || d.Mode != 0o711 || d.Mount != n.root+"/pool" || d.VMs != 2 {
			t.Errorf("a link: %+v", d)
		}
		if d := dirs[1]; d.Exists || d.Mount != n.root+"/pool" {
			t.Errorf("below a link: %+v", d)
		}
		if d := dirs[2]; d.Exists || !d.Other {
			t.Errorf("a link to nowhere: %+v", d)
		}
		if d := dirs[3]; !strings.HasSuffix(d.Closed, "/shut") && d.Closed == "" {
			t.Errorf("a closed directory above: %+v", d)
		}
	})
}

func TestMake(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newNode(t, shell)
		stubs := shelltest.Commands(t, map[string]string{"chown": `echo "chown $*"`, "chmod": `echo "chmod $*"`})
		dir := n.root + "/new/pool"
		// The file system of the moment of the question is gone.
		out, err := shelltest.Run(t, shell, stubs, makeCommand(n.at, dir, n.root+"/new"))
		if err == nil || !strings.Contains(out, "is that of / now") || strings.Contains(out, "chmod") || n.look(t, shell, "new")[0].Exists {
			t.Fatalf("made on another file system: %v %s", err, out)
		}
		out, err = shelltest.Run(t, shell, stubs, makeCommand(n.at, dir, "/"))
		if err != nil || out != "chown 0:0 "+dir+"\nchmod 0711 "+dir+"\n" || !n.look(t, shell, "new/pool")[0].Exists {
			t.Fatalf("%v: %q", err, out)
		}
	})
}

func TestParse_Incomplete(t *testing.T) {
	const good = "dir /a\nmount /\nexists 711 0:0\nvms 0\nnorca-end\n"
	if d, err := parse(good, []string{"/a"}); err != nil || !d["/a"].Ready() {
		t.Fatalf("%+v %v", d["/a"], err)
	}
	for name, out := range map[string]string{
		"nothing": "", "cut off": "dir /a\nmount /\n", "another": strings.ReplaceAll(good, "/a", "/b"),
		"no mount": strings.Replace(good, "mount /\n", "", 1), "no mode": strings.Replace(good, "711", "?", 1),
	} {
		if d, err := parse(out, []string{"/a"}); err == nil {
			t.Errorf("%s: %+v", name, d["/a"])
		}
	}
}

func TestReady(t *testing.T) {
	for _, tc := range []struct {
		d    Dir
		want bool
	}{
		{Dir{Exists: true, Mode: 0o711, Owner: "0:0"}, true},
		{Dir{Exists: true, Mode: 0o755, Owner: "0:0"}, false},
		{Dir{Exists: true, Mode: 0o711, Owner: "1000:0"}, false},
		{Dir{}, false},
	} {
		if got := tc.d.Ready(); got != tc.want {
			t.Errorf("%+v: %t", tc.d, got)
		}
	}
}

func TestReadRecord(t *testing.T) {
	conn := &connector.FakeConnector{Files: map[string][]byte{}}
	if rec, err := ReadRecord(conn); err != nil || len(rec.Pools) != 0 {
		t.Fatalf("no record: %+v %v", rec, err)
	}
	rec := &Record{Pools: []Entry{{Mount: "/srv"}}}
	rec.Pools[0].Name, rec.Pools[0].Path, rec.Pools[0].Overcommit = "local", "/srv/vms", new(1.5)
	conn.Files[RecordPath] = []byte(rec.Text())
	got, err := ReadRecord(conn)
	if err != nil || got.Text() != rec.Text() || got.At("/srv/vms") == nil || got.At("/srv") != nil {
		t.Fatalf("%+v %v", got, err)
	}
	for _, text := range []string{"{", `{"pools": [{"name": "local", "path": "/srv/vms"}]}`} {
		conn.Files[RecordPath] = []byte(text)
		if _, err := ReadRecord(conn); err == nil || !strings.Contains(err.Error(), RecordPath) {
			t.Errorf("%s: %v", text, err)
		}
	}
}
