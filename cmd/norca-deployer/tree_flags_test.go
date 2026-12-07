// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// A workbook command has the flags it reads, no more: a flag it would
// ignore (workbook import --namespace team-a imported every namespace) is
// an unknown flag (doc/errors.md 8.9).
func TestTreeCommandFlags(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name     string
		cmd      *cobra.Command
		has, not []string
	}{
		{"import", newTreeImportCmd(),
			[]string{"config", "dir", "region", "kind", "server", "norca-token-env", "placement", "kv-path"},
			[]string{"namespace", "stack", "prune", "prune-jobs", "prune-data", "format", "on-failure", "rollback-scope", "key-file", "values-dir", "values-env", "deploy-plan"}},
		{"test", newTreeTestCmd(),
			[]string{"config", "dir", "region", "key-file", "stack", "namespace", "format", "server"},
			[]string{"kind", "prune", "prune-jobs", "prune-data", "on-failure", "rollback-scope"}},
		{"cancel", newTreeCancelCmd(),
			[]string{"config", "dir", "region", "key-file", "stack", "namespace", "server"},
			[]string{"kind", "prune", "prune-jobs", "prune-data", "format", "on-failure", "rollback-scope"}},
		{"status", newTreeStatusCmd(),
			[]string{"config", "dir", "region", "key-file", "stack", "namespace", "format", "server", "addr", "object", "versions"},
			[]string{"kind", "prune", "prune-jobs", "prune-data", "on-failure", "rollback-scope"}},
		{"diff", newTreeDiffCmd(),
			[]string{"config", "dir", "region", "key-file", "stack", "namespace", "format", "server", "detailed-exitcode"},
			[]string{"kind", "prune", "prune-jobs", "prune-data", "on-failure", "rollback-scope"}},
		{"runs", newTreeRunsCmd(),
			[]string{"config", "dir", "region", "key-file", "stack", "namespace", "format", "server"},
			[]string{"kind", "prune", "prune-jobs", "prune-data", "on-failure", "rollback-scope"}},
		{"destroy", newTreeDestroyCmd(),
			[]string{"config", "dir", "region", "key-file", "stack", "namespace", "server", "yes", "stack-namespace"},
			[]string{"kind", "prune", "prune-jobs", "prune-data", "format", "on-failure", "rollback-scope"}},
		{"rollback", newTreeRollbackCmd(),
			[]string{"config", "dir", "region", "key-file", "stack", "namespace", "server", "yes", "release", "revision"},
			[]string{"kind", "prune", "prune-jobs", "prune-data", "format", "on-failure", "rollback-scope"}},
		{"plan", newTreePlanCmd(),
			[]string{"config", "dir", "kind", "stack", "namespace", "prune", "prune-jobs", "prune-data", "format", "on-failure", "out", "detailed-exitcode"},
			[]string{"rollback-scope"}},
		{"apply", newTreeApplyCmd(),
			[]string{"config", "dir", "kind", "stack", "namespace", "prune", "prune-jobs", "prune-data", "format", "on-failure", "rollback-scope"},
			nil},
		{"connect test", newTreeConnectTestCmd(),
			[]string{"config", "region", "format", "server", "placement", "proxy", "wait", "no-cache"},
			[]string{"dir", "kind", "stack", "namespace", "prune", "on-failure", "rollback-scope", "key-file", "deploy-plan"}},
	} {
		for _, name := range c.has {
			if c.cmd.Flags().Lookup(name) == nil {
				t.Errorf("%s has no --%s", c.name, name)
			}
		}
		for _, name := range c.not {
			if c.cmd.Flags().Lookup(name) != nil {
				t.Errorf("%s has --%s, which it ignores", c.name, name)
			}
		}
	}
}

// workbook status reads the workbook only without --addr and --object: in
// those modes a flag of the workbook would do nothing and is refused.
func TestTreeStatus_FlagsOfAnotherMode(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"workbook", "status", "--addr", "127.0.0.1:1", "-d", "x"}, "--dir has no effect with --addr"},
		{[]string{"workbook", "status", "--addr", "127.0.0.1:1", "--stack", "s"}, "--stack has no effect with --addr"},
		{[]string{"workbook", "status", "--addr", "127.0.0.1:1", "--server", "http://127.0.0.1:1"}, "--server has no effect with --addr"},
		{[]string{"workbook", "status", "--addr", "127.0.0.1:1", "--versions"}, "--versions has no effect with --addr"},
		{[]string{"workbook", "status", "--object", "norca-system/w", "--namespace", "a"}, "--namespace has no effect with --object"},
		{[]string{"workbook", "status", "--object", "norca-system/w", "--key-file", "k"}, "--key-file has no effect with --object"},
	} {
		code, _, stderr := execute(t, tc.args...)
		if code != exitUsage || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: code %d stderr %s; want a usage error %q", tc.args, code, stderr, tc.want)
		}
	}
}
