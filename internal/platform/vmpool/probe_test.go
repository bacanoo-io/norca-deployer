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
	"time"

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
	n := &node{root: root, at: roots{mountinfo: root + "/mountinfo", fstab: root + "/fstab", record: root + "/record"}}
	n.write(t, dir)
	return n
}

// write makes the files of the node. mounts are below its root.
func (n *node) write(t *testing.T, dir string) {
	t.Helper()
	for _, d := range []string{"srv", "pool/vms/a", "pool/vms/b", "pool/images", "full", "lost/lost+found", "here"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	line := func(place string) string { return "36 25 8:1 / " + place + " rw,relatime shared:1 - ext4 /dev/x rw\n" }
	for name, text := range map[string]string{
		"file":            "",
		"full/home movie": "",
		"pool/norca-pool": "x",
		"here/norca-pool": "",
		"mountinfo":       line("/") + line(n.root+"/pool") + line(n.root+"/pool2") + line(n.root+"/srv/mounted"),
		"fstab": "# " + n.root + "/srv/comment\nUUID=1 / ext4 defaults 0 1\nUUID=2 none swap sw 0 0\n" +
			"UUID=3 " + n.root + "/srv/gone xfs nofail 0 0\nUUID=4 " + n.root + "/srv/mounted/ xfs nofail 0 0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The marker of a pool counts as newer only beside a record that is older.
func TestProbe_Newer(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newNode(t, shell)
		if n.look(t, shell, "pool")[0].Newer {
			t.Error("without a record")
		}
		if out, err := shelltest.Run(t, shell, "", "touch -t 202601010000 '"+n.at.record+"'"); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if !n.look(t, shell, "pool")[0].Newer {
			t.Error("the record is older")
		}
		if out, err := shelltest.Run(t, shell, "", "touch '"+n.at.record+"' && touch -t 202601010000 '"+n.root+"/pool/norca-pool'"); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if n.look(t, shell, "pool")[0].Newer {
			t.Error("the record is newer")
		}
	})
}

func (n *node) look(t *testing.T, shell []string, names ...string) []*Dir {
	t.Helper()
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = n.root + "/" + name
	}
	out, err := shelltest.Run(t, shell, "", probeCommand(n.at, limit, paths, nil))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	res, err := parse(out, paths, nil)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	dirs := make([]*Dir, len(paths))
	for i, p := range paths {
		dirs[i] = res.Dirs[p]
	}
	return dirs
}

func TestProbe(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newNode(t, shell)
		names := []string{"pool", "new/deep", "full", "lost", "file", "file/x",
			"srv/gone", "srv/gone/pool", "srv/goner", "srv/mounted/pool", "srv/comment", "pool2/x", "poolside/x", "here"}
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
			{Exists: true, Mount: "/", Pool: true, Empty: true},
		} {
			got := *dirs[i]
			if got.Exists != (got.Owner != "") || got.Path != at(names[i]) {
				t.Errorf("%s: %+v", names[i], got)
			}
			want.Path, want.Real, want.Owner, want.Mode, want.Closed = got.Path, at(names[i]), got.Owner, got.Mode, got.Closed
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
		standIns := shelltest.Functions(t, stubs)
		out, err := shelltest.Run(t, shell, stubs, standIns+makeCommand(n.at, dir, n.root+"/new"))
		if err == nil || !strings.Contains(out, "is that of / now") || strings.Contains(out, "chmod") || n.look(t, shell, "new")[0].Exists {
			t.Fatalf("made on another file system: %v %s", err, out)
		}
		out, err = shelltest.Run(t, shell, stubs, standIns+makeCommand(n.at, dir, "/"))
		if err != nil || out != "chown 0:0 "+dir+"\nchmod 0711 "+dir+"\n" || !n.look(t, shell, "new/pool")[0].Exists {
			t.Fatalf("%v: %q", err, out)
		}
	})
}

func TestParse_Incomplete(t *testing.T) {
	const good = "dir /a\nreal /a\nmount /\nexists 711 0:0\nvms 0\nbeside /b c\nis /d c\nnorca-end\n"
	pools, others := []string{"/a"}, []string{"/b c"}
	if l, err := parse(good, pools, others); err != nil || !l.Dirs["/a"].Ready() || l.Real["/b c"] != "/d c" {
		t.Fatalf("%+v %v", l, err)
	}
	for name, out := range map[string]string{
		"nothing": "", "cut off": strings.Replace(good, "norca-end\n", "", 1), "another": strings.ReplaceAll(good, "/a", "/x"),
		"no mount": strings.Replace(good, "mount /\n", "", 1), "no mode": strings.Replace(good, "711", "?", 1),
		"no real": strings.Replace(good, "real /a\n", "", 1), "no other": strings.Replace(good, "is /d c\n", "", 1),
	} {
		if l, err := parse(out, pools, others); err == nil {
			t.Errorf("%s: %+v", name, l)
		}
	}
}

// The error names the directory that hangs, as far as the node came to it.
func TestParse_Late(t *testing.T) {
	const a = "dir /a\nreal /a\nmount /\nvms 0\n"
	for out, want := range map[string]string{
		"norca-late\n":                      "one of the directories /a, /b does not answer",
		"dir /a\nnorca-late\n":              "the directory /a does not answer",
		a + "dir /b\nreal /b\nnorca-late\n": "the directory /b does not answer",
		a + "beside /c\nnorca-late\n":       "the directory /c does not answer",
	} {
		if _, err := parse(out, []string{"/a", "/b"}, []string{"/c"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", out, err)
		}
	}
}

// A command that waits for a disk is ended.
func TestProbe_Limit(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newNode(t, shell)
		// A pipe that says nothing for 3 seconds. A stand-in for awk is not possible: a
		// busybox can start its own timeout, shell and awk.
		n.at.mountinfo = n.root + "/pipe"
		slow := "mkfifo '" + n.at.mountinfo + "'\nsleep 3 <>'" + n.at.mountinfo + "' >/dev/null 2>&1 &\n"
		out, err := shelltest.Run(t, shell, "", slow+probeCommand(n.at, time.Second, []string{n.root + "/pool"}, nil))
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if _, err := parse(out, []string{n.root + "/pool"}, nil); err == nil || !strings.Contains(err.Error(), "/pool does not answer") {
			t.Errorf("%v: %s", err, out)
		}
	})
}

// silent is a node on which nothing can end the command.
type silent struct {
	connector.Connector
	asked chan struct{}
}

func (s *silent) ExecuteCommand(string) (string, error) {
	<-s.asked
	return "", errors.New("gone")
}

func TestProbe_Patience(t *testing.T) {
	defer func(d time.Duration) { patience = d }(patience)
	patience = 10 * time.Millisecond
	s := &silent{Connector: &connector.FakeConnector{}, asked: make(chan struct{})}
	defer close(s.asked)
	if _, err := Probe(s, []string{"/a"}, nil); err == nil || !strings.Contains(err.Error(), "the directory /a does not answer") {
		t.Error(err)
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
