// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// directoryAnswer is what a node says about a path. Each word of places is the place of a line of
// fstab, or a mount of now with "=ro" or "=rw".
func directoryAnswer(places, at, real, directory, writable string) string {
	b := strings.Builder{}
	b.WriteString("mount rw /\n")
	for p := range strings.FieldsSeq(places) {
		if place, how, ok := strings.Cut(p, "="); ok {
			b.WriteString("mount " + how + " " + place + "\n")
		} else {
			b.WriteString("fstab " + p + "\n")
		}
	}
	b.WriteString("at " + at + "\nreal " + real + "\ndirectory " + directory + "\nwritable " + writable + "\nnorca-end\n")
	return b.String()
}

// What is said of the path of a directory destination. A path that Norca makes itself is no
// warning, and a disk that is not mounted is one, also when its empty directory is there.
func TestCheckDirectory(t *testing.T) {
	const (
		nas      = " / none /mnt/nas/ "
		mounted  = " /mnt/nas=rw "
		readOnly = " /mnt/nas=ro "
		first    = "is not there yet. Norca makes it with the first backup"
	)
	for _, tc := range []struct {
		name, path, answer string
		err                error
		platform           string
		warning, remark    string // a part of them
	}{
		{name: "there", path: "/srv/b", answer: directoryAnswer("", "/srv/b", "/srv/b", "yes", "yes")},
		{name: "a slash at the end", path: "/srv/b/", answer: directoryAnswer("", "/srv/b", "/srv/b", "yes", "yes")},
		{name: "not there", path: "/srv/a/b", answer: directoryAnswer("", "/srv", "/srv", "yes", "yes"), remark: "/srv/a/b " + first},
		{name: "the parent takes nothing", path: "/srv/a/b", answer: directoryAnswer("", "/srv", "/srv", "yes", "no"), warning: "the agent cannot write in /srv"},
		{name: "it takes nothing", path: "/srv", answer: directoryAnswer("", "/srv", "/srv", "yes", "no"), warning: "the agent cannot write in /srv"},
		{name: "a file", path: "/srv/b", answer: directoryAnswer("", "/srv/b", "/srv/b", "no", "yes"), warning: "/srv/b is no directory"},
		{name: "a file above", path: "/srv/a/b", answer: directoryAnswer("", "/srv/a", "/srv/a", "no", "yes"), warning: "/srv/a is no directory"},
		{name: "mounted", path: "/mnt/nas/b", answer: directoryAnswer(nas+mounted, "/mnt/nas", "/mnt/nas", "yes", "yes"), remark: "/mnt/nas/b " + first},
		{name: "not mounted", path: "/mnt/nas/b", answer: directoryAnswer(nas, "/mnt/nas", "/mnt/nas", "yes", "yes"), warning: "/etc/fstab has a mount at /mnt/nas, which is not mounted"},
		{name: "not mounted, with its directory", path: "/mnt/nas", answer: directoryAnswer(nas, "/mnt/nas", "/mnt/nas", "yes", "yes"), warning: "/etc/fstab has a mount at /mnt/nas, which is not mounted"},
		{name: "not mounted, without its directory", path: "/mnt/nas/b", answer: directoryAnswer(nas, "/mnt", "/mnt", "yes", "yes"), warning: "/etc/fstab has a mount at /mnt/nas, which is not mounted"},
		{name: "another mount with the same start", path: "/mnt/nas2/b", answer: directoryAnswer(nas, "/mnt", "/mnt", "yes", "yes"), remark: "/mnt/nas2/b " + first},
		{name: "a mount below one that is not", path: "/mnt/nas/b", answer: directoryAnswer("/mnt"+mounted, "/mnt/nas", "/mnt/nas", "yes", "yes"), remark: first},
		{name: "a mount in one that is", path: "/mnt/nas/b", answer: directoryAnswer(nas+"/mnt=rw", "/mnt", "/mnt", "yes", "yes"), warning: "a mount at /mnt/nas,"},
		{name: "through a link", path: "/backup/b", answer: directoryAnswer(nas, "/backup", "/mnt/nas/x", "yes", "yes"), warning: "a mount at /mnt/nas,"},
		{name: "a name with a space", path: "/mnt/my nas/b", answer: directoryAnswer(`/mnt/my\040nas`, "/mnt", "/mnt", "yes", "yes"), warning: "a mount at /mnt/my nas,"},
		{name: "a name with a space, mounted", path: "/mnt/my nas/b", answer: directoryAnswer(`/mnt/my\040nas /mnt/my\040nas=rw`, "/mnt/my nas", "/mnt/my nas", "yes", "yes"), remark: first},
		{name: "mounted for reading", path: "/mnt/nas/b", answer: directoryAnswer(nas+readOnly, "/mnt/nas", "/mnt/nas", "yes", "yes"), warning: "the agent cannot write in /mnt/nas"},
		{name: "mounted for reading, before the one above", path: "/mnt/nas/b", answer: directoryAnswer(readOnly+"/mnt=rw", "/mnt/nas", "/mnt/nas", "yes", "yes"), warning: "the agent cannot write in /mnt/nas"},
		{name: "a cut answer", path: "/srv/b", answer: "at /srv\nreal /srv\ndirectory yes\n", warning: "the path /srv/b was not checked"},
		{name: "an error", path: "/srv/b", err: errors.New("exit status 1 (output: FindMe)"), warning: "the path /srv/b was not checked: exit status 1"},
		{name: "a file server that hangs", path: "/srv/b", answer: "fstab /srv\nlate\n", warning: "the path /srv/b was not checked: no answer within 10s"},

		{name: "Windows, there", platform: "windows", path: `D:\b`, answer: "at D:\\b\r\ndirectory yes\r\nwritable yes\r\nnorca-end\r\n"},
		{name: "Windows, not there", platform: "windows", path: `D:\a\b`, answer: "at D:\\\r\ndirectory yes\r\nwritable yes\r\nnorca-end\r\n", remark: `D:\a\b ` + first},
		{name: "Windows, a slash", platform: "windows", path: `D:/b/`, answer: "at D:\\b\r\ndirectory yes\r\nwritable yes\r\nnorca-end\r\n"},
		{name: "Windows, no right", platform: "windows", path: `D:\a\b`, answer: "at D:\\a\r\ndirectory yes\r\nwritable no\r\nnorca-end\r\n", warning: `the agent cannot write in D:\a`},
		{name: "Windows, no drive", platform: "windows", path: `X:\b`, answer: "at \r\ndirectory no\r\nwritable no\r\nnorca-end\r\n", warning: `the drive of X:\b is not there`},
		{name: "a share", platform: "windows", path: `\\nas\b\c`, answer: "at \\\\nas\\b\\c\r\ndirectory yes\r\nwritable no\r\nnorca-end\r\n"},
		{name: "a share, not there", platform: "windows", path: `\\nas\b\c`, answer: "at \r\ndirectory no\r\nwritable no\r\nnorca-end\r\n", warning: `the share of \\nas\b\c was not reached`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := connector.NewFakeConnector()
			conn.Handler = func(string) (string, error, bool) { return tc.answer, tc.err, true }
			node := &config.NodeConfig{Host: "10.0.0.1", Platform: tc.platform}
			warning, remark := checkDirectory(&target{node: node, conn: conn, paths: storage.ResolveNodePaths(node, &config.DeploymentPlan{})}, tc.path)
			if (warning == "") != (tc.warning == "") || strings.Contains(warning, "FindMe") || !strings.Contains(warning, tc.warning) {
				t.Errorf("the warning is %q, want %q", warning, tc.warning)
			}
			if (remark == "") != (tc.remark == "") || !strings.Contains(remark, tc.remark) {
				t.Errorf("the remark is %q, want %q", remark, tc.remark)
			}
		})
	}
}

// The question, as the shell of a node runs it. It changes nothing.
func TestDirectoryQuestion(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		dir := filepath.Join(t.TempDir(), "it's a disk")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(dir, "file"), "x")
		writeTestFile(t, filepath.Join(dir, "fstab"), "# a comment\n\n//nas/a /mnt/my\\040nas cifs password=FindMe 0 0\n\tb\t/last nfs") // without a last line break
		writeTestFile(t, filepath.Join(dir, "mountinfo"), "21 1 8:1 / / rw,relatime shared:1 - ext4 a rw\n22 21 8:1 / /a ro - ext4 a rw\n23 21 8:1 /ro /b rw - cifs //nas/ro password=FindMe,ro\n")
		base := shelltest.Path(dir)
		closed := base + "/closed"
		if runtime.GOOS == "windows" {
			closed = "/proc" // the shell of Git for Windows says that nobody writes there
		} else if err := os.Mkdir(filepath.Join(dir, "closed"), 0o500); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && os.Geteuid() == 0 {
			t.Skip("root can write everywhere")
		}
		before, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ path, at, directory, writable string }{
			{base, base, "yes", "yes"},
			{base + "/a/b c", base, "yes", "yes"},
			{base + "/file", base + "/file", "no", "yes"},
			{base + "/file/b", base + "/file", "no", "yes"},
			{closed + "/b", closed, "yes", "no"},
			{"/not-there/b", "/", "yes", ""},
		} {
			script := strings.NewReplacer("/etc/fstab", `"$HERE/fstab"`, "/proc/self/mountinfo", `"$HERE/mountinfo"`).Replace(directoryQuestion(tc.path))
			out, err := shelltest.Run(t, shell, "", "HERE="+connector.ShellQuote(base)+"; export HERE\n"+script)
			if err != nil {
				t.Fatalf("%s: %v\n%s", tc.path, err, out)
			}
			for _, want := range []string{"mount rw /\nmount ro /a\nmount ro /b\nfstab /mnt/my\\040nas\nfstab /last\nat ", "\nat " + tc.at + "\nreal ", "\ndirectory " + tc.directory + "\nwritable " + tc.writable} {
				if !strings.Contains(out, want) {
					t.Errorf("%s: the answer lacks %q:\n%s", tc.path, want, out)
				}
			}
			if strings.Contains(out, "FindMe") {
				t.Errorf("%s: a password leaves the server:\n%s", tc.path, out)
			}
			if !strings.HasSuffix(out, "\nnorca-end\n") {
				t.Errorf("%s: the answer has no end:\n%s", tc.path, out)
			}
		}
		if after, err := os.ReadDir(dir); err != nil || len(after) != len(before) {
			t.Errorf("the question changed the directory: %v, %v", after, err)
		}
	})
}

// A file server that is down ends the question, and the shell says so.
func TestDirectoryQuestion_Late(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for _, tc := range []struct{ body, want string }{{"kill -9 $$", "late\n"}, {"exit 3", ""}} {
			out, err := shelltest.Run(t, shell, shelltest.Commands(t, map[string]string{"timeout": tc.body}), directoryQuestion("/srv"))
			if !strings.HasSuffix(out, tc.want) || (err == nil) != (tc.want != "") {
				t.Errorf("%s: got %q, %v", tc.body, out, err)
			}
		}
	})
}

// Some processes that wait for a disk cannot be ended. The apply goes on without the answer.
func TestCheckDirectory_NoEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		end := make(chan struct{})
		conn := connector.NewFakeConnector()
		conn.Handler = func(string) (string, error, bool) { <-end; return "", nil, true }
		node := &config.NodeConfig{Host: "10.0.0.1"}
		start := time.Now()
		warning, _ := checkDirectory(&target{node: node, conn: conn, paths: storage.ResolveNodePaths(node, &config.DeploymentPlan{})}, "/srv")
		if took := time.Since(start); !strings.Contains(warning, "no answer within 10s") || took != directoryPatience {
			t.Errorf("after %s: %q", took, warning)
		}
		close(end)
	})
}

func writeTestFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A path that Norca makes itself is one line of plan, and apply says nothing about it. What
// stops the backups is a warning of both.
func TestBackupDirectoryCheck(t *testing.T) {
	c, _ := storeCluster(t)
	c.plan.Backup.Destination = config.BackupDestinationConfig{Name: "nas", Type: "directory", Path: "/mnt/nas/b"}
	answer := directoryAnswer("", "/mnt", "/mnt", "yes", "yes")
	for _, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			return answer, nil, strings.Contains(cmd, "/proc/self/mountinfo")
		})
	}
	const remark = `backup destination "nas": the path /mnt/nas/b is not there yet. Norca makes it with the first backup (3 nodes: s1, s2, s3)`
	notes := func() Notes {
		t.Helper()
		r := c.runner()
		if _, err := r.Preview(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
		return r.Notes()
	}
	if n := notes(); !slices.Equal(n.Remarks, []string{remark}) || strings.Contains(strings.Join(n.Warnings, "\n"), "nas") {
		t.Errorf("plan: remarks %q, warnings %q", n.Remarks, n.Warnings)
	}
	if out, err := applyOnce(t, c.runner()); err != nil || strings.Contains(out, "backup destination") {
		t.Errorf("apply: %v\n%s", err, out)
	}
	for _, h := range c.hosts {
		h.fresh = false
	}

	answer = directoryAnswer("/mnt/nas", "/mnt", "/mnt", "yes", "yes")
	const mount = `backup destination "nas": /etc/fstab has a mount at /mnt/nas, which is not mounted`
	if n := notes(); len(n.Remarks) != 0 || !strings.Contains(strings.Join(n.Warnings, "\n"), mount) {
		t.Errorf("plan without the mount: remarks %q, warnings %q", n.Remarks, n.Warnings)
	}
	if out, err := applyOnce(t, c.runner()); err != nil || strings.Count(out, mount) != 3 {
		t.Errorf("apply without the mount: %v\n%s", err, out)
	}
}
