// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"io"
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
	dir   string
}

func newShellConn(t *testing.T, shell []string) *shellConn {
	return &shellConn{t: t, shell: shell, dir: t.TempDir()}
}

// path is a path in the directory as the shell names it, and local is the way back.
func (c *shellConn) path(name string) string { return shelltest.Path(filepath.Join(c.dir, name)) }

func (c *shellConn) local(path string) string {
	return filepath.Join(c.dir, strings.TrimPrefix(path, shelltest.Path(c.dir)))
}

func (c *shellConn) ExecuteCommand(cmd string) (string, error) {
	return shelltest.Run(c.t, c.shell, "", cmd)
}

func (c *shellConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	return os.WriteFile(c.local(dest), data, mode)
}

func (c *shellConn) ReadFile(path string) ([]byte, error) { return os.ReadFile(c.local(path)) }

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
		m := remoteFiles{conn: c}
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
		m := remoteFiles{conn: c}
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
		f, m := remoteFile{path: c.path("ca.pem"), there: true}, remoteFiles{conn: c}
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

func TestRemoteFiles_New(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		m := remoteFiles{conn: c}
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
			if _, err := (remoteFiles{conn: c}).look(c.path(path)); err == nil || !strings.Contains(err.Error(), want) {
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
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		if err := os.Mkdir(filepath.Join(c.dir, "real"), 0o700); err != nil {
			t.Fatal(err)
		}
		c.write("real/ca.pem", "old", 0o600)
		for name, to := range map[string]string{"link": "ca.pem", "early": "new.pem", "lost": "no/ca.pem"} {
			if err := os.Symlink(filepath.Join(c.dir, "real", to), filepath.Join(c.dir, name)); err != nil {
				t.Skipf("no links here: %v", err)
			}
		}
		m := remoteFiles{conn: c}
		f, err := m.look(c.path("link"))
		if err != nil || !f.there || !strings.HasSuffix(f.path, "/real/ca.pem") {
			t.Fatalf("got %+v, %v", f, err)
		}
		if err := m.replace(f, []byte("new"), ""); err != nil {
			t.Fatal(err)
		}
		c.want("real/ca.pem", "new")
		if info, err := os.Lstat(filepath.Join(c.dir, "link")); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the link is gone: %v, %v", info, err)
		}
		if f, err := m.look(c.path("early")); err != nil || f.there || !strings.HasSuffix(f.path, "/real/new.pem") {
			t.Errorf("a link to a file that is not there yet: %+v, %v", f, err)
		}
		if f, err := m.look(c.path("lost")); err == nil {
			t.Errorf("a link to nowhere: %+v", f)
		}
	})
}

// What fails leaves the old file, and no file of its own.
func TestRemoteFiles_Fails(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		c.write("ca.pem", "old", 0o600)
		m := remoteFiles{conn: failingCopy{c}}
		if err := m.replace(remoteFile{path: c.path("ca.pem"), there: true}, []byte("new"), c.path("ca.pem"+openSuffix)); err == nil {
			t.Error("a copy that failed is no error")
		}
		c.want("ca.pem", "old")
		if names := c.names(); !slices.Equal(names, []string{"ca.pem"}) {
			t.Errorf("the directory has %q", names)
		}
		if err := (remoteFiles{conn: c}).keep(c.path("none")); err == nil {
			t.Error("a file that is not there was kept")
		}
	})
}

type failingCopy struct{ *shellConn }

func (c failingCopy) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	_ = c.shellConn.CopyFile(src, dest, mode)
	return errors.New("the disk is full")
}

// A run that was cut off left files of its own beside these, and one can be a private key. Files of
// a run that works now, and those of others, stay.
func TestRemoteFiles_Clean(t *testing.T) {
	const id = "0123456789abcdef"
	left := []string{"ca.pem.norca-" + id, "ca.pem.norca-" + id + "-new", "ca.pem" + keptSuffix + "-" + id}
	others := []string{"ca.pem", "ca.pem" + keptSuffix, "ca.pem" + openSuffix, "ca.pem.norca-" + id + "0", "ca.pem.norca-x", "b.pem.norca-" + id}
	young := "ca.pem.norca-aaaaaaaaaaaaaaaa"
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newShellConn(t, shell)
		m := remoteFiles{conn: c}
		m.clean(c.path("ca.pem"))
		old := time.Now().Add(-3 * time.Hour)
		for _, name := range append(slices.Clone(left), others...) {
			c.write(name, name, 0o600)
			if err := os.Chtimes(filepath.Join(c.dir, name), old, old); err != nil {
				t.Fatal(err)
			}
		}
		c.write(young, "", 0o600)
		m.clean(c.path("none"), c.path("ca.pem"))
		want := append(slices.Clone(others), young)
		slices.Sort(want)
		if names := c.names(); !slices.Equal(names, want) {
			t.Errorf("the directory has %q, want %q", names, want)
		}
	})
}

// commandLengths notes the longest command of a machine with Windows, as its shell gets it.
type commandLengths struct {
	connector.Connector
	longest int
}

func (c *commandLengths) ExecuteCommand(cmd string) (string, error) {
	c.longest = max(c.longest, len(connector.PowerShellCommand(cmd)))
	return "", nil
}

func TestRemoteFiles_WindowsLength(t *testing.T) {
	c := &commandLengths{Connector: connector.NewFakeConnector()}
	m := remoteFiles{c, true}
	dir := `C:\Program Files\` + strings.Repeat("d", 100) + `\`
	paths := []string{dir + "ca.pem", dir + "client.pem", dir + "client-key.pem"}
	if err := m.keep(paths...); err != nil {
		t.Fatal(err)
	}
	m.clean(paths...)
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
