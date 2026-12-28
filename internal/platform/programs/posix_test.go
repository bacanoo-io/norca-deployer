// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package programs

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// shellConn is this machine as a node whose sh is a given shell.
type shellConn struct {
	*connector.LocalConnector
	argv []string
}

func (c *shellConn) ExecuteCommand(cmd string) (string, error) {
	argv := append(slices.Clone(c.argv), "-c", cmd)
	out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%w (output: %s)", err, out)
	}
	return string(out), nil
}

// eachShell runs a test with every shell of this machine that can be the sh
// of a node. NORCA_TEST_BUSYBOX names a busybox that is not on the PATH.
func eachShell(t *testing.T, fn func(t *testing.T, c *shellConn)) {
	busybox := os.Getenv("NORCA_TEST_BUSYBOX")
	if busybox == "" {
		busybox = "busybox"
	}
	found := false
	for _, argv := range [][]string{{"dash"}, {busybox, "sh"}, {"bash", "--posix"}} {
		if _, err := exec.LookPath(argv[0]); err != nil {
			continue
		}
		found = true
		t.Run(filepath.Base(argv[0]), func(t *testing.T) {
			fn(t, &shellConn{LocalConnector: connector.NewLocalConnector(t.Context()), argv: argv})
		})
	}
	if !found {
		t.Skip("no shell")
	}
}

// The walk over the links gives what the system gives, for paths that need
// quotes too.
func TestRealDir_LikeTheSystem(t *testing.T) {
	eachShell(t, func(t *testing.T, c *shellConn) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		odd := base + "/a b'c $(touch x) *"
		for _, d := range []string{base + "/real/deep", odd} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for name, to := range map[string]string{
			"absolute": base + "/real", "relative": "real/deep", "up": "real/deep/../../real", "chain": "relative", "odd": odd,
			"slashes": base + "//real/", "round": "round",
		} {
			if err := os.Symlink(to, base+"/"+name); err != nil {
				t.Fatal(err)
			}
		}
		n := &node{ctx: t.Context(), conn: c, out: io.Discard}
		for _, p := range []string{"absolute", "absolute/deep", "relative", "relative/..", "up/deep", "chain", "odd", "slashes/deep", "./real//deep/", "."} {
			want, err := filepath.EvalSymlinks(base + "/" + p)
			if err != nil {
				t.Fatal(err)
			}
			out, err := n.run("test", n.call("real_dir", "other", base+"/"+p))
			if got := answers(out, "other"); err != nil || len(got) != 1 || got[0] != want {
				t.Errorf("%s: got %q, %v, want %s", p, got, err, want)
			}
		}
		out, err := n.run("test", n.call("real_dir", "other", base+"/chain/new/dir"), n.call("real_dir", "other", "/"))
		if got := answers(out, "other"); err != nil || !slices.Equal(got, []string{base + "/real/deep/new/dir", "/"}) {
			t.Errorf("got %q, %v", got, err)
		}
		if _, err := n.run("test", n.call("real_dir", "other", base+"/round/x")); err == nil || !strings.Contains(err.Error(), "too many links") {
			t.Errorf("a link to itself: %v", err)
		}
	})
}

// The whole of Sync on this machine: NORCA_TEST_PROGRAMS=1 in a container as
// root. It writes below /srv and the record of the deployer.
func TestSyncOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_PROGRAMS") != "1" {
		t.Skip("NORCA_TEST_PROGRAMS is not set (a container as root)")
	}
	eachShell(t, func(t *testing.T, c *shellConn) {
		const base = "/srv/norca programs'test"
		reset := func(t *testing.T) {
			t.Helper()
			for _, d := range []string{base, filepath.Dir(RecordPath)} {
				if err := os.RemoveAll(d); err != nil {
					t.Fatal(err)
				}
			}
		}
		reset(t)
		t.Cleanup(func() { reset(t) })
		files := t.TempDir()
		var log bytes.Buffer
		spec := Spec{Host: "here", Dir: base + "/deep/programs", Others: []string{base + "/apps"}, Out: &log}
		dir := spec.Dir
		sync := func(t *testing.T, want ...string) {
			t.Helper()
			changed, err := Sync(t.Context(), c, spec)
			if err != nil || !slices.Equal(changed, want) {
				t.Fatalf("changed %v, %v, want %v\n%s", changed, err, want, &log)
			}
		}
		run := func(t *testing.T, name string) string {
			t.Helper()
			out, err := exec.Command(filepath.Join(dir, name)).CombinedOutput()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(out))
		}
		rights := func(t *testing.T, p string) {
			t.Helper()
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			st := fi.Sys().(*syscall.Stat_t)
			if fi.Mode().Perm() != 0o755 || st.Uid != 0 || st.Gid != 0 {
				t.Errorf("%s: %v, owner %d:%d", p, fi.Mode(), st.Uid, st.Gid)
			}
		}

		spec.Programs = []Program{programFile(t, files, "one", "#!/bin/sh\necho 1\n"), programFile(t, files, "two", "#!/bin/sh\necho 2\n")}
		sync(t, "one", "two")
		for _, p := range []string{base, base + "/deep", dir, dir + "/one", dir + "/two"} {
			rights(t, p)
		}
		if run(t, "one") != "1" || run(t, "two") != "2" {
			t.Error("the programs do not run")
		}
		if fi, err := os.Stat(RecordPath); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("the record: %v, %v", fi, err)
		}
		sync(t)

		// Rights that somebody changed come back, with the content.
		for _, change := range []func() error{
			func() error { return os.Chmod(dir+"/one", 0o777) },
			func() error { return os.Chown(dir+"/one", 1000, 1000) },
			func() error { return os.WriteFile(dir+"/one", []byte("other"), 0o600) },
			func() error { return os.Remove(dir + "/one") },
		} {
			if err := change(); err != nil {
				t.Fatal(err)
			}
			sync(t, "one")
			rights(t, dir+"/one")
			sync(t)
		}

		// A program that runs is replaced and goes on.
		sleeper, err := exec.LookPath("sleep")
		if err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(sleeper)
		if err != nil {
			t.Fatal(err)
		}
		name := "one"
		if target, err := filepath.EvalSymlinks(sleeper); err == nil && filepath.Base(target) != "sleep" {
			name = "sleep" // a busybox goes by its name
		}
		before := slices.Clone(spec.Programs)
		spec.Programs = []Program{programFile(t, files, name, string(content)), before[1]}
		if name == "one" {
			sync(t, "one")
		} else {
			sync(t, "sleep", "one")
		}
		running := exec.Command(dir+"/"+name, "60")
		if err := running.Start(); err != nil {
			t.Fatal(err)
		}
		spec.Programs[0] = programFile(t, files, name, "#!/bin/sh\necho 1b\n")
		sync(t, name)
		if run(t, name) != "1b" {
			t.Error("the running program was not replaced")
		}
		if err := running.Process.Signal(syscall.Signal(0)); err != nil {
			t.Errorf("the running program ended: %v", err)
		}
		_ = running.Process.Kill()
		_ = running.Wait()

		// What a broken upload left goes with the next one.
		for _, f := range []string{".two.norca-new", ".two.norca-new.norca-tmp-12"} {
			if err := os.WriteFile(dir+"/"+f, []byte("cut"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		spec.Programs[1] = programFile(t, files, "two", "#!/bin/sh\necho 2b\n")
		sync(t, "two")
		if left, _ := filepath.Glob(dir + "/.*"); len(left) != 0 {
			t.Errorf("left: %v", left)
		}

		// A file of somebody else stays, and so does its directory.
		if err := os.WriteFile(dir+"/mine", []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
		spec.Programs = append(spec.Programs, programFile(t, files, "mine", "x"))
		if _, err := Sync(t.Context(), c, spec); err == nil || !strings.Contains(err.Error(), "did not put it there") {
			t.Errorf("a foreign file: %v", err)
		}
		spec.Programs = spec.Programs[:2]
		if err := Remove(t.Context(), c, false); err != nil {
			t.Fatal(err)
		}
		if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "mine" {
			t.Errorf("after Remove: %v", left)
		}
		if _, err := os.Stat(RecordPath); !os.IsNotExist(err) {
			t.Errorf("the record is left: %v", err)
		}
	})
}

// The directory of the programs on this machine, as TestSyncOnThisSystem:
// whose it is, and what a cut upload leaves in it.
func TestDirectoryOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_PROGRAMS") != "1" {
		t.Skip("NORCA_TEST_PROGRAMS is not set (a container as root)")
	}
	const base = "/srv/norca-programs-dir"
	const dir = base + "/programs"
	eachShell(t, func(t *testing.T, c *shellConn) {
		start := func(t *testing.T, set string) (spec Spec, begun *int) {
			clean := func() { _ = os.RemoveAll(base); _ = os.RemoveAll(filepath.Dir(RecordPath)) }
			clean()
			t.Cleanup(clean)
			if out, err := exec.Command("sh", "-c", "umask 022 && mkdir "+base+" && cd "+base+" && "+set).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			begun = new(int)
			return Spec{Host: "here", Dir: dir, Out: io.Discard, Programs: []Program{programFile(t, t.TempDir(), "one", "1")},
				Begin: func() error { *begun++; return nil }}, begun
		}
		sync := func(t *testing.T, spec Spec) {
			t.Helper()
			if _, err := Sync(t.Context(), c, spec); err != nil {
				t.Fatal(err)
			}
		}
		for _, tt := range []struct {
			name, set string
			kept      bool
		}{
			{"made by the deployer", ":", false},
			{"there before", "mkdir -m 700 programs", true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				for _, end := range []string{"without programs", "decommission"} {
					spec, _ := start(t, tt.set)
					sync(t, spec)
					fi, err := os.Stat(dir)
					if err != nil || fi.Mode().Perm() != 0o755 {
						t.Fatalf("%v, %v", fi, err)
					}
					if spec.Programs = nil; end == "decommission" {
						err = Remove(t.Context(), c, false)
					} else {
						_, err = Sync(t.Context(), c, spec)
					}
					if err != nil {
						t.Fatal(err)
					}
					left, err := os.ReadDir(dir)
					if (err == nil) != tt.kept || len(left) != 0 {
						t.Errorf("%s: %v, %v", end, left, err)
					}
				}
			})
		}
		t.Run("a parent with setgid", func(t *testing.T) {
			spec, begun := start(t, "chmod 2755 .")
			for range 3 {
				sync(t, spec)
			}
			if *begun != 1 {
				t.Errorf("%d runs changed the node", *begun)
			}
		})
		t.Run("a cut upload", func(t *testing.T) {
			spec, _ := start(t, ":")
			sync(t, spec)
			// The run that brought two broke: the record has the name, and
			// the directory a part of the file.
			rec := `{"programs": [{"name": "one", "dir": "` + dir + `"}, {"name": "two", "dir": "` + dir + `"}], "made_dirs": ["` + dir + `"]}`
			if err := os.WriteFile(RecordPath, []byte(rec), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir+"/.two.norca-new.norca-tmp-12", []byte("cut"), 0o600); err != nil {
				t.Fatal(err)
			}
			sync(t, spec)
			if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "one" {
				t.Errorf("the directory has %v", left)
			}
		})
		t.Run("a directory that came meanwhile", func(t *testing.T) {
			// make_dir takes one that is there only when it is root's own.
			for _, set := range []string{"mkdir -m 777 programs", "mkdir programs && chown 1000 programs", "mkdir other && ln -s other programs"} {
				start(t, set)
				before := listing(t, base)
				n := &node{ctx: t.Context(), conn: c, out: io.Discard}
				if _, err := n.run("test", n.call("make_dir", dir)); err == nil {
					t.Errorf("%s: accepted", set)
				}
				if after := listing(t, base); after != before {
					t.Errorf("%s: changed\n%s\n%s", set, before, after)
				}
			}
		})
	})
}

// The test of the directory on this machine, as TestSyncOnThisSystem.
func TestRefusedOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_PROGRAMS") != "1" {
		t.Skip("NORCA_TEST_PROGRAMS is not set (a container as root)")
	}
	const base = "/srv/norca-programs-refused"
	for _, tt := range []struct {
		name, set, dir, want string
	}{
		{"a link to /usr/local", "ln -s /usr/local programs", "", "/usr/local"},
		{"a link over a link", "ln -s /usr/local/lib two && ln -s two programs", "", "/usr/local/lib"},
		{"a relative link", "ln -s ../../usr/local programs", "", "/usr/local"},
		{"a new directory behind a link", "ln -s /etc parent", "parent/new", "/etc/new"},
		{"a parent that others can write", "mkdir -m 777 parent", "parent/programs", "has the mode 777"},
		{"a parent with the sticky bit", "mkdir parent && chmod 1777 parent", "parent/programs", "has the mode 1777"},
		{"a parent that a group can write", "mkdir -m 775 parent", "parent/programs", "has the mode 775"},
		{"a parent of a user", "mkdir -p parent/programs && chown 1000 parent", "parent/programs", "belongs to the user 1000"},
		{"the directory of a user", "mkdir programs && chown 1000 programs", "", "belongs to the user 1000"},
		{"a link in the directory of a user", "mkdir parent own && ln -s \"$PWD/own\" parent/programs && chown -h 1000 parent", "parent/programs", "belongs to the user 1000"},
		{"a file", "echo x >programs", "", "is no directory"},
		{"the applications behind a link", "mkdir programs && ln -s programs apps", "", "another use"},
		{"a link to the applications", "mkdir -p apps/x && ln -s apps/x programs", "", "another use"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eachShell(t, func(t *testing.T, c *shellConn) {
				clean := func() { _ = os.RemoveAll(base) }
				clean()
				t.Cleanup(clean)
				path := "programs"
				if tt.dir != "" {
					path = tt.dir
				}
				set := "umask 022 && mkdir " + base + " && cd " + base + " && " + tt.set
				if out, err := exec.Command("sh", "-c", set).CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				before := listing(t, base, "/usr/local", "/etc")
				_, err := Sync(t.Context(), c, Spec{Host: "here", Dir: base + "/" + path, Others: []string{base + "/apps"}, Out: io.Discard,
					Programs: []Program{programFile(t, t.TempDir(), "one", "1")}, Begin: func() error { t.Error("the change began"); return nil }})
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("got %v, want an error with %q", err, tt.want)
				}
				if after := listing(t, base, "/usr/local", "/etc"); after != before {
					t.Error("something was written")
				}
			})
		})
	}
}

func listing(t *testing.T, dirs ...string) string {
	t.Helper()
	out, err := exec.Command("ls", append([]string{"-laR"}, dirs...)...).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
