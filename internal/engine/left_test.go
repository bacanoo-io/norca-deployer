// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// The place of a mount can stay if it is empty. A file whose name is only a line break is a file.
func TestFailIfLeft_Names(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		dir := shelltest.Path(t.TempDir())
		script := "cd '" + dir + "' && mkdir empty odd && d=$(printf '\\n.') && echo >odd/\"${d%.}\"\n"
		if out, err := shelltest.Run(t, shell, "", script+failIfLeft("empty odd none")); err == nil || out != "still there: odd\n" {
			t.Errorf("%v %q", err, out)
		}
	})
}
