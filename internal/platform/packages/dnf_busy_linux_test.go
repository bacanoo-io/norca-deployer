// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A dnf that runs is waited for. One that ended and whose parent does not ask
// for its status stays in /proc, but it holds no lock.
func TestDnfBusy(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep")
	}
	data, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	// The name of a process is that of its file.
	name := filepath.Join(t.TempDir(), "dnf5")
	if err := os.WriteFile(name, data, 0o700); err != nil {
		t.Fatal(err)
	}
	busy := func() bool {
		out, err := exec.Command("sh", "-c", dnfFunctions+"\ndnf_busy").Output()
		return err == nil && strings.HasPrefix(string(out), "dnf5 (process ")
	}
	if busy() {
		t.Skip("a dnf5 runs here")
	}
	p := exec.Command(name, "60")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Process.Kill(); _ = p.Wait() }()
	if !busy() { // Start returns after the exec
		t.Skip("a copy of sleep does not run under another name here (one program with many names)")
	}
	if err := p.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	stat := func() string { s, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p.Process.Pid)); return string(s) }
	for range 100 {
		if strings.Contains(stat(), ") Z ") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if busy() {
		t.Errorf("a dnf that ended counts as one that runs: %s", stat())
	}
}
