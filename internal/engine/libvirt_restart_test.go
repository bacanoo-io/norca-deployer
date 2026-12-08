// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// restartHost is a node with libvirt domains: it records the commands and
// holds the restart marker.
type restartHost struct {
	files   map[string][]byte
	cmds    []string
	domains map[string]string // domain -> "job|state"
	// listFail, jobFail, stateFail make the virsh call fail; units are the
	// outputs of systemctl is-active; restartFail fails the restart;
	// monolith answers that libvirtd.service is enabled.
	listFail, jobFail, stateFail, restartFail, monolith bool
	units                                               map[string]string
}

func (h *restartHost) ExecuteCommand(cmd string) (string, error) {
	h.cmds = append(h.cmds, cmd)
	fail := fmt.Errorf("exit status 124")
	switch {
	case strings.Contains(cmd, "systemctl is-enabled libvirtd.service"):
		if h.monolith {
			return "enabled\n", nil
		}
	case strings.HasPrefix(cmd, "systemctl is-active "):
		return h.units[strings.Trim(strings.Fields(cmd)[2], "'")], nil
	case strings.HasPrefix(cmd, "rc-service ") && strings.Contains(cmd, " status "):
		return h.units[strings.Trim(strings.Fields(cmd)[1], "'")], nil
	case strings.HasPrefix(cmd, "systemctl restart "), strings.HasPrefix(cmd, "rc-service ") && strings.HasSuffix(cmd, " restart"):
		if h.restartFail {
			return "boom", fmt.Errorf("exit status 1")
		}
	case strings.Contains(cmd, " list --all --name"), strings.Contains(cmd, " list --name"):
		if h.listFail {
			return "", fail
		}
		// Without --all virsh lists the active domains only.
		all := strings.Contains(cmd, "--all")
		var b strings.Builder
		for d, v := range h.domains {
			if _, state, _ := strings.Cut(v, "|"); all || !strings.HasPrefix(state, "shut off") {
				b.WriteString(d + "\n")
			}
		}
		return b.String(), nil
	case strings.Contains(cmd, " domjobinfo "), strings.Contains(cmd, " domstate --reason "):
		isJob := strings.Contains(cmd, "domjobinfo")
		if isJob && h.jobFail || !isJob && h.stateFail {
			return "", fail
		}
		for d, v := range h.domains {
			if strings.HasSuffix(cmd, "'"+d+"'") {
				job, state, _ := strings.Cut(v, "|")
				if isJob && strings.HasPrefix(state, "shut off") {
					// Real libvirt (9.0.0) on a domain that does not run.
					return "", fmt.Errorf("error: Requested operation is not valid: domain is not running")
				}
				if isJob {
					return "Job type:         " + job + "\n", nil
				}
				return state + "\n", nil
			}
		}
	case strings.HasPrefix(cmd, "rm -f "):
		delete(h.files, strings.Trim(strings.TrimPrefix(cmd, "rm -f "), "'"))
	}
	return "", nil
}
func (h *restartHost) CopyFile(r io.Reader, p string, _ os.FileMode) error {
	data, err := io.ReadAll(r)
	h.files[p] = data
	return err
}
func (h *restartHost) ReadFile(p string) ([]byte, error) {
	if d, ok := h.files[p]; ok {
		return d, nil
	}
	return nil, os.ErrNotExist
}
func (h *restartHost) FileExists(p string) (bool, error)  { _, ok := h.files[p]; return ok, nil }
func (h *restartHost) MkdirAll(string, os.FileMode) error { return nil }
func (h *restartHost) Close() error                       { return nil }

func (h *restartHost) sent(sub string) bool {
	for _, c := range h.cmds {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func restartTarget(f *host.Facts, h *restartHost) *target {
	return &target{node: &config.NodeConfig{Host: "10.0.0.5", Platform: "linux"}, facts: f, conn: h}
}

func restartRunner(migration bool) *Runner {
	c := &config.LibvirtConfig{}
	if migration {
		c.Migration = &config.LibvirtMigration{Enabled: true}
	}
	return NewRunner(&config.DeploymentPlan{Libvirt: c}, nil)
}

func TestRestartDeferredWhileMigrating(t *testing.T) {
	h := &restartHost{files: map[string][]byte{}, domains: map[string]string{"vm1": "Unbounded|running (booted)", "vm2": "None|running (booted)"}}
	tg := restartTarget(libvirtFacts("debian", "12", "amd64"), h)
	var err error
	out := captureStdout(t, func() { err = restartRunner(false).restartLibvirt(tg, "test") })
	if err != nil {
		t.Fatal(err)
	}
	if h.sent("systemctl restart") {
		t.Fatalf("restarted during a migration: %q", h.cmds)
	}
	if _, ok := h.files[libvirt.RestartMarker]; !ok {
		t.Fatal("no marker")
	}
	if !strings.Contains(out, "[WARN] [10.0.0.5] libvirt: a migration runs (vm1): the restart of libvirtd.service is deferred to the next apply") {
		t.Fatalf("warning: %q", out)
	}
}

// An answer that is not known defers; only a daemon that is certainly not
// running allows the restart.
func TestRestartUnknownAnswer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		host    restartHost
		restart bool
	}{
		{"list fails, unit active", restartHost{listFail: true, units: map[string]string{"libvirtd.service": "active"}}, false},
		{"list fails, unit check empty", restartHost{listFail: true}, false},
		{"list fails, unit inactive", restartHost{listFail: true, units: map[string]string{"libvirtd.service": "inactive"}}, true},
		{"list fails, unit failed", restartHost{listFail: true, units: map[string]string{"libvirtd.service": "failed"}}, true},
		{"domjobinfo fails", restartHost{jobFail: true, domains: map[string]string{"vm1": "None|running (booted)"}}, false},
		{"domstate fails", restartHost{stateFail: true, domains: map[string]string{"vm1": "None|running (booted)"}}, false},
		{"running (migrated) is not busy", restartHost{domains: map[string]string{"vm1": "None|running (migrated)"}}, true},
		{"paused (post-copy) is busy", restartHost{domains: map[string]string{"vm1": "None|paused (post-copy)"}}, false},
		// C1: a template and the copy a migration left behind are defined
		// but shut off; they never defer the restart.
		{"shut-off domains are not busy", restartHost{domains: map[string]string{
			"vm1": "None|running (booted)", "template": "|shut off (unknown)", "vm-left": "|shut off (migrated)",
		}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.host
			h.files = map[string][]byte{}
			tg := restartTarget(libvirtFacts("debian", "12", "amd64"), &h)
			var err error
			out := captureStdout(t, func() { err = restartRunner(false).restartLibvirt(tg, "test") })
			if err != nil {
				t.Fatal(err)
			}
			if got := h.sent("systemctl restart"); got != tc.restart {
				t.Fatalf("restart sent: %t, want %t (%q)", got, tc.restart, h.cmds)
			}
			_, marker := h.files[libvirt.RestartMarker]
			if marker == tc.restart {
				t.Fatalf("marker %t after restart %t", marker, tc.restart)
			}
			if h.listFail && !tc.restart && !strings.Contains(out, "cannot determine whether a migration runs") {
				t.Fatalf("warning: %q", out)
			}
		})
	}
}

// The marker is written before the restart and survives a failed one; the
// next run retries.
func TestRestartWriteAhead(t *testing.T) {
	h := &restartHost{files: map[string][]byte{}, restartFail: true}
	tg := restartTarget(libvirtFacts("debian", "12", "amd64"), h)
	r := restartRunner(false)
	if err := r.restartLibvirt(tg, "test"); err == nil {
		t.Fatal("a failed restart reports no error")
	}
	if _, ok := h.files[libvirt.RestartMarker]; !ok {
		t.Fatal("the marker did not survive the failed restart")
	}
	h.restartFail, h.cmds = false, nil
	if err := r.pendingLibvirtRestart(tg); err != nil {
		t.Fatal(err)
	}
	if !h.sent("systemctl restart 'libvirtd.service'") {
		t.Fatalf("no retry: %q", h.cmds)
	}
	if _, ok := h.files[libvirt.RestartMarker]; ok {
		t.Fatal("marker left after the retry")
	}
}

func TestRestartAfterMarker(t *testing.T) {
	h := &restartHost{files: map[string][]byte{libvirt.RestartMarker: []byte("x")}, domains: map[string]string{"vm2": "None|running (booted)"}}
	tg := restartTarget(libvirtFacts("debian", "12", "amd64"), h)
	r := restartRunner(false)
	// The marker is how libvirtStep reaches it.
	if err := r.pendingLibvirtRestart(tg); err != nil {
		t.Fatal(err)
	}
	if !h.sent("systemctl restart 'libvirtd.service'") {
		t.Fatalf("no restart: %q", h.cmds)
	}
	if _, ok := h.files[libvirt.RestartMarker]; ok {
		t.Fatal("marker left")
	}
	// No marker, no restart.
	h.cmds = nil
	if err := r.pendingLibvirtRestart(tg); err != nil || h.sent("systemctl") {
		t.Fatalf("without a marker: %v, %q", err, h.cmds)
	}
}

func TestRestartUnitsPerProfile(t *testing.T) {
	alpine := libvirtFacts("alpine", "3.22", "amd64")
	alpine.Family, alpine.Init = host.FamilyAlpine, host.InitOpenRC
	for _, tc := range []struct {
		name      string
		facts     *host.Facts
		migration bool
		monolith  bool
		want      string
	}{
		{"rhel modular with migration", libvirtFacts("rocky", "9.6", "amd64"), true, false, "systemctl restart 'virtqemud.service' 'virtproxyd.service'"},
		{"rhel modular without migration", libvirtFacts("rocky", "9.6", "amd64"), false, false, "systemctl restart 'virtproxyd.service'"},
		{"rhel monolithic with migration", libvirtFacts("rocky", "9.6", "amd64"), true, true, "systemctl restart 'libvirtd.service'"},
		{"alpine openrc", alpine, true, false, "rc-service 'libvirtd' restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &restartHost{files: map[string][]byte{}, monolith: tc.monolith}
			if err := restartRunner(tc.migration).restartLibvirt(restartTarget(tc.facts, h), "test"); err != nil {
				t.Fatal(err)
			}
			if !h.sent(tc.want) {
				t.Fatalf("want %q in %q", tc.want, h.cmds)
			}
		})
	}
}

func TestRestartNeverAbortsMigration(t *testing.T) {
	for _, domains := range []map[string]string{
		{"vm1": "Unbounded|running (booted)"},
		{"vm1": "None|paused (migrating)"},
		{"vm1": "None|running (booted)"},
		nil,
	} {
		for _, marker := range []bool{false, true} {
			h := &restartHost{files: map[string][]byte{}, domains: domains}
			if marker {
				h.files[libvirt.RestartMarker] = []byte("x")
			}
			tg := restartTarget(libvirtFacts("debian", "12", "amd64"), h)
			r := restartRunner(true)
			captureStdout(t, func() {
				if err := r.pendingLibvirtRestart(tg); err != nil {
					t.Error(err)
				}
				if err := r.restartLibvirt(tg, "test"); err != nil {
					t.Error(err)
				}
			})
			if h.sent("domjobabort") || h.sent("migrate-setmaxdowntime") {
				t.Fatalf("a command that touches a migration: %q", h.cmds)
			}
		}
	}
}

// Without migration only virtproxyd restarts, but the start of the sockets
// before it may stop virtqemud: when virsh did not answer, a running
// virtqemud defers it too (doc/errors.md 6.3).
func TestRestartUnknownAnswerLooksAtWhatBeforeStops(t *testing.T) {
	h := restartHost{listFail: true, files: map[string][]byte{}, units: map[string]string{
		"virtproxyd.service": "inactive", "virtqemud.service": "active",
	}}
	tg := restartTarget(libvirtFacts("rocky", "9.6", "amd64"), &h)
	ran := false
	var err error
	out := captureStdout(t, func() {
		_, err = restartRunner(false).restartLibvirtWith(tg, "start virtqemud.socket", false, func() error { ran = true; return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	if ran || h.sent("systemctl restart") || !strings.Contains(out, "cannot determine whether a migration runs") {
		t.Fatalf("before ran %t, commands %q, output %q", ran, h.cmds, out)
	}
}
