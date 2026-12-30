// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
)

// inOrder fails the test when a part of want is missing from script or comes
// before the part ahead of it.
func inOrder(t *testing.T, script string, want ...string) {
	t.Helper()
	at := 0
	for _, w := range want {
		i := strings.Index(script[at:], w)
		if i < 0 {
			t.Fatalf("no %q (in this order) in:\n%s", w, script)
		}
		at += i + len(w)
	}
}

// The unit has KillMode=process: the removal kills what the stop leaves in
// its cgroup (executors, logmon, docker_logger) while the unit still exists.
// The kill names no --kill-whom: systemd before 252 knows only --kill-who
// and refuses the command, and "all" is the default of both.
func TestSystemdRemoveStepsKillTheCgroupOfTheUnit(t *testing.T) {
	apply := Systemd{}.RemoveSteps(testPaths)[0].Apply
	inOrder(t, apply,
		"systemctl disable --now norca",
		"systemctl kill --signal=SIGKILL norca",
		"rm -f "+UnitPath,
		"systemctl daemon-reload",
	)
	if strings.Contains(apply, "--kill-who") {
		t.Fatalf("the kill names an option older systemd versions refuse:\n%s", apply)
	}
}

// Stop stops the agent with the stop signal of the init system (SIGINT; a
// Windows service stop is an interrupt to the agent too), so that an agent
// with leave_on_interrupt leaves the cluster; the service stays.
func TestStop(t *testing.T) {
	for name, tc := range map[string]struct {
		m    Manager
		want string
	}{
		"systemd": {Systemd{}, "systemctl stop norca"},
		"openrc":  {OpenRC{}, "rc-service norca stop"},
		"windows": {Windows{}, "Stop-Service -Name norca"},
	} {
		t.Run(name, func(t *testing.T) {
			conn := connector.NewFakeConnector()
			if err := tc.m.Stop(conn); err != nil {
				t.Fatal(err)
			}
			if len(conn.Commands) != 1 || !strings.HasPrefix(conn.Commands[0], tc.want) {
				t.Fatalf("commands = %q, want %q", conn.Commands, tc.want)
			}
		})
	}
	if !strings.Contains(LinuxUnit(&storage.ResolvedPaths{}, Unit{}), "KillSignal=SIGINT") {
		t.Fatal("the unit does not stop the agent with SIGINT")
	}
}

// A warning of sudo on standard error does not make a running agent look
// stopped (doc/errors.md 1.6): the state is the exit status of systemctl.
func TestSystemdIsRunningIgnoresStandardError(t *testing.T) {
	conn := connector.NewFakeConnector()
	conn.Stderr = "sudo: unable to resolve host n1: Name or service not known"
	conn.Responses["systemctl is-active"] = "active"
	if !(Systemd{}).IsRunning(conn) {
		t.Fatalf("a running agent looks stopped: %q", conn.Commands)
	}
	conn.Failures["systemctl is-active"] = errors.New("exit status 3")
	if (Systemd{}).IsRunning(conn) {
		t.Fatal("a stopped agent looks running")
	}
}

// The unit stops the agent from ExecStop: SIGTERM after a restart of the
// deployer (the flag, which it removes), SIGINT otherwise, and waits until
// the agent ended. The start removes a stale flag. The stop may take the
// stop timeout of the node.
func TestLinuxUnitStop(t *testing.T) {
	for name, tc := range map[string]struct {
		unit Unit
		want string
	}{
		"default":     {Unit{}, "TimeoutStopSec=90s"},
		"drain":       {Unit{StopTimeout: 4 * time.Minute}, "TimeoutStopSec=240s"},
		"part second": {Unit{StopTimeout: 1500 * time.Millisecond}, "TimeoutStopSec=2s"},
		"no limit":    {Unit{NoStopTimeout: true, StopTimeout: time.Minute}, "TimeoutStopSec=infinity"},
	} {
		t.Run(name, func(t *testing.T) {
			unit := LinuxUnit(testPaths, tc.unit)
			inOrder(t, unit,
				"[Service]\n",
				"ExecStartPre=-/bin/rm -f "+NoDrainFlag+"\n",
				"ExecStart=/opt/norca/bin/norca agent -config=/opt/norca/etc/norca.hcl\n",
				"ExecStop="+systemdStop+"\n",
				"KillMode=process\nKillSignal=SIGINT\n",
				tc.want+"\n",
				"LimitNOFILE=65536\n",
			)
		})
	}
	for _, w := range []string{
		"norca_sig=INT; if [ -e " + NoDrainFlag + " ]; then rm -f " + NoDrainFlag + "; norca_sig=TERM; fi;",
		`kill -s "$$norca_sig" "$${MAINPID}";`,
		`while kill -0 "$${MAINPID}" 2>/dev/null; do sleep 0.2; done`,
	} {
		if !strings.Contains(systemdStop, w) {
			t.Errorf("ExecStop lacks %q: %s", w, systemdStop)
		}
	}
}

// The restart of the deployer sets the flag of a restart without a drain
// before it restarts the agent, in the same command.
func TestRestartSetsTheFlagFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		m       Manager
		restart string
	}{
		"systemd": {Systemd{}, "systemctl restart norca"},
		"openrc":  {OpenRC{}, "rc-service norca restart"},
	} {
		t.Run(name, func(t *testing.T) {
			conn := connector.NewFakeConnector()
			if err := tc.m.Restart(conn, testPaths); err != nil {
				t.Fatal(err)
			}
			if len(conn.Commands) != 1 {
				t.Fatalf("commands = %q, want one", conn.Commands)
			}
			inOrder(t, conn.Commands[0], "mkdir -p /run/norca && : >"+NoDrainFlag+" && ", tc.restart)
		})
	}
}

// shell returns the path of sh for the tests that run the shell code of the
// service, and skips them where it is missing.
func shell(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the shell code of a Linux service")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	return sh
}

// The flag exists when the restart command of the init system runs. When
// that command fails, the flag is removed, so that it cannot make a later
// stop skip the drain, and the exit status is kept.
func TestWithoutDrain(t *testing.T) {
	sh := shell(t)
	dir := t.TempDir()
	flag := filepath.Join(dir, "run", "restart-without-drain")
	// The fake restart writes whether the flag was there, and exits with
	// $FAKE_EXIT.
	fake := filepath.Join(dir, "fake-restart")
	script := "#!/bin/sh\nif [ -e " + flag + " ]; then echo flag >" + dir + "/seen; else echo none >" + dir + "/seen; fi\nexit ${FAKE_EXIT:-0}\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(exit string) error {
		cmd := exec.Command(sh, "-c", withoutDrain(flag, fake))
		cmd.Env = append(os.Environ(), "FAKE_EXIT="+exit)
		return cmd.Run()
	}
	seen := func() string {
		b, err := os.ReadFile(filepath.Join(dir, "seen"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}

	if err := run("0"); err != nil {
		t.Fatal(err)
	}
	if seen() != "flag" {
		t.Fatal("the restart ran without the flag")
	}
	// The stop of the service consumes it; here nothing did.
	if _, err := os.Stat(flag); err != nil {
		t.Fatalf("the flag of a successful restart: %v", err)
	}
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}

	err := run("3")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("a failed restart returned %v, want exit status 3", err)
	}
	if seen() != "flag" {
		t.Fatal("the restart ran without the flag")
	}
	if _, err := os.Stat(flag); !os.IsNotExist(err) {
		t.Fatalf("the flag outlived a failed restart: %v", err)
	}
}

// The ExecStop of the unit, run by sh as systemd runs it ("$$" is a "$",
// MAINPID the agent): without the flag the agent gets SIGINT, with it
// SIGTERM and the flag is gone; either way ExecStop returns only after the
// agent ended. It needs the flag path in /run: root on Linux.
func TestSystemdStopSignals(t *testing.T) {
	sh := shell(t)
	if os.Geteuid() != 0 {
		t.Skip("the flag is in /run: root only")
	}
	if err := os.MkdirAll(filepath.Dir(NoDrainFlag), 0o755); err != nil {
		t.Fatal(err)
	}
	// systemd's quoting: the argument of sh -c is the single-quoted text,
	// with "$$" turned into "$".
	prefix := "/bin/sh -c '"
	if !strings.HasPrefix(systemdStop, prefix) || !strings.HasSuffix(systemdStop, "'") {
		t.Fatalf("ExecStop is no sh -c '...': %s", systemdStop)
	}
	stopScript := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(systemdStop, prefix), "'"), "$$", "$")

	for name, tc := range map[string]struct {
		flag bool
		want string
	}{
		"stop drains": {false, "INT"},
		"restart":     {true, "TERM"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			got := filepath.Join(dir, "signal")
			// The agent takes a second to end, as it does while it shuts
			// down; ExecStop must wait for it.
			agent := exec.Command(sh, "-c",
				"trap 'echo INT >"+got+"; sleep 1; exit 0' INT; trap 'echo TERM >"+got+"; sleep 1; exit 1' TERM; "+
					"while :; do sleep 0.05; done")
			if err := agent.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() {
				_ = agent.Wait()
				close(ended)
			}()
			time.Sleep(200 * time.Millisecond) // the traps are set

			_ = os.Remove(NoDrainFlag)
			if tc.flag {
				if err := os.WriteFile(NoDrainFlag, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			stop := exec.Command(sh, "-c", stopScript)
			stop.Env = append(os.Environ(), "MAINPID="+strconv.Itoa(agent.Process.Pid))
			start := time.Now()
			if out, err := stop.CombinedOutput(); err != nil {
				t.Fatalf("ExecStop: %v: %s", err, out)
			}
			if took := time.Since(start); took < 900*time.Millisecond {
				t.Fatalf("ExecStop returned after %s, before the agent ended (it takes a second)", took)
			}
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the agent did not end")
			}
			b, err := os.ReadFile(got)
			if err != nil || strings.TrimSpace(string(b)) != tc.want {
				t.Fatalf("the agent got %q (%v), want %s", b, err, tc.want)
			}
			if _, err := os.Stat(NoDrainFlag); !os.IsNotExist(err) {
				t.Fatalf("the flag is still there after the stop: %v", err)
			}
		})
	}
}

// A node has the service also when the agent does not run. A node that does not say it is an
// error, as a service that nobody sees would go on running.
func TestIsInstalled(t *testing.T) {
	for path, m := range map[string]Manager{UnitPath: Systemd{}, InitScriptPath: OpenRC{}} {
		conn := connector.NewFakeConnector()
		if there, err := m.IsInstalled(conn); err != nil || there {
			t.Errorf("without %s: %t, %v", path, there, err)
		}
		conn.Files[path] = nil
		if there, err := m.IsInstalled(conn); err != nil || !there {
			t.Errorf("with %s: %t, %v", path, there, err)
		}
	}
	for out, want := range map[string]string{"present\r\n": "true <nil>", "absent\r\n": "false <nil>", "": `false the norca service: unexpected output ""`} {
		conn := connector.NewFakeConnector()
		conn.Responses["if (Get-Service -Name norca"] = out
		there, err := Windows{}.IsInstalled(conn)
		if got := fmt.Sprint(there, " ", err); got != want {
			t.Errorf("%q: got %s", out, got)
		}
	}
	conn := connector.NewFakeConnector()
	conn.Failures["if (Get-Service -Name norca"] = errors.New("exit status 1")
	if there, err := (Windows{}).IsInstalled(conn); err == nil || there {
		t.Errorf("a failed question: %t, %v", there, err)
	}
}
