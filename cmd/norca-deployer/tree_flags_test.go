// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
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
			[]string{"rollback-scope", "adopt"}},
		{"apply", newTreeApplyCmd(),
			[]string{"config", "dir", "kind", "stack", "namespace", "prune", "prune-jobs", "prune-data", "format", "on-failure", "rollback-scope", "adopt"},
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
		{[]string{"workbook", "status", "--object", "norca-system/w", "--addr", "127.0.0.1:1"}, "--addr has no effect with --object"},
		{[]string{"workbook", "status", "--object", "norca-system/w", "--api-token-env", "T"}, "--api-token-env has no effect with --object"},
	} {
		code, _, stderr := execute(t, tc.args...)
		if code != exitUsage || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: code %d stderr %s; want a usage error %q", tc.args, code, stderr, tc.want)
		}
	}
}

// workbook sync, pause and resume change the Binding object with --object. The flags that name a
// running watcher would do nothing then, and the user would think that they asked the watcher.
func TestWorkbookObject_FlagsOfTheWatcher(t *testing.T) {
	for _, command := range []string{"sync", "pause", "resume"} {
		for _, flag := range []string{"--addr", "--api-token-env"} {
			code, _, stderr := execute(t, "workbook", command, "--object", "norca-system/w", flag, "x")
			if want := flag + " has no effect with --object"; code != exitUsage || !strings.Contains(stderr, want) {
				t.Errorf("%s %s: code %d stderr %s; want a usage error %q", command, flag, code, stderr, want)
			}
		}
	}
}

// gitops sync asks the running daemon without --object and changes the
// Binding object with it: the flags of the other way would do nothing and
// are refused, as workbook sync refuses them.
func TestGitOpsSync_FlagsOfAnotherMode(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"gitops", "sync", "b", "--server", "http://127.0.0.1:1"}, "--server needs --object"},
		{[]string{"gitops", "sync", "b", "--norca-client-cert", "c.pem"}, "--norca-client-cert needs --object"},
		{[]string{"gitops", "sync", "b", "--norca-token-env", "T"}, "--norca-token-env needs --object"},
		{[]string{"gitops", "sync", "--object", "norca-system/b", "--addr", "127.0.0.1:1"}, "--addr has no effect with --object"},
		{[]string{"gitops", "sync", "--object", "norca-system/b", "--api-token-env", "T"}, "--api-token-env has no effect with --object"},
	} {
		code, _, stderr := execute(t, tc.args...)
		if code != exitUsage || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: code %d stderr %s; want a usage error %q", tc.args, code, stderr, tc.want)
		}
	}
}

// clusterFlagNames are the flags of clusterFlags.register, no more, no less.
func TestClusterFlagNames(t *testing.T) {
	t.Parallel()

	var f clusterFlags
	cmd := &cobra.Command{Use: "x"}
	f.register(cmd)

	var got []string
	cmd.Flags().VisitAll(func(fl *pflag.Flag) { got = append(got, fl.Name) })
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(clusterFlagNames))) {
		t.Errorf("register: %v, clusterFlagNames: %v", got, clusterFlagNames)
	}
}
