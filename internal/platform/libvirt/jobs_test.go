// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseJobType(t *testing.T) {
	for in, want := range map[string]string{
		"Job type:         Unbounded\nOperation:        Outgoing migration\n": "Unbounded",
		"Job type:         None\n": "None",
		"":                         "",
	} {
		if got := parseJobType(in); got != want {
			t.Errorf("parseJobType(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseStateReason(t *testing.T) {
	for in, want := range map[string][2]string{
		"paused (migrating)\n": {"paused", "migrating"},
		"running (booted)\n":   {"running", "booted"},
		"shut off\n":           {"shut off", ""},
	} {
		if s, r := parseStateReason(in); s != want[0] || r != want[1] {
			t.Errorf("parseStateReason(%q) = %q, %q; want %q", in, s, r, want)
		}
	}
}

// virshConn answers the virsh calls of MigrationsRunning from tables.
type virshConn struct {
	fakeConn
	domains []string
	jobs    map[string]string
	states  map[string]string
	cmds    []string
	// inactive are the defined domains that do not run: list --all names
	// them, list --name does not, and domjobinfo fails on them as on real
	// libvirt ("domain is not running").
	inactive []string
	// stopped are domains that turn inactive after the list: listed, but
	// domjobinfo fails and domstate answers "shut off".
	stopped []string
	// failList, failJob and failState make the call fail (a timeout too).
	failList, failJob, failState bool
}

var errNotRunning = errors.New("error: Requested operation is not valid: domain is not running")

func (c *virshConn) inactiveDomain(cmd string) bool {
	for _, d := range slices.Concat(c.inactive, c.stopped) {
		if strings.HasSuffix(cmd, "'"+d+"'") {
			return true
		}
	}
	return false
}

func (c *virshConn) ExecuteCommand(cmd string) (string, error) {
	c.cmds = append(c.cmds, cmd)
	switch {
	case strings.Contains(cmd, " list --all --name"):
		if c.failList {
			return "", fmt.Errorf("exit status 124")
		}
		return strings.Join(slices.Concat(c.domains, c.stopped, c.inactive), "\n") + "\n\n", nil
	case strings.Contains(cmd, " list --name"):
		if c.failList {
			return "", fmt.Errorf("exit status 124")
		}
		return strings.Join(slices.Concat(c.domains, c.stopped), "\n") + "\n\n", nil
	case strings.Contains(cmd, " domjobinfo "):
		if c.inactiveDomain(cmd) {
			return "", errNotRunning
		}
		if c.failJob {
			return "", fmt.Errorf("exit status 124")
		}
		for d, j := range c.jobs {
			if strings.HasSuffix(cmd, "'"+d+"'") {
				return "Job type:         " + j + "\n", nil
			}
		}
	case strings.Contains(cmd, " domstate --reason "):
		if c.failState {
			return "", fmt.Errorf("exit status 124")
		}
		if c.inactiveDomain(cmd) {
			return "shut off (unknown)\n", nil
		}
		for d, s := range c.states {
			if strings.HasSuffix(cmd, "'"+d+"'") {
				return s + "\n", nil
			}
		}
	}
	return "", fmt.Errorf("unexpected %q", cmd)
}

func TestMigrationsRunning(t *testing.T) {
	c := &virshConn{
		domains: []string{"a", "b", "c", "d"},
		jobs:    map[string]string{"a": "Unbounded", "b": "None", "c": "None", "d": "None"},
		states:  map[string]string{"a": "running (booted)", "b": "paused (migrating)", "c": "running (booted)", "d": "running (migrated)"},
	}
	got, unknown := MigrationsRunning(c)
	if unknown || !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("got %v, %t; want [a b]", got, unknown)
	}
	for _, cmd := range c.cmds {
		if strings.Contains(cmd, "domjobabort") || strings.Contains(cmd, "migrate-setmaxdowntime") {
			t.Errorf("a command that touches a migration: %s", cmd)
		}
		if !strings.HasPrefix(cmd, "timeout 20 virsh ") {
			t.Errorf("a call without the 20 s timeout: %s", cmd)
		}
	}
	got, unknown = MigrationsRunning(&virshConn{})
	if unknown || len(got) != 0 {
		t.Fatalf("no domains: %v, %t", got, unknown)
	}
}

func TestStateBusy(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"paused (migrating)", true},
		{"paused (post-copy)", true},
		{"running (post-copy)", true},
		{"running (migrated)", false},
		{"paused (post-copy failed)", false},
		{"running (booted)", false},
		{"shut off (shutdown)", false},
	} {
		if s, r := parseStateReason(tc.in); stateBusy(s, r) != tc.want {
			t.Errorf("stateBusy(%q) = %t", tc.in, !tc.want)
		}
	}
}

// What cannot be asked is not idle; a failed list is "unknown".
func TestMigrationsRunningUnknown(t *testing.T) {
	base := func() *virshConn {
		return &virshConn{
			domains: []string{"a"},
			jobs:    map[string]string{"a": "None"},
			states:  map[string]string{"a": "running (booted)"},
		}
	}
	c := base()
	c.failList = true
	if got, unknown := MigrationsRunning(c); !unknown || len(got) != 0 {
		t.Fatalf("list fails: %v, %t", got, unknown)
	}
	c = base()
	c.failJob = true
	if got, unknown := MigrationsRunning(c); unknown || !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("domjobinfo fails: %v, %t", got, unknown)
	}
	c = base()
	c.failState = true
	if got, unknown := MigrationsRunning(c); unknown || !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("domstate fails: %v, %t", got, unknown)
	}
	old := CheckDeadline
	defer func() { CheckDeadline = old }()
	CheckDeadline = -time.Second
	if got, unknown := MigrationsRunning(base()); !unknown || len(got) != 0 {
		t.Fatalf("deadline: %v, %t", got, unknown)
	}
}

// C1: a defined domain that does not run (a template, the source copy left
// after a migration) is not asked and is not busy, although domjobinfo
// fails on it. An active domain whose domjobinfo fails stays busy; a
// domain that turned inactive between the list and the query is not busy
// once domstate says it is shut off.
func TestMigrationsRunningInactiveDomains(t *testing.T) {
	c := &virshConn{
		domains:  []string{"a"},
		jobs:     map[string]string{"a": "None"},
		states:   map[string]string{"a": "running (booted)"},
		inactive: []string{"template", "vm-left"},
	}
	if got, unknown := MigrationsRunning(c); unknown || len(got) != 0 {
		t.Fatalf("shut-off domains: %v, %t", got, unknown)
	}
	for _, cmd := range c.cmds {
		if strings.Contains(cmd, "'template'") || strings.Contains(cmd, "'vm-left'") {
			t.Errorf("an inactive domain was asked: %s", cmd)
		}
	}

	// domjobinfo fails on an active (paused) domain, as on the destination
	// of an incoming migration: busy (ruling R6).
	c = &virshConn{domains: []string{"a"}, states: map[string]string{"a": "paused (migrating)"}}
	if got, unknown := MigrationsRunning(c); unknown || !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("active domain, domjobinfo fails: %v, %t", got, unknown)
	}
	c = &virshConn{domains: []string{"a"}, states: map[string]string{"a": "running (booted)"}}
	if got, unknown := MigrationsRunning(c); unknown || !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("running domain, domjobinfo fails: %v, %t", got, unknown)
	}

	c = &virshConn{stopped: []string{"gone"}, inactive: []string{"template"}}
	if got, unknown := MigrationsRunning(c); unknown || len(got) != 0 {
		t.Fatalf("turned inactive mid-check: %v, %t", got, unknown)
	}

	// Without the state the domain cannot be cleared.
	c = &virshConn{stopped: []string{"gone"}, failState: true}
	if got, unknown := MigrationsRunning(c); unknown || !reflect.DeepEqual(got, []string{"gone"}) {
		t.Fatalf("domjobinfo and domstate fail: %v, %t", got, unknown)
	}
}
