// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// The tests have a temporary directory of their own, so that none of them can
// leave the directory of a run that only reads behind, whichever way it ends.
func TestMain(m *testing.M) {
	if does := os.Getenv(fakeNorcaEnv); does != "" {
		os.Exit(fakeNorca(does))
	}
	dir, err := os.MkdirTemp("", "engine")
	if err != nil {
		panic(err)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		if err := os.Setenv(name, dir); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	if left, _ := filepath.Glob(filepath.Join(dir, readDirPrefix+"*")); len(left) > 0 {
		fmt.Printf("FAIL: a run that only reads left %q\n", left)
		code = 1
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
