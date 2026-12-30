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

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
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
