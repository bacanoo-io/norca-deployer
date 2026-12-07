// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
)

// newTreeTestCmd is tree test: the release tests of the tree's stacks.
func newTreeTestCmd() *cobra.Command {
	var f treeFlags

	cmd := &cobra.Command{
		Use:   "test",
		Short: "Run the release tests of the workbook's stacks",
		Long: `Run the test hooks of every release the stacks of the workbook own, and show the
result of each. A release without test hooks passes. Exit code 1 when a test
failed.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if f.format != "text" && f.format != "json" {
				return usageError{fmt.Errorf("--format %q: text or json", f.format)}
			}

			s, err := f.setup(false)
			if err != nil {
				return err
			}
			s.done()

			runner, err := f.runner(s, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			results, err := runner.Test(cmd.Context(), s.stacks)
			if err != nil {
				return err
			}

			failed := 0
			for _, r := range results {
				if !r.Succeeded {
					failed++
				}
			}

			out := cmd.OutOrStdout()
			if f.format == "json" {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(struct {
					Schema  string               `json:"schema"`
					Results []*gitops.TestResult `json:"results"`
				}{testSchema, append([]*gitops.TestResult{}, results...)}); err != nil {
					return err
				}
			} else {
				for _, r := range results {
					state := "PASS"
					if !r.Succeeded {
						state = "FAIL"
					}
					fmt.Fprintf(out, "%s  release %s/%s revision %d\n", state, r.Release.Namespace, r.Release.Name, r.Revision)
					for _, h := range r.Hooks {
						line := fmt.Sprintf("      %s %s", h.Job, h.Status)
						if h.Message != "" {
							line += ": " + h.Message
						}
						fmt.Fprintln(out, line)
					}
				}
				fmt.Fprintf(out, "%d releases tested, %d failed\n", len(results), failed)
			}

			if failed > 0 {
				return silentError{fmt.Errorf("%d release tests failed", failed)}
			}
			return nil
		},
	}

	f.registerReach(cmd, true)
	return cmd
}

// testSchema names the shape of the JSON of tree test.
const testSchema = "norca.io/workbook/test/v1"

// newTreeCancelCmd is tree cancel: cancel the running operations of the
// tree's stacks.
func newTreeCancelCmd() *cobra.Command {
	var f treeFlags

	cmd := &cobra.Command{
		Use:   "cancel",
		Short: "Cancel the running operation of the workbook's stacks",
		Long: `Cancel the running operation of each stack of the workbook (narrow with --stack or
--namespace). The servers stop an operation before its next release; what it
applied stays, a release in progress finishes or is restored as it would be.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := f.setup(false)
			if err != nil {
				return err
			}
			s.done()

			runner, err := f.runner(s, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			names, err := runner.Cancel(cmd.Context(), s.stacks)
			out := cmd.OutOrStdout()
			for _, n := range names {
				fmt.Fprintf(out, "cancelled %s\n", n)
			}
			if err == nil && len(names) == 0 {
				fmt.Fprintln(out, "no stack of the workbook has a running operation")
			}
			return err
		},
	}

	f.registerReach(cmd, false)
	return cmd
}

// newTreeDestroyCmd is tree destroy: uninstall every release of one stack.
func newTreeDestroyCmd() *cobra.Command {
	var (
		f         treeFlags
		yes       bool
		namespace string
	)

	cmd := &cobra.Command{
		Use:   "destroy --stack S",
		Short: "Uninstall every release of one stack",
		Long: `Uninstall every release one stack owns, through the servers' stack destroy.
It is never part of a plan, an apply or a watcher: name the stack with --stack.
A stack whose directory is gone can be destroyed too: a generated stack
workbook-ns-<ns> by its name, a written one with --stack-namespace. Without --yes it
shows the releases and asks.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			names := append(append([]string{}, f.onlyStacks...), namespaceStacks(f.onlyNamespaces)...)
			if len(names) != 1 {
				return usageError{errors.New("workbook destroy takes exactly one stack: --stack S")}
			}
			f.onlyStacks, f.onlyNamespaces = nil, nil

			s, err := f.setup(false)
			if err != nil {
				return err
			}
			s.done()

			stack, err := destroyTarget(s, names[0], namespace)
			if err != nil {
				return err
			}

			runner, err := f.runner(s, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			states, err := runner.Status(cmd.Context(), []*tree.Stack{stack})
			if err != nil {
				return err
			}
			if len(states[0].Status.Releases) == 0 {
				fmt.Fprintf(out, "the stack %s owns no release\n", stack.Name)
				return nil
			}

			fmt.Fprintf(out, "The stack %s (namespace %s) owns these releases, which are uninstalled with their resources:\n", stack.Name, stack.Namespace)
			for _, rs := range states[0].Status.Releases {
				fmt.Fprintf(out, "  - release %s/%s (revision %d)\n", rs.Revision.Release.Namespace, rs.Revision.Release.Name, rs.Revision.Number)
			}
			if !yes && !confirmWith(cmd, "Destroy the stack "+stack.Name+"?") {
				return errors.New("not destroyed")
			}

			_, err = runner.Destroy(cmd.Context(), stack)
			return err
		},
	}

	f.registerReach(cmd, false)
	cmd.Flags().BoolVar(&yes, "yes", false, "Destroy without asking")
	cmd.Flags().StringVar(&namespace, "stack-namespace", "", "The namespace of a written stack whose directory is gone")
	return cmd
}

// namespaceStacks are the generated stacks of namespace directories.
func namespaceStacks(namespaces []string) []string {
	out := make([]string, 0, len(namespaces))
	for _, ns := range namespaces {
		out = append(out, tree.NamespaceStack(ns))
	}
	return out
}

// destroyTarget is the stack tree destroy names: the one of the tree, else
// an empty stack of a generated name or of --stack-namespace.
func destroyTarget(s *treeSetup, name, namespace string) (*tree.Stack, error) {
	for _, st := range s.stacks {
		if st.Name == name {
			return st, nil
		}
	}

	if namespace == "" {
		namespace, _ = strings.CutPrefix(name, tree.NamespaceStack(""))
		if namespace == name {
			namespace = ""
		}
	}
	if namespace == "" {
		return nil, usageError{fmt.Errorf("%s is no stack of the workbook: give --stack-namespace for a written stack whose directory is gone", name)}
	}

	orphans := tree.OrphanStacks([]tree.Orphan{{Namespace: namespace, Owner: namespace + "/" + name}}, s.region.Name)
	return orphans[0], nil
}

// confirmWith asks a question on the terminal of a command.
func confirmWith(cmd *cobra.Command, question string) bool {
	fmt.Fprint(cmd.ErrOrStderr(), question+" ")
	return confirm(cmd.InOrStdin(), &discard{})
}

// discard swallows the question confirm writes itself.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// newTreeRunsCmd is tree runs: the operations of the tree's stacks.
func newTreeRunsCmd() *cobra.Command {
	var f treeFlags

	cmd := &cobra.Command{
		Use:   "runs",
		Short: "List the operations of the workbook's stacks, the newest first",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if f.format != "text" && f.format != "json" {
				return usageError{fmt.Errorf("--format %q: text or json", f.format)}
			}

			s, err := f.setup(false)
			if err != nil {
				return err
			}
			s.done()

			runner, err := f.runner(s, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			runs, err := runner.Runs(cmd.Context(), s.stacks)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if f.format == "json" {
				return writeJSON(out, struct {
					Schema string     `json:"schema"`
					Runs   []tree.Run `json:"runs"`
				}{"norca.io/workbook/runs/v1", append([]tree.Run{}, runs...)})
			}
			tree.RenderRuns(out, runs)
			return nil
		},
	}

	f.registerReach(cmd, true)
	return cmd
}

// newTreeDiffCmd is tree diff: the drift of the tree's releases.
func newTreeDiffCmd() *cobra.Command {
	var (
		f        treeFlags
		detailed bool
	)

	cmd := &cobra.Command{
		Use:   "diff",
		Short: "Show the drift of the releases of the workbook's stacks",
		Long: `Show what changed in the cluster since the releases of the workbook's stacks were
applied (drift only; workbook plan shows what an apply would change). With
--detailed-exitcode: 0 no drift, 2 drift.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if f.format != "text" && f.format != "json" {
				return usageError{fmt.Errorf("--format %q: text or json", f.format)}
			}

			s, err := f.setup(false)
			if err != nil {
				return err
			}
			s.done()

			runner, err := f.runner(s, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			states, err := runner.Status(cmd.Context(), s.stacks)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			drifted := false
			if f.format == "json" {
				for _, st := range states {
					for _, rs := range st.Status.Releases {
						drifted = drifted || len(rs.Drift) > 0
					}
				}
				if err := writeJSON(out, struct {
					Schema string             `json:"schema"`
					Stacks []*tree.StackState `json:"stacks"`
				}{"norca.io/workbook/diff/v1", states}); err != nil {
					return err
				}
			} else {
				drifted = tree.RenderDrift(out, states)
			}

			if detailed && drifted {
				return errChangesPending
			}
			return nil
		},
	}

	f.registerReach(cmd, true)
	cmd.Flags().BoolVar(&detailed, "detailed-exitcode", false, "Exit with 2 when a release drifted")
	return cmd
}

// newTreeGraphCmd is tree graph: the order of the stacks and the
// dependencies of the releases of each, read from the files.
func newTreeGraphCmd() *cobra.Command {
	var (
		f      treeFlags
		format string
	)

	cmd := &cobra.Command{
		Use:   "graph",
		Short: "Show the order of the stacks and the dependencies of their releases",
		Long: `Show the order in which the stacks of the workbook are applied and, per written
stack, which releases wait for which (depends_on and module.<name>
references). Read from the files, without a cluster. --format text, dot
(Graphviz) or mermaid (for a pull request).`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := f.setup(true)
			if err != nil {
				return err
			}
			s.done()

			return tree.RenderGraph(cmd.OutOrStdout(), tree.Graph(s.tree, s.stacks), format)
		},
	}

	f.register(cmd, false)
	cmd.Flags().StringVar(&format, "format", "text", "The output: text, dot or mermaid")
	return cmd
}

// changedPaths are the paths of the tree that changed since ref: committed
// and in the working tree, and new files Git does not ignore, relative to
// the root of the tree.
func changedPaths(ctx context.Context, dir, ref string) ([]string, error) {
	run := func(args ...string) ([]string, error) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		if err != nil {
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(exitErr.Stderr)))
			}
			return nil, err
		}
		var paths []string
		for line := range strings.SplitSeq(string(out), "\n") {
			if line = strings.TrimRight(line, "\r"); line != "" {
				paths = append(paths, line)
			}
		}
		return paths, nil
	}

	changed, err := run("diff", "--name-only", "--relative", ref, "--")
	if err != nil {
		return nil, err
	}
	untracked, err := run("ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}

	set := map[string]bool{}
	for _, p := range append(changed, untracked...) {
		set[filepath.ToSlash(p)] = true
	}
	return slices.Sorted(maps.Keys(set)), nil
}

// newTreeRollbackCmd is tree rollback: re-apply an earlier revision of the
// releases of one stack.
func newTreeRollbackCmd() *cobra.Command {
	var (
		f        treeFlags
		release  string
		revision uint64
		yes      bool
	)

	cmd := &cobra.Command{
		Use:   "rollback --stack S [--release R] [--revision N]",
		Short: "Re-apply an earlier revision of the releases of one stack",
		Long: `Re-apply an earlier revision of each release of one stack, or of one release
with --release: the revision before the deployed one, or --revision N. The
release then differs from the workbook until the workbook is changed too (git revert
and workbook apply), and the next plan shows it. Without --yes it asks.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(f.onlyStacks)+len(f.onlyNamespaces) != 1 {
				return usageError{errors.New("workbook rollback takes exactly one stack: --stack S")}
			}

			s, err := f.setup(false)
			if err != nil {
				return err
			}
			s.done()

			runner, err := f.runner(s, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			states, err := runner.Status(cmd.Context(), s.stacks)
			if err != nil {
				return err
			}

			var refs []tree.Orphan
			for _, rs := range states[0].Status.Releases {
				ref := rs.Revision.Release
				if release == "" || ref.Name == release {
					refs = append(refs, tree.Orphan{Namespace: ref.Namespace, Release: ref.Name})
				}
			}
			if len(refs) == 0 {
				return fmt.Errorf("the stack %s owns no release %s", s.stacks[0].Name, release)
			}

			out := cmd.OutOrStdout()
			target := "the revision before the deployed one"
			if revision > 0 {
				target = fmt.Sprintf("revision %d", revision)
			}
			fmt.Fprintf(out, "Rolling back to %s:\n", target)
			for _, r := range refs {
				fmt.Fprintf(out, "  - release %s/%s\n", r.Namespace, r.Release)
			}
			if !yes && !confirmWith(cmd, "Roll back?") {
				return errors.New("not rolled back")
			}

			for _, r := range refs {
				ref := gitops.ReleaseRef{Namespace: r.Namespace, Name: r.Release}
				rev, err := runner.Rollback(cmd.Context(), s.stacks[0].Name, ref, s.region.Name, revision)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "rolled back %s/%s: now revision %d\n", r.Namespace, r.Release, rev)
			}
			return nil
		},
	}

	f.registerReach(cmd, false)
	cmd.Flags().StringVar(&release, "release", "", "Only this release of the stack")
	cmd.Flags().Uint64Var(&revision, "revision", 0, "The revision to re-apply (default: the one before the deployed one)")
	cmd.Flags().BoolVar(&yes, "yes", false, "Roll back without asking")
	return cmd
}

// newTreeImportCmd is tree import: the live objects of a region written as
// the plain files of a tree.
func newTreeImportCmd() *cobra.Command {
	var (
		f                              treeFlags
		kvNamespace, kvPath, kvBackend string
	)

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Write the live objects of the region as the files of the workbook",
		Long: `Read the live objects of the region and write them as the plain files of the workbook
(-d): namespaces, quotas, node pools, ACL policies, roles, auth methods and binding
rules, admin network policies, network policies, service intentions, admission
policies, object kinds, CSI volumes, external services and objects from the API, jobs
from the HCL source the servers keep of them. The client secret of an auth method is
never written: its file reads it from the environment variable
NORCA_AUTH_<METHOD>_CLIENT_SECRET; nor are the secrets of a volume, read from
NORCA_VOLUME_<NAMESPACE>_<ID>_<KEY>. Variables only with --kind variable: their items
are written in plain text. The scheduler and autopilot configuration only with --kind
scheduler-config or autopilot-config: every field is written, so the workbook then owns
them all. The keys of the built-in Consul KV only with --kind kv-entry, from the key
space --kv-namespace, --kv-path and --kv-backend (defaults default, consul/kv, auto): a file below kv/
per key and kv/_kv.hcl with a sync prefix per first segment. An object a
release owns is of its stack and is left out, so are the default namespace, the object
kinds of Norca and its operators (norca.io, *.norca.io) and their objects, objects a
controller manages (managed by, owners) and names a resource file can't have; a file
that exists is not overwritten. The first workbook apply then
takes the objects over: a release takes an object no release owns as it is.
workbook plan right after an import should show no change to them.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			kinds, err := tree.KindSelector(f.kinds)
			if err != nil {
				return usageError{fmt.Errorf("--kind: %w", err)}
			}

			cfg, _, err := tree.LoadConfig(f.config, f.dir)
			if err != nil {
				return err
			}
			region, err := cfg.Region(f.region)
			if err != nil {
				return err
			}
			s := &treeSetup{cfg: cfg, region: region}
			client, err := f.client(s, region.TokenSource())
			if err != nil {
				return err
			}

			res, err := (&tree.Importer{Client: client, Region: region.Name, Kinds: kinds,
				KVNamespace: kvNamespace, KVPath: kvPath, KVBackend: kvBackend}).Import(cmd.Context())
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			written := 0
			for _, name := range slices.Sorted(maps.Keys(res.Files)) {
				p := filepath.Join(f.dir, filepath.FromSlash(name))
				if _, err := os.Stat(p); err == nil {
					fmt.Fprintf(out, "kept   %s (it exists)\n", name)
					continue
				}
				if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
					return err
				}
				if err := os.WriteFile(p, res.Files[name], 0o600); err != nil {
					return err
				}
				fmt.Fprintf(out, "wrote  %s\n", name)
				written++
			}
			for _, s := range res.Skipped {
				fmt.Fprintf(out, "left   %s\n", s)
			}
			for _, w := range res.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
			}
			fmt.Fprintf(out, "%d files written. Next: workbook validate, then workbook plan: it should show no change to the imported objects.\n", written)
			return nil
		},
	}

	// The flags it reads: the startup configuration, the root it writes
	// to, the region and how it is reached, the kinds.
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", "The startup configuration (default: "+tree.ConfigEnv+", then ./"+tree.DefaultConfigFile+" if there)")
	fl.StringVarP(&f.dir, "dir", "d", "cluster-config", "The root of the workbook the files are written to")
	fl.StringVar(&f.region, "region", "", "The region whose objects are imported (default: the only region of the startup configuration)")
	f.registerEndpoint(cmd)
	fl.StringSliceVar(&f.kinds, "kind", nil, "Only these kinds (kind identifiers and groups); variable, scheduler-config, autopilot-config and kv-entry only when named")
	cmd.Flags().StringVar(&kvNamespace, "kv-namespace", "default", "The namespace of the Consul KV key space --kind kv-entry imports")
	cmd.Flags().StringVar(&kvPath, "kv-path", "consul/kv", "The Variables path of the Consul KV key space --kind kv-entry imports")
	cmd.Flags().StringVar(&kvBackend, "kv-backend", "auto", "The backend of the Consul KV key space --kind kv-entry imports: auto, bus or variables")
	return cmd
}
