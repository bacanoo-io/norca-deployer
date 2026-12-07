// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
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
