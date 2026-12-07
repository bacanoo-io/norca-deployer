// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"strings"
	"testing"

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
	if !strings.Contains(LinuxUnit(&storage.ResolvedPaths{}, 0), "KillSignal=SIGINT") {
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
