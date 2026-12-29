// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package step

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// A file a step removes is a change of its files, as a written one is: Apply
// runs although the check passes, as the install script does
// (doc/errors.md 7.4).
func TestExecutorRemovalRunsApply(t *testing.T) {
	for _, gone := range []bool{true, false} {
		c := connector.NewFakeConnector()
		c.Handler = func(cmd string) (string, error, bool) {
			switch {
			case strings.Contains(cmd, "# check:"):
				return answerYes + "\n", nil, true
			case strings.HasPrefix(cmd, "# find:"):
				if gone {
					return found + "/etc/x.conf\n", nil, true
				}
				return "", nil, true
			case strings.Contains(cmd, "rm -f"):
				if gone {
					return removed + "/etc/x.conf\n", nil, true
				}
				return "", nil, true
			}
			return "", nil, true
		}
		e := &Executor{Conn: c, Host: "10.0.0.1", Out: &bytes.Buffer{}}
		s := Step{Name: "reload", Remove: []string{"/etc/x.conf"}, Check: "true", Apply: "systemctl reload x"}
		res, err := e.Run(t.Context(), &s)
		if err != nil {
			t.Fatal(err)
		}
		ran := strings.Contains(strings.Join(c.Commands, "\n"), "systemctl reload x")
		if ran != gone || res.Changed != gone {
			t.Errorf("removed %t: apply ran %t, changed %t:\n%s", gone, ran, res.Changed, strings.Join(c.Commands, "\n---\n"))
		}
	}
}
