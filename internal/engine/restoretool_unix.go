// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package engine

import (
	"os"
	"os/exec"
	"syscall"
)

// terminate is the signal that asks a program to end.
const terminate = syscall.SIGTERM

// ownGroup keeps the interrupt of the terminal from a program: the deployer gets it, and decides.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// interrupt asks a program of ownGroup to end.
func interrupt(p *os.Process) error { return p.Signal(terminate) }
