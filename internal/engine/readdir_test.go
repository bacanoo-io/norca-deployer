// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A run that reads removes what killed ones left in the temporary directory, and only that.
func TestOpenReadOnly_DirectoriesOfKilledRuns(t *testing.T) {
	temp := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, temp)
	}
	ended := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	if err := ended.Run(); err != nil {
		t.Fatal(err)
	}
	gone, here := ended.Process.Pid, os.Getpid()
	stays := map[string]bool{}
	for _, d := range []struct {
		name string
		age  time.Duration
		dir  bool
		goes bool
	}{
		{fmt.Sprintf("%s%d-1", readDirPrefix, gone), 25 * time.Hour, true, true},
		{fmt.Sprintf("%s%d-2", readDirPrefix, gone), 23 * time.Hour, true, false},
		{fmt.Sprintf("%s%d-3", readDirPrefix, here), 48 * time.Hour, true, false}, // in use
		{fmt.Sprintf("%s%d-4", readDirPrefix, gone), 48 * time.Hour, false, false},
		{fmt.Sprintf("%s%d-x", readDirPrefix, gone), 48 * time.Hour, true, false},
		{fmt.Sprintf("my-%s%d-5", readDirPrefix, gone), 48 * time.Hour, true, false},
		{readDirPrefix + "6", 48 * time.Hour, true, false},
	} {
		path := filepath.Join(temp, d.name)
		if d.dir {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			path = filepath.Join(path, "known_hosts")
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		then := time.Now().Add(-d.age)
		if err := os.Chtimes(filepath.Join(temp, d.name), then, then); err != nil {
			t.Fatal(err)
		}
		stays[d.name] = !d.goes
	}
	r := newReadCluster(t, twoClientsPlan).runner()
	if err := r.openReadOnly(t.Context()); err != nil {
		t.Fatal(err)
	}
	if own := filepath.Base(r.reading.dir); !readDirRe.MatchString(own) || !strings.HasPrefix(own, fmt.Sprintf("%s%d-", readDirPrefix, here)) {
		t.Errorf("the directory of the run is %s", own)
	}
	r.closeReadOnly()
	for name, want := range stays {
		if _, err := os.Lstat(filepath.Join(temp, name)); (err == nil) != want {
			t.Errorf("%s: %v, want it to stay: %t", name, err, want)
		}
	}
}

// A process of the system runs, although this user may not send it a signal.
func TestProcessRuns_OfTheSystem(t *testing.T) {
	pid := 1
	if runtime.GOOS == "windows" {
		pid = 4
	}
	if !processRuns(pid) {
		t.Errorf("process %d does not run", pid)
	}
}
