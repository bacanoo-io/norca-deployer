// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// These tests need root, because root writes in the directory of a user here. No account of the
// machine is needed for the user.
const (
	otherUser = 1001
	rootsText = "a text that only root can read"
)

// twoUsers is a machine with a directory of a user, home/norca, and one of root, root.
type twoUsers struct {
	*shellConn
}

// newTwoUsers makes the machine in a directory of its own: the temporary ones of the tests are
// closed for the user. Everybody can write to the directory for uploads, as to /tmp.
func newTwoUsers(t *testing.T, shell []string) *twoUsers {
	c := &twoUsers{newShellConn(t, shell)}
	base, err := os.MkdirTemp(connector.CopyTempDir, "norca-users-")
	c.must(err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	base, err = filepath.EvalSymlinks(base)
	c.must(err)
	c.dir, c.uploads = filepath.Join(base, "machine"), filepath.Join(base, "tmp")
	c.at, c.temp = c.dir, c.uploads
	c.mkdir("home/norca", "root")
	c.must(os.Mkdir(c.uploads, 0o700))
	c.write("root/ca.pem", rootsText, 0o600)
	c.write("home/norca/ca.pem", "old", 0o644)
	for _, name := range []string{"home", "home/norca", "home/norca/ca.pem"} {
		c.must(os.Lchown(filepath.Join(c.dir, name), otherUser, otherUser))
	}
	for name, mode := range map[string]os.FileMode{base: 0o755, c.dir: 0o755, filepath.Join(c.dir, "root"): 0o755, c.uploads: 0o777 | os.ModeSticky,
		filepath.Join(c.dir, "home/norca/ca.pem"): 0o644} { // a umask could have taken some of it
		c.must(os.Chmod(name, mode))
	}
	if out, err := c.asUser("cd '" + c.dir + "/root' && cd '" + c.uploads + "'").CombinedOutput(); err != nil {
		list, _ := exec.CommandContext(t.Context(), "ls", "-ldn", "/", filepath.Dir(base), base, c.dir, "/bin/sh").CombinedOutput()
		t.Fatalf("the user cannot get to its directory: %v: %s\n%s", err, out, list)
	}
	return c
}

func (c *twoUsers) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

// asUser runs a script as the user.
func (c *twoUsers) asUser(script string) *exec.Cmd {
	cmd := exec.CommandContext(c.t.Context(), "sh", "-c", "umask 022\n"+script)
	cmd.Dir = filepath.Join(c.dir, "home")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: otherUser, Gid: otherUser}}
	return cmd
}

func (c *twoUsers) user(script string) {
	c.t.Helper()
	if out, err := c.asUser(script).CombinedOutput(); err != nil {
		c.t.Fatalf("%v: %s", err, out)
	}
}

// has compares the owner, the mode and the text of a file.
func (c *twoUsers) has(name string, owner uint32, mode os.FileMode, text string) {
	c.t.Helper()
	info, err := os.Lstat(filepath.Join(c.dir, name))
	if err != nil {
		c.t.Error(err)
		return
	}
	if got := info.Sys().(*syscall.Stat_t).Uid; got != owner || info.Mode() != mode {
		c.t.Errorf("%s has the owner %d and the mode %s, want %d and %s", name, got, info.Mode(), owner, mode)
	}
	c.want(name, text)
}

// roots says that the directory of root is as it was, and that the user got nothing of it.
func (c *twoUsers) roots() {
	c.t.Helper()
	c.has("root/ca.pem", 0, 0o600, rootsText)
	if entries, err := os.ReadDir(filepath.Join(c.dir, "root")); err != nil || len(entries) != 1 {
		c.t.Errorf("the directory of root has %v, %v", entries, err)
	}
	if found := c.with(rootsText); len(found) != 1 {
		c.t.Errorf("the text of root is in %q", found)
	}
}

func needsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("this test needs root")
	}
}

// The files belong to the user after a change, and so do the certificate and the key of the operator.
func TestSendCAFiles_OfAUser(t *testing.T) {
	needsRoot(t)
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for _, mode := range []os.FileMode{0o755, 0o775 | os.ModeSetgid} {
			testFilesOfAUser(t, shell, mode)
		}
	})
}

// testFilesOfAUser does it in a directory of the user with this mode.
func testFilesOfAUser(t *testing.T, shell []string, mode os.FileMode) {
	t.Run(mode.String(), func(t *testing.T) {
		c := newTwoUsers(t, shell)
		c.must(os.Chmod(filepath.Join(c.dir, "home/norca"), mode))
		c.user("mkdir sub && ln -s ../norca/ca.pem sub/ca.pem")
		m := c.files()
		f, err := m.look(c.path("home/sub/ca.pem"))
		if err != nil || f.path != c.path("home/norca/ca.pem") {
			t.Fatalf("a link of the user to a file of the user: got %+v, %v", f, err)
		}
		f.data = []byte("old")
		c.must(m.keep(f.path))
		c.must(m.replace(f, []byte("new"), f.mark()))
		p := &pairCopy{cert: remoteFile{path: c.path("home/norca/cli.pem")}, key: remoteFile{path: c.path("home/norca/cli-key.pem")}}
		c.must(m.writePair(p, f.path, []byte("cert"), []byte("key"), f.mark()))
		c.has("home/norca/ca.pem", otherUser, 0o644, "new")
		c.has("home/norca/ca.pem"+keptSuffix, otherUser, 0o644, "old")
		c.has("home/norca/cli.pem", otherUser, 0o644, "cert")
		c.has("home/norca/cli-key.pem", otherUser, 0o600, "key")
		if entries, err := os.ReadDir(filepath.Join(c.dir, "home/norca")); err != nil || len(entries) != 5 {
			t.Errorf("the directory has %v, %v", entries, err)
		}
		c.roots()
	})
}

// A link of the user to a file or a directory of root is refused by the look.
func TestSendCAFiles_LinkOfAUser(t *testing.T) {
	needsRoot(t)
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newTwoUsers(t, shell)
		root := shelltest.Path(filepath.Join(c.dir, "root"))
		c.user("ln -s '" + root + "' dir; ln -s '" + root + "/ca.pem' file; ln -s '" + root + "/new.pem' new; ln -s '" + root + "/ca.pem' norca/cli-key.pem")
		for _, name := range []string{"dir/ca.pem", "dir/new.pem", "file", "new", "norca/cli-key.pem"} {
			if f, err := c.files().look(c.path("home/" + name)); err == nil || !strings.Contains(err.Error(), "is a link") {
				t.Errorf("%s: got %+v, %v", name, f, err)
			}
		}
		c.roots()
	})
}

// exchange is what the user does all the time: each name leads to root for a moment. It also takes
// what it can read of the private directories.
const exchange = `
while [ ! -e "$root/../stop" ]; do
  for name in ca.pem cli.pem cli-key.pem ca.pem.before-send-ca cli-key.pem.before-send-ca ca.pem.send-ca-restart; do
    ln -sfn "$root/ca.pem" "norca/$name"
    ln -sfn "$root" "norca/$name"
    rm -f "norca/$name"
    echo mine >"norca/$name"
  done
  cat norca/*/*/* "$temp"/*/* >>stolen
  for dir in norca/*.norca-* "$temp"/*; do
    case $dir in *.x) continue ;; esac
    if [ -d "$dir" ] && [ ! -L "$dir" ]; then mv "$dir" "$dir.x" && ln -s "$root" "$dir"; fi
  done
  mv norca norca.real && ln -s "$root" norca && rm norca
  mv norca.real norca
done 2>/dev/null
for name in ca.pem cli.pem cli-key.pem; do rm -f "norca/$name" && echo mine >"norca/$name" || exit 1; done`

// The user exchanges the names while root works there. A run may fail, but nothing of root changes
// and the user gets nothing of it. When the user is done, a run works again.
func TestSendCAFiles_ExchangedByAUser(t *testing.T) {
	needsRoot(t)
	shelltest.Each(t, func(t *testing.T, shell []string) {
		c := newTwoUsers(t, shell)
		m := c.files()
		p := &pairCopy{cert: remoteFile{path: c.path("home/norca/cli.pem")}, key: remoteFile{path: c.path("home/norca/cli-key.pem")}, whole: true}
		run := func() error {
			f, err := m.look(c.path("home/norca/ca.pem"))
			if err != nil {
				return err
			}
			if f.there {
				if f.data, err = c.ReadFile(f.path); err != nil {
					return err
				}
				if len(f.data) > 200 { // each change makes it longer
					f.data = nil
				}
				err = m.keep(f.path)
			}
			return errors.Join(err, m.replace(f, append([]byte("new "), f.data...), f.mark()),
				m.writePair(p, f.path, []byte("cert"), []byte("key"), f.mark()))
		}
		cmd := c.asUser("root='" + filepath.Join(c.dir, "root") + "'; temp='" + c.uploads + "'" + exchange)
		c.must(cmd.Start())
		whole, rounds := 0, 0
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); rounds++ {
			if run() == nil {
				whole++
			}
			_, _ = m.clean(c.path("home/norca/ca.pem"), p.cert.path, p.key.path)
		}
		c.write("stop", "", 0o600)
		c.must(cmd.Wait())
		t.Logf("%d of %d runs worked", whole, rounds)
		c.roots()
		if data, err := os.ReadFile(filepath.Join(c.dir, "home/stolen")); err != nil || len(data) > 0 {
			t.Errorf("the user got %q, %v", data, err)
		}
		if err := run(); err != nil {
			t.Errorf("a run after the user is done: %v", err)
		}
		c.has("home/norca/cli-key.pem", otherUser, 0o600, "key")
		c.roots()
	})
}
