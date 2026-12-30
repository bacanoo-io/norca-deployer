// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// terminate is what a Go program gets when its console is closed. Ctrl-Break is an interrupt.
const terminate = syscall.SIGTERM

// ownGroup keeps the Ctrl-C of the console from a program: the deployer gets it, and decides.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// interrupt asks a program of ownGroup to end. Only Ctrl-Break reaches such a group alone, and it
// needs a console that both have.
func interrupt(p *os.Process) error {
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(p.Pid)) //nolint:gosec // G115: the number of a process
}
