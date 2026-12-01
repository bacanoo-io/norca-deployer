// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"strings"
	"testing"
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
