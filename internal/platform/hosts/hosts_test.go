// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package hosts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// runSh runs a POSIX script of the step with the helpers of the executor
// and reports whether it exited 0.
func runSh(t *testing.T, s step.Step, script string) bool {
	t.Helper()
	full := "set -eu\nlog() { :; }\nwarn() { :; }\ndie() { echo \"$*\" >&2; exit 1; }\n" + s.Functions + "\n" + script + "\n"
	cmd := exec.Command("sh", "-c", full)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			if len(out) > 0 {
				t.Logf("sh: %s", out)
			}
			return false
		}
		t.Fatal(err)
	}
	return true
}

// apply runs the step as the executor does: Apply when Check fails. It
// returns whether Apply ran.
func apply(t *testing.T, s step.Step) bool {
	t.Helper()
	if runSh(t, s, s.Check) {
		return false
	}
	if !runSh(t, s, s.Apply) {
		t.Fatalf("apply failed:\n%s", s.Apply)
	}
	if !runSh(t, s, s.Check) {
		t.Fatalf("check still fails after the apply")
	}
	return true
}

const section = "# BEGIN norca-deployer\n" +
	"# Managed by norca-deployer (the hosts section of the plan): an apply rewrites these lines.\n" +
	"10.0.0.1 server-1\n" +
	"10.0.5.20 db-1 db-1.example.internal\n" +
	"# END norca-deployer\n"

func TestSection(t *testing.T) {
	if got := Section([]string{"10.0.0.1 server-1", "10.0.5.20 db-1 db-1.example.internal"}); got != section {
		t.Fatalf("section:\n%s", got)
	}
	if got := Section(nil); got != "" {
		t.Fatalf("no lines: %q", got)
	}
}

func TestStepOnAFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the step is POSIX sh")
	}
	lines := []string{"10.0.0.1 server-1", "10.0.5.20 db-1 db-1.example.internal"}
	const base = "127.0.0.1 localhost\n::1 localhost\n"
	for name, tc := range map[string]struct {
		before, want string
		lines        []string
		changes      bool
	}{
		"appended to a file without it": {
			before: base, lines: lines, want: base + section, changes: true,
		},
		"a file without a last line break": {
			before: "127.0.0.1 localhost", lines: lines, want: "127.0.0.1 localhost\n" + section, changes: true,
		},
		"an old section replaced, the lines around it kept": {
			before: base + "# BEGIN norca-deployer\n10.0.0.7 old\n# END norca-deployer\n10.9.9.9 by-hand\n",
			lines:  lines, want: base + "10.9.9.9 by-hand\n" + section, changes: true,
		},
		"the same section changes nothing": {
			before: base + section, lines: lines, want: base + section,
		},
		"no lines remove the section": {
			before: base + section + "10.9.9.9 by-hand\n", want: base + "10.9.9.9 by-hand\n", changes: true,
		},
		"no lines and no section change nothing": {
			before: base, want: base,
		},
		"a missing file gets the section": {
			lines: lines, want: section, changes: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hosts")
			if tc.before != "" {
				if err := os.WriteFile(path, []byte(tc.before), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.Stat(path)
			s := stepFor(tc.lines, path)
			if got := apply(t, s); got != tc.changes {
				t.Fatalf("applied %t, want %t", got, tc.changes)
			}
			data, err := os.ReadFile(path)
			if err != nil && tc.want != "" {
				t.Fatal(err)
			}
			if string(data) != tc.want {
				t.Fatalf("file:\n%s\nwant:\n%s", data, tc.want)
			}
			// Written in place: the same file (a bind mount, the SELinux
			// label and the mode stay).
			if after, _ := os.Stat(path); before != nil && !os.SameFile(before, after) {
				t.Fatalf("the file was replaced, not written in place")
			}
			// A second run changes nothing.
			if apply(t, s) {
				t.Fatalf("the second run changed the file")
			}
		})
	}
}

// A file whose section lost its end line (edited by hand) is not
// rewritten: everything after the begin line would be taken as the
// section and lost, the administrator's own lines too (doc/errors.md 7.3).
func TestStepRefusesASectionWithoutItsEnd(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("the step is POSIX sh")
	}
	const before = "127.0.0.1 localhost\n# BEGIN norca-deployer\n10.0.0.7 old\n10.9.9.9 by-hand\n"
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	s := stepFor([]string{"10.0.0.1 server-1"}, path)
	if runSh(t, s, s.Apply) {
		t.Fatal("the apply of a section without its end line succeeded")
	}
	if data, _ := os.ReadFile(path); string(data) != before {
		t.Fatalf("the file changed:\n%s", data)
	}
}

func TestStepFunctionsArePOSIX(t *testing.T) {
	s := Step([]string{"10.0.0.1 server-1"})
	for _, bashism := range []string{"[[", "local ", "function ", "<<<", "$'"} {
		if strings.Contains(s.Functions+s.Check+s.Apply, bashism) {
			t.Errorf("the step uses %q", bashism)
		}
	}
	if !strings.Contains(s.Check+s.Apply, "'/etc/hosts'") {
		t.Errorf("the step does not name /etc/hosts:\n%s\n%s", s.Check, s.Apply)
	}
}
