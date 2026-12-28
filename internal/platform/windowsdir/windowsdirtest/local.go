// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package windowsdirtest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
)

// Conn is this machine as a node. The commands run as the OpenSSH server of
// Windows runs them: cmd.exe starts powershell.exe -EncodedCommand.
type Conn struct {
	connector.Connector
	// ProgramData stands for C:\ProgramData when it is set.
	ProgramData string
	// Longer is for a command to which a test added something. It runs without
	// cmd.exe, which takes no longer ones.
	Longer bool
}

// ExecuteCommand implements connector.Connector.
func (c Conn) ExecuteCommand(cmd string) (string, error) {
	program, line := "cmd.exe", "cmd.exe /c "+connector.PowerShellCommand(cmd)
	if c.Longer {
		program, line = "powershell.exe", connector.PowerShellCommand(cmd)
	} else if len(line) > 8191 {
		return "", fmt.Errorf("the command has %d characters", len(line))
	}
	run := exec.CommandContext(context.Background(), program)
	run.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	if c.ProgramData != "" {
		run.Env = append(os.Environ(), "ProgramData="+c.ProgramData)
	}
	var stdout, stderr bytes.Buffer
	run.Stdout, run.Stderr = &stdout, &stderr
	if err := run.Run(); err != nil {
		return stdout.String() + stderr.String(), fmt.Errorf("%w (output: %s%s)", err, &stdout, &stderr)
	}
	return stdout.String(), nil
}

// ProgramData is a temporary directory with the rights of C:\ProgramData,
// where the users can make files and directories. me is the SID of the current
// user, who stands for the Administrators until the test ends.
func ProgramData(t *testing.T) (me, dir string) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// A command has little room, and the path of t.TempDir has the name of the
	// test in it.
	temp, err := os.MkdirTemp("", "nd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(temp); err != nil {
			t.Error(err)
		}
	})
	me, dir = u.Uid, filepath.Join(temp, "ProgramData")
	standIn(t, me)
	MakeDir(t, dir)
	Icacls(t, dir, "/inheritance:r", "/grant", "*"+me+":(OI)(CI)(F)", "/grant", "*S-1-5-18:(OI)(CI)(F)",
		"/grant", "*S-1-3-0:(OI)(CI)(IO)(F)", "/grant", "*S-1-5-32-545:(OI)(CI)(RX)", "/grant", "*S-1-5-32-545:(CI)(WD,AD,WEA,WA)")
	return me, dir
}

// before is what the tests that run now share: the accounts of windowsdir that
// were set before the first of them, which the last one sets again.
var before struct {
	sync.Mutex
	tests         int
	trusted       []string
	owner, admins string
}

// standIn puts me in the place of the Administrators until the test ends.
func standIn(t *testing.T, me string) {
	t.Helper()
	before.Lock()
	defer before.Unlock()
	if before.tests++; before.tests == 1 {
		before.trusted, before.owner, before.admins = windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators
		if !slices.Contains(windowsdir.Trusted, me) {
			windowsdir.Trusted = append([]string{me}, windowsdir.Trusted...)
		}
		windowsdir.Owner, windowsdir.Administrators = me, me
	}
	t.Cleanup(func() {
		before.Lock()
		defer before.Unlock()
		if before.tests--; before.tests == 0 {
			windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators = before.trusted, before.owner, before.admins
		}
	})
}

// MakeDir makes a directory with its parents.
func MakeDir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

// WriteFile writes a file in a directory that is there.
func WriteFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Icacls changes the rights of p.
func Icacls(t *testing.T, p string, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), "icacls.exe", append([]string{p}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// SDDL is the owner and the access list of each path, by the path.
func SDDL(t *testing.T, paths ...string) map[string]string {
	t.Helper()
	quoted := make([]string, 0, len(paths))
	for _, p := range paths {
		quoted = append(quoted, connector.PSQuote(p))
	}
	out, err := Conn{Longer: true}.ExecuteCommand("foreach ($p in " + strings.Join(quoted, ", ") + ") { (Get-Item -Force -LiteralPath $p).GetAccessControl('Owner, Access').Sddl }")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(out)
	if len(lines) != len(paths) {
		t.Fatalf("%d access lists for %d paths: %s", len(lines), len(paths), out)
	}
	res := map[string]string{}
	for i, p := range paths {
		res[p] = lines[i]
	}
	return res
}
