// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// shellConn is a machine whose commands run in a shell of this one, in a directory.
type shellConn struct {
	connector.Connector

	t     *testing.T
	shell []string
	// dir is the directory, and uploads the one for uploads. at and temp are they as the shell names
	// them.
	dir, uploads, at, temp string
	// first are lines before each command.
	first string
}

// windowsModes are for the shells of Git for Windows, where a directory cannot get the mode 0700.
const windowsModes = `mkdir() { if [ "$1" = -m ]; then shift 2; fi; command mkdir "$@"; }
ls() { if [ "$*" = '-ldn .' ]; then set -- $(command ls -ldn .); shift; echo drwx------ "$@"; else command ls "$@"; fi; }
`

func newShellConn(t *testing.T, shell []string) *shellConn {
	c := &shellConn{t: t, shell: shell, dir: t.TempDir()}
	if runtime.GOOS == "windows" {
		c.first = windowsModes
	}
	real := func(dir string) string {
		out, err := c.ExecuteCommand("cd -P " + connector.ShellQuote(shelltest.Path(dir)) + " && pwd -P")
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(out)
	}
	c.uploads = t.TempDir()
	c.at, c.temp = real(c.dir), real(c.uploads)
	return c
}

func (c *shellConn) files() remoteFiles { return remoteFiles{conn: c, temp: c.temp} }

// path is a path in the directory as the shell names it.
func (c *shellConn) path(name string) string { return c.at + "/" + filepath.ToSlash(name) }

// local is the way back.
func (c *shellConn) local(path string) string {
	if rest, ok := strings.CutPrefix(path, c.temp); ok {
		return filepath.Join(c.uploads, rest)
	}
	return filepath.Join(c.dir, strings.TrimPrefix(path, c.at))
}

func (c *shellConn) ExecuteCommand(cmd string) (string, error) {
	return shelltest.Run(c.t, c.shell, "", c.first+cmd)
}

func (c *shellConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	return os.WriteFile(c.local(dest), data, mode)
}

func (c *shellConn) ReadFile(path string) ([]byte, error) { return os.ReadFile(c.local(path)) }

// link makes a link as the shells of this machine know them.
func (c *shellConn) link(to, name string) {
	c.t.Helper()
	path := connector.ShellQuote(c.path(name))
	if out, err := c.ExecuteCommand("rm -f " + path + "; MSYS=winsymlinks:sys ln -s " + connector.ShellQuote(to) + " " + path + " && [ -L " + path + " ]"); err != nil {
		c.t.Skipf("no links here: %v: %s", err, out)
	}
}

// linkShells runs a test of links in the shells. Those of Git for Windows are slow, so one is enough.
func linkShells(t *testing.T, test func(t *testing.T, shell []string)) {
	t.Helper()
	done := false
	shelltest.Each(t, func(t *testing.T, shell []string) {
		if done && runtime.GOOS == "windows" {
			t.Skip("another shell did it")
		}
		done = true
		test(t, shell)
	})
}

func (c *shellConn) mkdir(names ...string) {
	c.t.Helper()
	for _, name := range names {
		if err := os.MkdirAll(filepath.Join(c.dir, name), 0o700); err != nil {
			c.t.Fatal(err)
		}
	}
}

// with are the files below the directory that have a text.
func (c *shellConn) with(text string) (res []string) {
	c.t.Helper()
	if err := filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if strings.Contains(string(data), text) {
			res = append(res, path)
		}
		return err
	}); err != nil {
		c.t.Fatal(err)
	}
	return res
}

// noUpload says that no upload is left.
func (c *shellConn) noUpload() {
	c.t.Helper()
	if entries, err := os.ReadDir(c.uploads); err != nil || len(entries) != 0 {
		c.t.Errorf("the directory for uploads has %v, %v", entries, err)
	}
}

func (c *shellConn) names() []string {
	c.t.Helper()
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		c.t.Fatal(err)
	}
	var res []string
	for _, e := range entries {
		res = append(res, e.Name())
	}
	return res
}

func (c *shellConn) write(name, text string, mode os.FileMode) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, name), []byte(text), mode); err != nil {
		c.t.Fatal(err)
	}
}

func (c *shellConn) want(name, text string) {
	c.t.Helper()
	if data, err := os.ReadFile(filepath.Join(c.dir, name)); err != nil || string(data) != text {
		c.t.Errorf("%s has %q, %v, want %q", name, data, err, text)
	}
}

// oddName has what a shell would take for something else.
const oddName = `it's $(touch x) & "ca".pem`

func TestRemoteFiles_Replace(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		m := c.files()
		m.seen = "10.0.0.1:4647"
		name := strings.ReplaceAll(oddName, `"`, "")
		c.write(name, "old", 0o640)
		f, err := m.look(c.path(name))
		if err != nil || !f.there || f.open || f.path != c.path(name) {
			t.Fatalf("got %+v, %v", f, err)
		}
		if err := errors.Join(m.keep(f.path), m.replace(f, []byte("new\n"), f.mark())); err != nil {
			t.Fatal(err)
		}
		c.want(name, "new\n")
		c.want(name+keptSuffix, "old")
		if names := c.names(); len(names) != 3 {
			t.Errorf("the directory has %q", names)
		}
		if info, err := os.Stat(filepath.Join(c.dir, name)); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o640 {
			t.Errorf("the mode is not the old one: %v, %v", info, err)
		}
		if f, err = m.look(f.path); err != nil || !f.open {
			t.Fatalf("the restart is not open: %+v, %v", f, err)
		}
		c.want(name+openSuffix, m.seen)
		if err := m.restarted(f); err != nil {
			t.Fatal(err)
		}
		if f, err = m.look(f.path); err != nil || f.open {
			t.Fatalf("the restart is still open: %+v, %v", f, err)
		}
		// The next change keeps the file of before it.
		if err := errors.Join(m.keep(f.path), m.replace(f, []byte("newer"), "")); err != nil {
			t.Fatal(err)
		}
		c.want(name, "newer")
		c.want(name+keptSuffix, "new\n")
		if f, err = m.look(f.path); err != nil || f.open {
			t.Errorf("a file without a service opened a restart: %+v, %v", f, err)
		}
		c.noUpload()
	})
}

// ownerOf is what a shell says about the mode, the owner and the group of a file.
func (c *shellConn) ownerOf(name string) string {
	c.t.Helper()
	out, err := c.ExecuteCommand("set -- $(ls -ldn " + connector.ShellQuote(c.path(name)) + "); echo \"$1 $3 $4\"")
	if err != nil {
		c.t.Fatalf("%v: %s", err, out)
	}
	return out
}

// The kept file is the old one with its owner, its rights and its time, and the new file has the
// owner and the rights too. A umask would take rights of the mode 0666 from a plain copy.
func TestRemoteFiles_Rights(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		m := c.files()
		c.write("ca.pem", "old", 0o600)
		file, then := filepath.Join(c.dir, "ca.pem"), time.Now().Add(-48*time.Hour).Truncate(time.Second)
		if err := os.Chmod(file, 0o666); err != nil {
			t.Fatal(err)
		}
		if os.Geteuid() == 0 {
			if err := os.Chown(file, 1234, 1235); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(file, then, then); err != nil {
			t.Fatal(err)
		}
		want := c.ownerOf("ca.pem")
		f := remoteFile{path: c.path("ca.pem"), there: true}
		if err := errors.Join(m.keep(f.path), m.replace(f, []byte("new"), "")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"ca.pem", "ca.pem" + keptSuffix} {
			if got := c.ownerOf(name); got != want {
				t.Errorf("%s has %q, want %q", name, got, want)
			}
		}
		if info, err := os.Stat(file + keptSuffix); err != nil || !info.ModTime().Equal(then) {
			t.Errorf("the kept file is not a copy with everything: %v, %v, want the time %s", info, err, then)
		}
	})
}

// An access list goes to both files. It is all that only the copy of the old file can bring.
func TestRemoteFiles_AccessList(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		if len(shell) > 1 && shell[1] == "sh" {
			t.Skip("cp of busybox has no access lists")
		}
		c := newShellConn(t, shell)
		c.write("ca.pem", "old", 0o600)
		list := func(name string) (string, error) {
			return c.ExecuteCommand("getfacl -cn " + connector.ShellQuote(c.path(name)))
		}
		if out, err := c.ExecuteCommand("setfacl -m u:1234:r " + connector.ShellQuote(c.path("ca.pem"))); err != nil {
			t.Skipf("no access lists here: %s", out)
		}
		want, err := list("ca.pem")
		if err != nil || !strings.Contains(want, "user:1234:r--") {
			t.Skipf("no access lists here: %s", want)
		}
		f, m := remoteFile{path: c.path("ca.pem"), there: true}, c.files()
		if err := errors.Join(m.keep(f.path), m.replace(f, []byte("new"), "")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"ca.pem", "ca.pem" + keptSuffix} {
			if got, err := list(name); err != nil || got != want {
				t.Errorf("%s has %q, %v, want %q", name, got, err, want)
			}
		}
	})
}

// In a directory with the setgid bit a new directory gets the bit too, also with the mode 0700. Many
// directories that a group shares have it.
func TestSendCAFiles_Setgid(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		dir := filepath.Join(c.dir, "d")
		left := "d/ca.pem" + uploadSuffix + "0123456789abcdef"
		c.mkdir("d")
		if runtime.GOOS == "windows" {
			c.first = strings.Replace(windowsModes, "drwx------", "drwx--S---", 1)
		} else {
			if os.Geteuid() == 0 {
				if err := os.Chown(dir, 1234, 1235); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(dir, 0o775|os.ModeSetgid); err != nil {
				t.Fatal(err)
			}
		}
		c.mkdir(left, left+"/norca-old", left+"/norca-new")
		if info, err := os.Stat(filepath.Join(c.dir, left)); err != nil || runtime.GOOS != "windows" && info.Mode()&os.ModeSetgid == 0 {
			t.Skipf("no directory gets the bit here: %v, %v", info, err)
		}
		then := time.Now().Add(-3 * time.Hour)
		if err := os.Chtimes(filepath.Join(c.dir, left), then, then); err != nil {
			t.Fatal(err)
		}
		c.write("d/ca.pem", "old", 0o644)
		owner := c.ownerOf("d/ca.pem")
		m := c.files()
		f, err := m.look(c.path("d/ca.pem"))
		if err != nil || !slices.Equal(f.left, []string{c.path(left)}) {
			t.Fatalf("got %+v, %v", f, err)
		}
		if left, err := m.clean(f.path); err != nil || len(left) > 0 {
			t.Errorf("there is still %q, %v", left, err)
		}
		f.data = []byte("old")
		p := &pairCopy{cert: remoteFile{path: c.path("d/cli.pem")}, key: remoteFile{path: c.path("d/cli-key.pem")}}
		if err := errors.Join(m.keep(f.path), m.replace(f, []byte("new"), f.mark()), m.replace(remoteFile{path: c.path("d/new.pem")}, []byte("first"), ""),
			m.writePair(p, f.path, []byte("cert"), []byte("key"), f.mark())); err != nil {
			t.Error(err)
		}
		for name, text := range map[string]string{"ca.pem": "new", "ca.pem" + keptSuffix: "old", "ca.pem" + openSuffix: "", "new.pem": "first", "cli.pem": "cert", "cli-key.pem": "key"} {
			c.want("d/"+name, text)
		}
		for _, name := range []string{"ca.pem", "ca.pem" + keptSuffix, "cli.pem"} {
			if got := c.ownerOf("d/" + name); got != owner {
				t.Errorf("%s has %q, want %q", name, got, owner)
			}
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 6 {
			t.Errorf("the directory has %v, %v", entries, err)
		}
		c.noUpload()
	})
}

// The scripts work only in a directory that nobody else can open.
func TestSendCAFiles_OwnDirectory(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		const list = `drwx------ me
drwx--S--- me
drwx------. me
drwx--S---+ me
drwx------ 4294967294
drwx--S--- 4294967294
drwx--s--- me
drwx--x--- me
drwxr-S--- me
drwx-wS--- me
drwx--S--x me
drwx---r-- me
drwx-----t me
-rwx------ me
`
		out, err := c.ExecuteCommand(safePosix + `ls() { echo "$norca_mode 2 $norca_user 0 0"; }
while read -r norca_mode norca_user; do
  if [ "$norca_user" = me ]; then norca_user=$(id -u); fi
  if norca_own; then echo yes; else echo no; fi
done <<'END'
` + list + "END")
		if want := strings.Repeat("yes\n", 4) + strings.Repeat("no\n", 10); err != nil || out != want {
			t.Errorf("got %q, %v, want %q", out, err, want)
		}
	})
}

func TestRemoteFiles_New(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		m := c.files()
		f, err := m.look(c.path("ca.pem"))
		if err != nil || f.there {
			t.Fatalf("got %+v, %v", f, err)
		}
		if err := m.replace(f, []byte("new"), ""); err != nil {
			t.Fatal(err)
		}
		c.want("ca.pem", "new")
		if names := c.names(); !slices.Equal(names, []string{"ca.pem"}) {
			t.Errorf("the directory has %q", names)
		}
		if info, err := os.Stat(filepath.Join(c.dir, "ca.pem")); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
			t.Errorf("got %v, %v, want the mode 0644", info, err)
		}
	})
}

func TestRemoteFiles_Look(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		if err := os.Mkdir(filepath.Join(c.dir, "dir"), 0o700); err != nil {
			t.Fatal(err)
		}
		c.write("file", "", 0o600)
		for path, want := range map[string]string{"dir": "is a directory", "none/ca.pem": "is not there", "file/ca.pem": "is not there"} {
			if _, err := c.files().look(c.path(path)); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: got the error %v, want one with %q", path, err, want)
			}
		}
	})
	if _, err := (remoteFiles{conn: connector.NewFakeConnector()}).look("/ca.pem"); err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("got the error %v", err)
	}
}

// A link stays, and the file that it leads to changes.
func TestRemoteFiles_Link(t *testing.T) {
	linkShells(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		c.mkdir("real/sub")
		c.write("real/ca.pem", "old", 0o600)
		c.link(c.path("real/ca.pem"), "link")
		c.link("real/new.pem", "early")
		c.link(c.path("real/no/ca.pem"), "lost")
		c.link("real/sub/..", "dir")
		c.link("round", "round")
		m := c.files()
		f, err := m.look(c.path("link"))
		if err != nil || !f.there || !f.linked || !f.link || f.path != c.path("real/ca.pem") {
			t.Fatalf("got %+v, %v", f, err)
		}
		if err := m.replace(f, []byte("new"), ""); err != nil {
			t.Fatal(err)
		}
		c.want("real/ca.pem", "new")
		if out, err := c.ExecuteCommand("[ -L " + connector.ShellQuote(c.path("link")) + " ]"); err != nil {
			t.Errorf("the link is gone: %v, %s", err, out)
		}
		if f, err := m.look(c.path("early")); err != nil || f.there || f.path != c.path("real/new.pem") {
			t.Errorf("a link to a file that is not there yet: %+v, %v", f, err)
		}
		if f, err := m.look(c.path("dir/ca.pem")); err != nil || !f.there || f.link || !f.linked || f.path != c.path("real/ca.pem") {
			t.Errorf("a link to the directory: %+v, %v", f, err)
		}
		for _, name := range []string{"lost", "round"} {
			if f, err := m.look(c.path(name)); err == nil {
				t.Errorf("a link to nowhere: %+v", f)
			}
		}
	})
}

// Whoever can change a link says which file an administrator writes. That counts for a link in the
// middle of the path too.
func TestRemoteFiles_LinkOfOthers(t *testing.T) {
	const at = "norca-at /etc/real/ca.pem\nnorca-is file\nnorca-me 0\n"
	for name, tt := range map[string]struct {
		answer string
		ok     bool
	}{
		"of root":                     {"norca-link /etc/a\nnorca-by 0 0\n" + at + "norca-owner 1001\n", true},
		"of the owner of the file":    {"norca-link /home/ci/a\nnorca-by 0 1001\n" + at + "norca-owner 1001\n", true},
		"of somebody else":            {"norca-link /home/ci/a\nnorca-by 0 1001\n" + at + "norca-owner 0\n", false},
		"of everybody":                {"norca-link /srv/a\nnorca-by 0 any\n" + at + "norca-owner 1001\n", false},
		"the first of two":            {"norca-link /home/ci/a\nnorca-by 1001\nnorca-link /etc/b\nnorca-by 0\n" + at + "norca-owner 0\n", false},
		"nobody knows who":            {"norca-link /home/ci/a\nnorca-by\n" + at + "norca-owner 0\n", false},
		"of an administrator":         {"norca-link C:\\a\nnorca-by S-1-5-32-544 S-1-5-18\n" + at + "norca-owner S-1-5-21-1\n", true},
		"of the login without rights": {"norca-link /home/ci/a\nnorca-by 0 1001\nnorca-at /x\nnorca-is file\nnorca-me 1001\nnorca-owner 0\n", true},
	} {
		conn := connector.NewFakeConnector()
		conn.Responses["norca_file="] = tt.answer
		f, err := (remoteFiles{conn: conn}).look("/home/ci/a")
		if (err == nil) != tt.ok || err != nil && !strings.Contains(err.Error(), "is a link") {
			t.Errorf("%s: got %+v, %v", name, f, err)
		}
	}
	if runtime.GOOS == "windows" {
		return // the shells have no such rights here
	}
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for mode, ok := range map[os.FileMode]bool{0o755: true, 0o777: false, 0o775: os.Getgid() == 0, 0o777 | os.ModeSticky: true} {
			c := newShellConn(t, shell)
			c.mkdir("open", "real")
			c.write("real/ca.pem", "", 0o600)
			c.link("../real/ca.pem", "open/ca.pem")
			if err := os.Chmod(filepath.Join(c.dir, "open"), mode); err != nil {
				t.Fatal(err)
			}
			if f, err := c.files().look(c.path("open/ca.pem")); (err == nil) != ok {
				t.Errorf("a directory with the mode %s: got %+v, %v", mode, f, err)
			}
			c.write("open/plain.pem", "", 0o600)
			if f, err := c.files().look(c.path("open/plain.pem")); err != nil {
				t.Errorf("no link: got %+v, %v", f, err)
			}
		}
	})
}

// A directory of root can have an access list that lets others write there. The mode says so with a
// "+" and shows the group as a writer.
func TestRemoteFiles_LinkInAccessList(t *testing.T) {
	linkShells(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		c.mkdir("open", "real")
		c.write("real/ca.pem", "", 0o600)
		c.link("../real/ca.pem", "open/ca.pem")
		first := c.first
		for mode, ok := range map[string]bool{"drwxr-xr-x+": true, "drwxrwxr-x": true, "drwxrwxr-x.": true, "drwxrwxr-x+": false, "drwxrwx---+": false, "drwxrwxr-t+": true} {
			c.first = first + "ls() { case $2 in */open) echo " + mode + " 2 0 0 0 Jan 1 00:00 open ;; *) command ls \"$@\" ;; esac; }\n"
			if f, err := c.files().look(c.path("open/ca.pem")); (err == nil) != ok {
				t.Errorf("a directory with the mode %s: got %+v, %v", mode, f, err)
			}
		}
	})
}

// The owner of the directory puts links into it after the look. No other file changes, and no file
// comes into another directory.
func TestRemoteFiles_LinkAfterTheLook(t *testing.T) {
	for name, tt := range map[string]struct {
		links map[string]string
		there bool
		// ok: the command gives a link no part in it. In the other cases it refuses.
		ok bool
	}{
		"the file":                  {map[string]string{"d/ca.pem": "victim"}, true, false},
		"the file, to a directory":  {map[string]string{"d/ca.pem": "other"}, true, false},
		"a new file":                {map[string]string{"d/ca.pem": "victim"}, false, false},
		"a new file, to nothing":    {map[string]string{"d/ca.pem": "none"}, false, false},
		"the directory":             {map[string]string{"d": "other"}, true, false},
		"the mark and the old copy": {map[string]string{"d/ca.pem" + openSuffix: "victim", "d/ca.pem" + keptSuffix: "victim"}, true, true},
		"the same, to a directory":  {map[string]string{"d/ca.pem" + openSuffix: "other", "d/ca.pem" + keptSuffix: "other"}, true, true},
		"the mark, to nothing":      {map[string]string{"d/ca.pem" + openSuffix: "none"}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			linkShells(t, func(t *testing.T, shell []string) {
				c := newShellConn(t, shell)
				c.mkdir("d", "other")
				c.write("victim", "victim", 0o600)
				c.write("other/ca.pem", "victim", 0o600)
				if tt.there {
					c.write("d/ca.pem", "old", 0o644)
				}
				m := c.files()
				f, err := m.look(c.path("d/ca.pem"))
				if err != nil {
					t.Fatal(err)
				}
				for from, to := range tt.links {
					if err := os.RemoveAll(filepath.Join(c.dir, from)); err != nil {
						t.Fatal(err)
					}
					c.link(c.path(to), from)
				}
				if tt.there {
					if err := m.keep(f.path); err != nil == tt.ok {
						t.Errorf("the old file: got the error %v", err)
					}
				}
				if err := m.replace(f, []byte("new"), f.mark()); err != nil == tt.ok {
					t.Errorf("the new file: got the error %v", err)
				}
				c.want("victim", "victim")
				c.want("other/ca.pem", "victim")
				if entries, err := os.ReadDir(filepath.Join(c.dir, "other")); err != nil || len(entries) != 1 {
					t.Errorf("the other directory has %v, %v", entries, err)
				}
				if names := c.names(); len(names) != 3 {
					t.Errorf("the directory has %q", names)
				}
				if tt.ok {
					c.want("d/ca.pem", "new")
					c.want("d/ca.pem"+keptSuffix, "old")
					c.want("d/ca.pem"+openSuffix, "")
				}
				c.noUpload()
			})
		})
	}
}

// The text that the deployer read goes into the new file. So the old one has to be the same still:
// its owner could have put a link there for the moment of the reading.
func TestRemoteFiles_ChangedSinceTheLook(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		c.write("ca.pem", "old", 0o644)
		f := remoteFile{path: c.path("ca.pem"), there: true, data: []byte("the text of another file")}
		if err := c.files().replace(f, []byte("the text of another file, and more"), f.mark()); err == nil || !strings.Contains(err.Error(), "changed the file since") {
			t.Errorf("got the error %v", err)
		}
		c.want("ca.pem", "old")
		if names := c.names(); !slices.Equal(names, []string{"ca.pem"}) {
			t.Errorf("the directory has %q", names)
		}
		f.data = []byte("old")
		if err := c.files().replace(f, []byte("new"), ""); err != nil {
			t.Error(err)
		}
		c.want("ca.pem", "new")
		c.noUpload()
	})
}

// What fails leaves the old file, and no file of its own.
func TestRemoteFiles_Fails(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		c.write("ca.pem", "old", 0o600)
		m := remoteFiles{conn: failingCopy{c}, temp: c.temp}
		if err := m.replace(remoteFile{path: c.path("ca.pem"), there: true}, []byte("new"), c.path("ca.pem"+openSuffix)); err == nil {
			t.Error("a copy that failed is no error")
		}
		c.want("ca.pem", "old")
		if names := c.names(); !slices.Equal(names, []string{"ca.pem"}) {
			t.Errorf("the directory has %q", names)
		}
		if err := c.files().keep(c.path("ca.pem"), c.path("none")); err == nil {
			t.Error("a file that is not there was kept")
		}
		if names := c.names(); !slices.Equal(names, []string{"ca.pem"}) {
			t.Errorf("the directory has %q", names)
		}
		c.noUpload()
	})
}

type failingCopy struct{ *shellConn }

func (c failingCopy) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	_ = c.shellConn.CopyFile(src, dest, mode)
	return errors.New("the disk is full")
}

// A run that was cut off left files of its own beside these, and one can be a private key. The look
// names them. Those of a run that works now, and those of others, stay.
func TestRemoteFiles_Clean(t *testing.T) {
	const id, young = "0123456789abcdef", "ca.pem.norca-aaaaaaaaaaaaaaaa"
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		old, temp := time.Now().Add(-3*time.Hour), c.uploads
		c.mkdir("ca.pem.norca-"+id+"/norca-new", young, "ca.pem.norca-x", "ca.pem.norca-"+id+"0", "b.pem.norca-"+id)
		c.write("ca.pem.norca-"+id+"/norca-new/ca.pem", "key", 0o600)
		c.write("ca.pem", "", 0o600)
		c.write("ca.pem.norca-bbbbbbbbbbbbbbbb", "a file of somebody", 0o600)
		cut, now := filepath.Join(temp, "norca-send-ca.abcdef"), filepath.Join(temp, "norca-send-ca.ghijkl")
		upload, other := filepath.Join(temp, ".norca-deployer-"+id), filepath.Join(temp, "norca-send-ca.others")
		if err := errors.Join(os.Mkdir(cut, 0o700), os.Mkdir(now, 0o700), os.WriteFile(filepath.Join(cut, "key"), nil, 0o600), os.WriteFile(upload, nil, 0o600),
			os.WriteFile(other, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		for _, name := range append(c.names(), cut, upload, other) {
			if !filepath.IsAbs(name) {
				name = filepath.Join(c.dir, name)
			}
			if name == filepath.Join(c.dir, young) {
				continue
			}
			if err := os.Chtimes(name, old, old); err != nil {
				t.Fatal(err)
			}
		}
		f, err := c.files().look(c.path("ca.pem"))
		want := []string{c.path("ca.pem.norca-" + id), c.path(young), c.temp + "/norca-send-ca.abcdef", c.temp + "/norca-send-ca.ghijkl", c.temp + "/.norca-deployer-" + id}
		if err != nil || !slices.Equal(f.left, want) {
			t.Errorf("the look found %q, %v, want %q", f.left, err, want)
		}
		left, err := c.files().clean(c.path("none/ca.pem"), c.path("ca.pem"), c.path("ca.pem"))
		if want := []string{c.temp + "/norca-send-ca.ghijkl", c.path(young)}; err != nil || !slices.Equal(left, want) {
			t.Errorf("there is still %q, %v, want %q", left, err, want)
		}
		if names, want := c.names(), []string{"b.pem.norca-" + id, "ca.pem", "ca.pem.norca-" + id + "0", young, "ca.pem.norca-bbbbbbbbbbbbbbbb", "ca.pem.norca-x"}; !slices.Equal(names, want) {
			t.Errorf("the directory has %q, want %q", names, want)
		}
		if entries, err := os.ReadDir(temp); err != nil || len(entries) != 2 {
			t.Errorf("the directory for uploads has %v, %v", entries, err)
		}
	})
	if _, err := (remoteFiles{conn: connector.NewFakeConnector()}).clean("/ca.pem"); err == nil {
		t.Error("a machine without an answer is clean")
	}
}

// commandLengths notes the longest command of a machine with Windows, as its shell gets it.
type commandLengths struct {
	connector.Connector
	longest int
}

func (c *commandLengths) ExecuteCommand(cmd string) (string, error) {
	c.longest = max(c.longest, len(connector.PowerShellCommand(cmd)))
	if strings.Contains(cmd, "'norca-up '") {
		return `norca-up C:\Windows\Temp\` + uploadPlace + "0123456789abcdef", nil
	}
	return "", nil
}

func TestRemoteFiles_WindowsLength(t *testing.T) {
	c := &commandLengths{Connector: connector.NewFakeConnector()}
	m := remoteFiles{conn: c, windows: true}
	dir := `C:\Program Files\` + strings.Repeat("d", 100) + `\`
	paths := []string{dir + "ca.pem", dir + "client.pem", dir + "client-key.pem"}
	if err := m.keep(paths...); err != nil {
		t.Fatal(err)
	}
	_, _ = m.clean(paths...)
	_, _ = m.look(paths[2])
	if err := m.replace(remoteFile{path: paths[2], there: true}, nil, paths[0]+openSuffix); err != nil {
		t.Fatal(err)
	}
	if c.longest == 0 || c.longest >= 8191 {
		t.Errorf("the longest command has %d characters, and cmd.exe takes 8191", c.longest)
	}
}

// A -config is a file or a directory, and the agent takes the files of a directory by their names.
func TestAgentConfigFiles(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		dir := "it's $(touch x)"
		for _, name := range []string{dir, dir + "/d.hcl", dir + "/none"} {
			if err := os.Mkdir(filepath.Join(c.dir, name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"z.hcl", "b.json", ".a.hcl", ".#b.hcl", "c.txt", "d.hcl/x.hcl"} {
			c.write(dir+"/"+name, "", 0o600)
		}
		machine := &target{conn: c, node: &config.NodeConfig{}}
		for place, want := range map[string][]string{
			dir:            {dir + "/.a.hcl", dir + "/b.json", dir + "/z.hcl"},
			dir + "/c.txt": {dir + "/c.txt"},
			dir + "/none":  nil,
		} {
			for i := range want {
				want[i] = c.path(want[i])
			}
			if got, err := agentConfigFiles(machine, c.path(place)); err != nil || !slices.Equal(got, want) {
				t.Errorf("%s: got %q, %v, want %q", place, got, err, want)
			}
		}
		if got, err := agentConfigFiles(machine, c.path("lost.hcl")); err == nil || !strings.Contains(err.Error(), "is not there") {
			t.Errorf("got %q, %v", got, err)
		}
	})
}
