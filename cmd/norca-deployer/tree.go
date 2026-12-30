// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	"github.com/bacanoo-io/norca-deployer/internal/values"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// planSchema names the shape of the JSON of a plan (design §10).
const planSchema = "norca.io/workbook/plan/v1"

// newTreeCmd is the command group tree: the objects of a running platform
// from a directory tree, applied as Rigger stacks
// (design/platform-management-design.md).
func newTreeCmd() *cobra.Command {
	cmd := asGroup(&cobra.Command{
		Use:   "workbook",
		Short: "Manage the objects of a running platform from a workbook",
		Long: `Manage the objects of a running Norca platform (namespaces, ACL policies,
jobs, Variables, secrets, objects, ...) from a workbook: a directory of files,
usually a Git repository. The workbook is applied as Rigger stacks.`,
	})

	cmd.AddCommand(newTreeInitCmd(), newTreeValidateCmd(), newTreeBuildCmd(), newTreePlanCmd(), newTreeApplyCmd(), newTreeStatusCmd(),
		newTreeTestCmd(), newTreeCancelCmd(), newTreeDestroyCmd(), newTreeRunsCmd(), newTreeDiffCmd(), newTreeGraphCmd(), newTreeRollbackCmd(), newTreeImportCmd(), newTreeConnectCmd(),
		newTreeWatchCmd(), newTreeSyncCmd(), newTreePauseCmd(true), newTreePauseCmd(false),
		newTreeFmtCmd(), newTreeConvertCmd(), newTreeRekeyCmd())
	return cmd
}

// treeFlags are the flags of the tree commands. They add to the startup
// configuration (design §5.2) and win over it.
type treeFlags struct {
	config    string
	dir       string
	region    string
	keyFile   string
	valuesDir string
	valuesEnv []string
	server    string
	tokenEnv  string
	caCert    string
	insecure  bool
	kinds     []string
	guards    tree.Guards
	format    string
	// onlyStacks and onlyNamespaces narrow a run to whole stacks.
	onlyStacks     []string
	onlyNamespaces []string
	// goneOK lets narrow take a generated stack the tree no longer has
	// (a namespace directory removed): a plan looks for its releases
	// among the orphans. goneStacks are those names.
	goneOK     bool
	goneStacks []string
	// onFailure and rollbackScope win over limits.on_failure and
	// limits.rollback_scope.
	onFailure     string
	rollbackScope string
	// deployPlan is a node plan whose objects the tree must not claim.
	deployPlan string
	// placement and proxy win over the placement of the startup
	// configuration (design §11b).
	placement string
	proxy     string
	// full plans every stack without asking the servers which of them
	// changed (--full).
	full bool
	// adopt takes over what another owner or no release has (--adopt of
	// workbook apply): this run only, never in a saved plan.
	adopt bool
	// cmd is the command of the flags, for what the way to the region warns of.
	cmd *cobra.Command
}

func (f *treeFlags) register(cmd *cobra.Command, cluster bool) {
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", "The startup configuration (default: "+tree.ConfigEnv+", then ./"+tree.DefaultConfigFile+" if there)")
	fl.StringVarP(&f.dir, "dir", "d", "cluster-config", "The root of the workbook")
	fl.StringVar(&f.region, "region", "", "The region the stacks go to (default: the only region of the startup configuration)")
	fl.StringVar(&f.keyFile, "key-file", "", "The key of the workbook's encrypted values; never the master key of the node plan")
	fl.StringVar(&f.valuesDir, "values-dir", "", "The directory @path values are read from")
	fl.StringSliceVar(&f.valuesEnv, "values-env", nil, "The environment variables !env: values may read (names or patterns)")
	fl.StringVar(&f.deployPlan, "deploy-plan", "", "A node plan of norca-deployer apply: an ACL policy, secret, Variable or stack it has is an error in the workbook")

	if !cluster {
		return
	}

	f.registerEndpoint(cmd)
	fl.StringSliceVar(&f.kinds, "kind", nil, "Only stacks whose plans change these kinds (kind identifiers and groups); others are blocked")
	f.registerNarrow(cmd)
	fl.BoolVar(&f.guards.Prune, "prune", false, "Allow deletes: a resource a release no longer has, a release the stack no longer has")
	fl.BoolVar(&f.guards.PruneJobs, "prune-jobs", false, "Allow the delete of a job (it is purged), with --prune")
	fl.BoolVar(&f.guards.PruneData, "prune-data", false, "Allow the delete of a Variable, a CSI volume, a Consul KV key or the secrets of a deleted namespace, with --prune")
	f.registerFormat(cmd)
	fl.StringVar(&f.onFailure, "on-failure", "", "rollback (default: generated stacks applied atomic) or stop (limits.on_failure)")
}

// registerRollbackScope registers --rollback-scope, of workbook apply:
// what is rolled back after a failure is no part of a plan.
func (f *treeFlags) registerRollbackScope(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.rollbackScope, "rollback-scope", "", "release (default) or run: also roll back what the run applied before a failure (limits.rollback_scope)")
}

// registerReach registers the flags of a workbook command that reads the
// stacks of the workbook and reaches the region, but plans and applies
// nothing (workbook status, diff, runs, test, cancel, destroy, rollback):
// no --kind, prune or failure
// flags, which it would ignore. withFormat adds --format.
func (f *treeFlags) registerReach(cmd *cobra.Command, withFormat bool) {
	f.register(cmd, false)
	f.registerEndpoint(cmd)
	f.registerNarrow(cmd)

	if withFormat {
		f.registerFormat(cmd)
	}
}

// registerFull registers --full, of workbook plan and apply.
func (f *treeFlags) registerFull(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.full, "full", false, "Plan every stack, without asking the servers which of them changed since their last apply")
}

// registerAdopt registers --adopt, of workbook apply only: a plan shows a
// take-over without it, and a saved plan never carries it.
func (f *treeFlags) registerAdopt(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.adopt, "adopt", false,
		"Take over the objects that exist and no release owns, and the releases another stack or manager owns (this run only)")
}

// registerNarrow registers --stack and --namespace.
func (f *treeFlags) registerNarrow(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.StringSliceVar(&f.onlyStacks, "stack", nil, "Only these stacks (whole stacks, in the order of the workbook)")
	fl.StringSliceVar(&f.onlyNamespaces, "namespace", nil, "Only the stacks of these namespace directories (workbook-ns-<ns>)")
}

// registerFormat registers --format.
func (f *treeFlags) registerFormat(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.format, "format", "text", "The output: text or json")
}

// registerEndpoint registers the flags of how the API of the region is
// reached; they win over the region block of the startup configuration.
func (f *treeFlags) registerEndpoint(cmd *cobra.Command) {
	f.cmd = cmd
	fl := cmd.Flags()
	fl.StringVar(&f.server, "server", "", "Norca HTTP API URL (default: the region's address, NORCA_ADDR, then http://127.0.0.1:4646)")
	fl.StringVar(&f.tokenEnv, "norca-token-env", "", "Environment variable with the Norca ACL token (default: the region's token, then NORCA_TOKEN)")
	fl.StringVar(&f.caCert, "norca-ca-cert", "", "CA certificate file of the Norca API (default: the region's, then NORCA_CACERT)")
	fl.BoolVar(&f.insecure, "norca-insecure-skip-tls-verify", false, "Do not verify the certificate of the Norca API")
	fl.StringVar(&f.placement, "placement", "", "Where this process runs: auto, local, proxy or node (default: the placement of the startup configuration)")
	fl.StringVar(&f.proxy, "proxy", "", "A proxy block of the startup configuration the API is reached through, or none (default: the placement's)")
}

// registerObject registers the flags of a workbook command that reaches a
// Binding object only (workbook sync, pause and resume): the startup
// configuration, its region and the endpoint flags. config is the --config
// of the command.
func (f *treeFlags) registerObject(cmd *cobra.Command, configUsage string) {
	fl := cmd.Flags()
	fl.StringVar(&f.config, "config", "", configUsage)
	fl.StringVar(&f.region, "region", "", "The region whose block of the startup configuration reaches the API, with --object (default: its only region)")
	f.registerEndpoint(cmd)
}

// objectClient is the client of the cluster for --object: the region block
// of the startup configuration as the other workbook commands reach it (its
// address, token and CA, its placement and proxy, a bastion too), the flags
// winning; without a region block, the flags and NORCA_ADDR, NORCA_TOKEN and
// NORCA_CACERT.
func (f *treeFlags) objectClient() (*gitops.HTTPClient, error) {
	cfg, _, err := tree.LoadConfig(f.config, "")
	if err != nil {
		return nil, err
	}

	region := &tree.RegionConfig{Name: f.region}
	if len(cfg.Regions) > 0 {
		if region, err = cfg.Region(f.region); err != nil {
			return nil, err
		}
	}

	return f.client(&treeSetup{cfg: cfg, region: region}, region.TokenSource())
}

// policy is the failure policy of the run: the flags, else the limits.
func (f *treeFlags) policy(cfg *tree.Config) (onFailure, scope string, err error) {
	onFailure = firstOf(f.onFailure, cfg.Limits.OnFailure, tree.OnFailureRollback)
	scope = firstOf(f.rollbackScope, cfg.Limits.RollbackScope, tree.RollbackScopeRelease)
	if onFailure != tree.OnFailureRollback && onFailure != tree.OnFailureStop {
		return "", "", usageError{fmt.Errorf("--on-failure %q: rollback or stop", onFailure)}
	}
	if scope != tree.RollbackScopeRelease && scope != tree.RollbackScopeRun {
		return "", "", usageError{fmt.Errorf("--rollback-scope %q: release or run", scope)}
	}
	return onFailure, scope, nil
}

// treeSetup is what a tree command works with: the configuration, the
// region, the tree and its stacks.
type treeSetup struct {
	cfg      *tree.Config
	region   *tree.RegionConfig
	tree     *tree.Tree
	stacks   []*tree.Stack
	warnings []string
	done     func()
	// versions is what the version preflight found; nil before it ran.
	versions *tree.VersionReport
	// place is how the region is reached, once a client needed it; the
	// clients of the region share its path (one session of a bastion).
	place *tree.Placement
	// planObjects are the objects the node plan of --deploy-plan creates
	// (tree.PlanObjects); nil without it.
	planObjects map[string]bool
}

// offlineRegion is the region of an offline command (validate, build) when
// neither --region nor the startup configuration names one.
const offlineRegion = "global"

// setup reads the startup configuration and the tree and builds its stacks,
// narrowed by --stack and --namespace. offline commands need no region.
func (f *treeFlags) setup(offline bool) (*treeSetup, error) {
	cfg, warnings, err := tree.LoadConfig(f.config, f.dir)
	if err != nil {
		return nil, err
	}

	name := f.region
	if offline && name == "" && len(cfg.Regions) == 0 {
		name = offlineRegion
	}

	region, err := cfg.Region(name)
	if err != nil {
		return nil, err
	}

	// The layers of the workbook stay in its Git checkout, as in a binding.
	t, err := tree.LoadLocal(f.dir)
	if err != nil {
		return nil, err
	}
	if data, err := os.ReadFile(filepath.Join(f.dir, gitops.FreezeFile)); err == nil {
		warnings = append(warnings, fmt.Sprintf("the workbook is frozen (%s: %s): a watcher only plans it; this command does not stop for it",
			gitops.FreezeFile, gitops.FreezeReason(data)))
	}

	r, done, err := f.resolver(cfg)
	if err != nil {
		return nil, err
	}

	stacks, err := tree.Build(t, region.Name, region.Values, r)
	if err != nil {
		done()
		return nil, err
	}

	if stacks, err = f.narrow(stacks); err != nil {
		done()
		return nil, err
	}

	onFailure, _, err := f.policy(cfg)
	if err != nil {
		done()
		return nil, err
	}
	tree.SetAtomic(stacks, onFailure == tree.OnFailureRollback)

	var planObjects map[string]bool
	if f.deployPlan != "" {
		p, err := config.LoadFromFile(f.deployPlan)
		if err == nil {
			err = tree.PlanConflicts(t, stacks, p)
		}
		if err != nil {
			done()
			return nil, fmt.Errorf("--deploy-plan %s: %w", f.deployPlan, err)
		}
		planObjects = tree.PlanObjects(p)
	}

	return &treeSetup{cfg: cfg, region: region, tree: t, stacks: stacks, warnings: warnings, done: done, planObjects: planObjects}, nil
}

// narrowed reports whether --stack or --namespace narrows the run.
func (f *treeFlags) narrowed() bool {
	return len(f.onlyStacks) > 0 || len(f.onlyNamespaces) > 0
}

// narrow keeps the stacks --stack and --namespace name, in their order; a
// name that is no stack of the tree is a usage error, except, with goneOK,
// a generated stack, kept in goneStacks for the plan to find its orphans.
func (f *treeFlags) narrow(stacks []*tree.Stack) ([]*tree.Stack, error) {
	if !f.narrowed() {
		return stacks, nil
	}

	want := map[string]bool{}
	for _, s := range f.onlyStacks {
		want[s] = true
	}
	for _, ns := range f.onlyNamespaces {
		want[tree.NamespaceStack(ns)] = true
	}

	var out []*tree.Stack
	for _, s := range stacks {
		if want[s.Name] {
			out = append(out, s)
			delete(want, s.Name)
		}
	}

	f.goneStacks = nil

	var missing []string

	for _, name := range slices.Sorted(maps.Keys(want)) {
		if f.goneOK && tree.IsGeneratedStack(name) {
			f.goneStacks = append(f.goneStacks, name)
			continue
		}

		missing = append(missing, name)
	}

	if len(missing) > 0 {
		return nil, usageError{fmt.Errorf("no stack of the workbook: %s", strings.Join(missing, ", "))}
	}

	return out, nil
}

// resolver is the resolver of the value forms: the flags, else the values
// block of the startup configuration. The returned function releases the
// values directory.
func (f *treeFlags) resolver(cfg *tree.Config) (*values.Resolver, func(), error) {
	return cfg.Resolver(tree.ValueOverrides{KeyFile: f.keyFile, Dir: f.valuesDir, Env: f.valuesEnv})
}

// runner is the runner of the stacks: a client per stack, from the scoped
// tokens of the region, and the guards of the flags within the limits.
func (f *treeFlags) runner(s *treeSetup, w io.Writer) (*tree.Runner, error) {
	if f.guards.Prune && !s.cfg.PruneAllowed() {
		return nil, errors.New("--prune: limits.prune of the startup configuration does not allow it")
	}

	flagKinds, err := tree.KindSelector(f.kinds)
	if err != nil {
		return nil, usageError{fmt.Errorf("--kind: %w", err)}
	}

	limitKinds, _ := tree.KindSelector(s.cfg.Limits.Kinds) // checked when the configuration was read

	guards := f.guards
	guards.Kinds = tree.IntersectKinds(limitKinds, flagKinds)

	clients := map[string]gitops.APIClient{}
	clientFor := func(stack string, plan bool) (gitops.APIClient, error) {
		source, name := s.region.TokenFor(stack, plan)
		if c, ok := clients[name]; ok {
			return c, nil
		}

		c, err := f.client(s, source)
		if err != nil {
			return nil, err
		}

		clients[name] = c
		return c, nil
	}

	def, err := clientFor("", false)
	if err != nil {
		return nil, err
	}

	return &tree.Runner{
		Client: def, ClientFor: clientFor, Report: reportTo(w),
		Tree: s.tree.Manifest.Tree.Name, Guards: guards,
		Packer:      gitops.NewPacker(cliSources()),
		Full:        f.full,
		Adopt:       f.adopt,
		AdoptFlag:   "norca-deployer workbook apply --adopt",
		PlanObjects: s.planObjects,
	}, nil
}

// cliSources are where the commands fetch the sources of the stacks they
// pack: into the cache of the user, with the credentials the rigger
// program takes from the environment and from the person (rigger login,
// the ssh agent).
func cliSources() gitops.Sources {
	return gitops.PersonalSources(gitops.UserSourceCache())
}

// useLoginUsage is the help of the flag --use-login-credentials of the
// daemons.
const useLoginUsage = "Fetch the sources of the stacks also with the credentials of rigger login and the ssh agent of the person who runs the daemon " +
	"(risk: a run started by a webhook reads every repository that person may read)"

// allowLocalUsage is the help of the flag --allow-local-sources of the
// daemons.
const allowLocalUsage = "Take sources of the stacks that are a file:// URL, a local path or dir://: repositories and directories on the daemon's machine, " +
	"which everyone who can push to a binding may then read (off: such a source is refused)"

// daemonSources are where a daemon, which runs unattended from webhooks and
// polls, fetches the sources of its stacks: into the cache of the user,
// with the credentials of each binding and of the environment (RIGGER_*)
// only, unless useLogin also gives it those of the person; a source on its
// machine only with allowLocal.
func daemonSources(useLogin, allowLocal bool) gitops.Sources {
	s := cliSources()
	s.Login = useLogin
	s.AllowLocal, s.LocalFlag = allowLocal, "--allow-local-sources"

	return s
}

// client is a client of the region's endpoint with a token.
func (f *treeFlags) client(s *treeSetup, source tree.TokenSource) (*gitops.HTTPClient, error) {
	server := firstOf(f.server, s.region.Address, os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646")

	token, err := f.token(s, source)
	if err != nil {
		return nil, err
	}

	caFile := firstOf(f.caCert, s.cfg.Path(s.region.CACert), os.Getenv("NORCA_CACERT"))
	caPEM := ""
	if caFile != "" {
		data, err := os.ReadFile(caFile) //nolint:gosec // G703: the CA file is named by the operator
		if err != nil {
			return nil, err
		}
		caPEM = string(data)
	}

	c, err := gitops.NewHTTPClient(server, token, caPEM, f.insecure || s.region.Insecure)
	if err != nil || (s.place == nil && !s.cfg.HasConnectionLayer() && f.placement == "" && f.proxy == "") {
		return c, err
	}
	if s.place == nil {
		if s.place, err = s.cfg.RegionPlacement(s.region, server, f.placement, f.proxy, secretResolver()); err != nil {
			return nil, usageError{err}
		}
		warnPath(f.cmd, s.place.Path)
	}
	return c, c.Over(s.place.Path, caPEM, f.insecure || s.region.Insecure, s.place.TLSServerName)
}

// token resolves a token: --norca-token-env first, then the source of the
// configuration (environment variable, file, value), then NORCA_TOKEN. An
// encrypted value is decrypted with the deployer's master key: it is the
// operator's credential, not a value of the tree.
func (f *treeFlags) token(s *treeSetup, source tree.TokenSource) (string, error) {
	switch {
	case f.tokenEnv != "":
		return os.Getenv(f.tokenEnv), nil
	case source.Env != "":
		return os.Getenv(source.Env), nil
	case source.File != "":
		data, err := os.ReadFile(s.cfg.Path(source.File))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(data)), nil
	case source.Value != "":
		if !strings.HasPrefix(strings.TrimSpace(source.Value), crypto.EncryptedPrefix) {
			return source.Value, nil
		}
		key, err := crypto.ResolveMasterKey(secretKey, secretKeyFile)
		if err != nil {
			return "", fmt.Errorf("an encrypted token of the startup configuration: %w", err)
		}
		vault, err := crypto.NewVault(key)
		if err != nil {
			return "", err
		}
		return vault.Decrypt(source.Value)
	}
	return os.Getenv("NORCA_TOKEN"), nil
}

// firstOf returns the first value that is not empty.
func firstOf(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// newTreeBuildCmd is tree build: the stacks of a tree written to a
// directory, to read them or to run rigger stack validate on them.
func newTreeBuildCmd() *cobra.Command {
	var (
		f   treeFlags
		out string
	)

	cmd := &cobra.Command{
		Use:   "build",
		Short: "Write the stacks a workbook is applied as to a directory",
		Long: `Write the stacks a workbook is applied as to a directory, one subdirectory per
stack. The resolved values of secret items are not written: they go only with
the request to the servers.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := f.setup(true)
			if err != nil {
				return err
			}
			defer s.done()

			if err := tree.WriteStacks(out, s.stacks); err != nil {
				return err
			}
			for _, st := range s.stacks {
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %d files\n", filepath.Join(out, st.Name), len(st.Files))
			}
			return nil
		},
	}

	f.register(cmd, false)
	cmd.Flags().StringVar(&out, "out", "", "The directory the stacks are written to (required)")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}

// newTreeValidateCmd is tree validate: the offline checks of a tree, and
// with --rigger the evaluation of each built stack by the Rigger library.
func newTreeValidateCmd() *cobra.Command {
	var (
		f            treeFlags
		rigger       bool
		format       string
		changedSince string
	)

	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Check a workbook offline",
		Long: `Check a workbook without a cluster: the paths and names, the manifest, the kinds,
the reserved names, the written stacks and their modules, the value forms
(with the key, directory and variables of the startup configuration), and the
syntax of every HCL file of the stacks it builds. With --rigger each built stack
is also evaluated as rigger stack validate evaluates it, with the Rigger library
of this program; its sources are fetched, and its jobs are not decoded (their
decoder is Norca's). The servers' plan (workbook plan) checks the rest. With --changed-since REF it also lists the
files changed since a Git ref and the stacks and kinds they change, for the
review of a pull request.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return usageError{fmt.Errorf("--format %q: text or json", format)}
			}

			out := cmd.OutOrStdout()
			s, err := f.setup(true)
			if err == nil {
				defer s.done()
				err = tree.CheckSyntax(s.stacks)
			}
			if err == nil && rigger {
				err = tree.RiggerValidate(cmd.Context(), gitops.NewPacker(cliSources()), s.stacks)
			}
			var touched []tree.Touched
			if err == nil && changedSince != "" {
				var paths []string
				if paths, err = changedPaths(cmd.Context(), f.dir, changedSince); err == nil {
					touched = tree.TouchedBy(s.tree, s.stacks, paths)
				}
				// A change of a lower layer (the fleet) changes the workbook too.
				var inLayers []tree.Touched
				if err == nil {
					inLayers, err = tree.TouchedInLayers(s.tree, s.stacks, f.dir, func(dir string) ([]string, error) {
						return changedPaths(cmd.Context(), dir, changedSince)
					})
					touched = append(touched, inLayers...)
				}
			}

			if format == "json" {
				return writeValidateJSON(out, s, touched, err)
			}
			if err != nil {
				return err
			}

			for _, w := range append(s.warnings, s.tree.Warnings...) {
				fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
			}
			names := make([]string, 0, len(s.stacks))
			for _, st := range s.stacks {
				names = append(names, st.Name)
			}
			fmt.Fprintf(out, "Workbook %s is valid: %d stacks (%s)\n", s.tree.Manifest.Tree.Name, len(names), strings.Join(names, ", "))
			if changedSince != "" {
				writeTouched(out, changedSince, touched)
			}
			return nil
		},
	}

	f.register(cmd, false)
	cmd.Flags().BoolVar(&rigger, "rigger", false, "Also evaluate each built stack as rigger stack validate does")
	cmd.Flags().StringVar(&format, "format", "text", "The output: text or json")
	cmd.Flags().StringVar(&changedSince, "changed-since", "", "List the files changed since this Git ref and the stacks and kinds they change")
	return cmd
}

// writeTouched writes the changed files and the stacks they change, the
// stacks first.
func writeTouched(w io.Writer, ref string, touched []tree.Touched) {
	byStack := map[string][]string{}
	for _, tc := range touched {
		stacks := tc.Stacks
		if len(stacks) == 0 {
			stacks = []string{"(no stack)"}
		}
		for _, st := range stacks {
			what := tc.Path
			if tc.Kind != "" {
				what += " (" + tc.Kind + ")"
			}
			byStack[st] = append(byStack[st], what)
		}
	}
	if len(byStack) == 0 {
		fmt.Fprintf(w, "No file of the workbook changed since %s.\n", ref)
		return
	}
	fmt.Fprintf(w, "Changed since %s:\n", ref)
	for _, st := range slices.Sorted(maps.Keys(byStack)) {
		fmt.Fprintf(w, "  stack %s\n", st)
		for _, p := range byStack[st] {
			fmt.Fprintf(w, "    %s\n", p)
		}
	}
}

// validateSchema names the shape of the JSON of tree validate.
const validateSchema = "norca.io/workbook/validate/v1"

// writeValidateJSON writes the result of tree validate as JSON; an invalid
// tree is still exit code 1, its errors written in the JSON only.
func writeValidateJSON(w io.Writer, s *treeSetup, touched []tree.Touched, err error) error {
	doc := struct {
		Schema   string         `json:"schema"`
		Tree     string         `json:"workbook,omitempty"`
		Valid    bool           `json:"valid"`
		Stacks   []string       `json:"stacks"`
		Errors   []string       `json:"errors,omitempty"`
		Warnings []string       `json:"warnings,omitempty"`
		Changed  []tree.Touched `json:"changed,omitempty"`
	}{Schema: validateSchema, Valid: err == nil, Stacks: []string{}, Changed: touched}

	if s != nil {
		doc.Tree = s.tree.Manifest.Tree.Name
		doc.Warnings = append(append(doc.Warnings, s.warnings...), s.tree.Warnings...)
		for _, st := range s.stacks {
			doc.Stacks = append(doc.Stacks, st.Name)
		}
	}
	if err != nil {
		doc.Errors = strings.Split(err.Error(), "\n")
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if encErr := enc.Encode(doc); encErr != nil {
		return encErr
	}
	if err != nil {
		return silentError{err}
	}
	return nil
}

// silentError fails a command whose output already says why: exit code 1,
// nothing printed.
type silentError struct{ error }

func (e silentError) Unwrap() error { return e.error }

// newTreeInitCmd is tree init: the skeleton of a new tree and a commented
// startup configuration.
func newTreeInitCmd() *cobra.Command {
	var (
		dir, name, config string
	)

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Write the skeleton of a new workbook and a startup configuration template",
		Long: `Write the skeleton of a new workbook: workbook.hcl, README.md, a .gitattributes that
keeps Git from converting the line endings of values, and a .gitignore for
credentials. A commented startup configuration is written to --config (default
./` + tree.DefaultConfigFile + `) with mode 0600 unless it exists; it holds
credentials and stays out of Git. A directory that has a workbook is refused.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if name == "" {
				abs, err := filepath.Abs(dir)
				if err != nil {
					return err
				}
				name = filepath.Base(abs)
			}

			out := cmd.OutOrStdout()
			written, err := tree.Init(dir, name)
			for _, p := range written {
				fmt.Fprintf(out, "wrote %s\n", p)
			}
			if err != nil {
				return err
			}

			ok, err := tree.WriteConfigTemplate(config)
			if err != nil {
				return err
			}
			if ok {
				fmt.Fprintf(out, "wrote %s (the startup configuration: credentials, keep it out of Git)\n", config)
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&dir, "dir", "d", "cluster-config", "The root of the new workbook")
	cmd.Flags().StringVar(&name, "name", "", "The name of the workbook (default: the name of its directory)")
	cmd.Flags().StringVar(&config, "config", tree.DefaultConfigFile, "Where the startup configuration template is written")
	return cmd
}

// newTreeStatusCmd is tree status: the releases of each stack of a tree,
// their drift and last operation, and the orphan releases.
func newTreeStatusCmd() *cobra.Command {
	var (
		f        treeFlags
		versions bool
		watch    watchClientFlags
		object   objectFlag
	)

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the releases of the workbook's stacks, their drift and last operation",
		Long: `Show what the servers hold for each stack of the workbook: the releases it owns,
their revision, status and drift, the stack's last operation, and the releases
of generated stacks the workbook no longer has (an apply with --prune uninstalls
them). Nothing is changed. With --addr, the state of a running workbook watch.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if f.format != "text" && f.format != "json" {
				return usageError{fmt.Errorf("--format %q: text or json", f.format)}
			}
			// --object reads the Binding object, reached through the region
			// block; --addr asks the running watcher. Neither reads the
			// workbook, so its flags would do nothing there.
			workbookFlags := []string{"dir", "key-file", "values-dir", "values-env", "deploy-plan", "stack", "namespace", "versions"}
			if object.set() {
				if err := refuseFlags(cmd, slices.Concat([]string{"addr", "api-token-env"}, workbookFlags),
					"has no effect with --object: the Binding object is read"); err != nil {
					return err
				}
				return object.status(cmd, f.objectClient, f.format)
			}
			if watch.addr != "" {
				if err := refuseFlags(cmd, slices.Concat([]string{"config", "region"}, workbookFlags, endpointFlags),
					"has no effect with --addr: the running watcher is asked"); err != nil {
					return err
				}
				return watchStatus(cmd, &watch, f.format)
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

			var rep *tree.VersionReport
			if versions {
				if rep, err = tree.Preflight(cmd.Context(), runner.Client, s.region.Name, s.tree.Manifest.Requires, buildVersion()); err != nil {
					return err
				}
			}

			states, err := runner.Status(cmd.Context(), s.stacks)
			if err != nil {
				return err
			}

			var orphans []tree.Orphan
			if !f.narrowed() {
				if orphans, err = runner.Orphans(cmd.Context(), s.stacks, s.region.Name); err != nil {
					return err
				}
			}

			out := cmd.OutOrStdout()
			if f.format == "json" {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(struct {
					Schema   string              `json:"schema"`
					Tree     string              `json:"workbook"`
					Region   string              `json:"region"`
					Stacks   []*tree.StackState  `json:"stacks"`
					Orphans  []tree.Orphan       `json:"orphans,omitempty"`
					Versions *tree.VersionReport `json:"versions,omitempty"`
				}{statusSchema, s.tree.Manifest.Tree.Name, s.region.Name, states, orphans, rep})
			}

			if rep != nil {
				tree.RenderVersions(out, rep)
				fmt.Fprintln(out)
			}
			tree.RenderStatus(out, s.tree, s.region.Name, states, orphans)
			if r := tree.Remembered(tree.PlacementCache(), s.region.Name, s.cfg.PlacementHash(s.region, f.placement, f.proxy)); r != nil {
				state := "the probes passed"
				if r.Failed() {
					state = "a probe failed"
				}
				fmt.Fprintf(out, "\nReached via %s (placement %s), probed %s: %s; source changes: %s\n",
					r.Path, r.Placement, r.Time.Local().Format(time.RFC3339), state, r.SourceChanges)
			}
			return nil
		},
	}

	f.registerReach(cmd, true)
	watch.register(cmd, false)
	object.register(cmd)
	cmd.Flags().BoolVar(&versions, "versions", false, "Also show the versions of the servers against the requires block of the workbook")
	return cmd
}

// statusSchema names the shape of the JSON of tree status.
const statusSchema = "norca.io/workbook/status/v1"

// newTreePlanCmd is tree plan: the servers' plan of every stack of a tree.
func newTreePlanCmd() *cobra.Command {
	var (
		f        treeFlags
		detailed bool
		out      string
	)

	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Show what an apply of the workbook would change",
		Long: `Show what an apply of the workbook would change: the servers' plan of every stack,
and what a guard would block. Exit codes: 0 the plan was made; with
--detailed-exitcode 0 nothing to change, 2 changes pending, 3 the run is
blocked; 1 an error.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, plans, runner, err := treePlan(cmd, &f)
			if err != nil {
				return err
			}

			changes, err := writePlan(cmd.OutOrStdout(), &f, s, plans, false)
			if err != nil {
				return err
			}
			if out != "" {
				sp := tree.NewSavedPlan(s.tree, s.region.Name, plans, runner.Guards, runner.Full, s.versions, buildVersion(), time.Now())
				if err := tree.WriteSavedPlan(out, sp); err != nil {
					return err
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "saved the plan to %s (fingerprint %s)\n", out, short(sp.Fingerprint))
			}
			if !detailed {
				return nil
			}
			if blocked := firstBlocked(plans, s, false); blocked != nil {
				return silentBlocked{blocked}
			}
			if changes {
				return errChangesPending
			}
			return nil
		},
	}

	f.register(cmd, true)
	f.registerFull(cmd)
	cmd.Flags().BoolVar(&detailed, "detailed-exitcode", false, "Exit with 2 when there are changes and 3 when the run is blocked")
	cmd.Flags().StringVar(&out, "out", "", "Save the plan to this file, for workbook apply FILE")
	return cmd
}

// newTreeApplyCmd is tree apply: plan every stack, refuse when a guard
// blocks one, then apply them in order.
func newTreeApplyCmd() *cobra.Command {
	var (
		f          treeFlags
		yes        bool
		yesReally  bool
		test       bool
		allowMixed bool
		maxAge     time.Duration
		replan     bool
	)

	cmd := &cobra.Command{
		Use:   "apply [PLAN_FILE]",
		Short: "Plan the stacks of the workbook and apply them in order",
		Long: `Plan every stack of the workbook, show the plans, and apply the stacks in order.
Nothing is applied when the run is blocked (a delete without its --prune flag,
a kind outside limits.kinds or --kind, more changes than limits.max_changes
without --yes-really): exit code 3. The first stack that fails stops the run.

With PLAN_FILE (from workbook plan --out) the plan is made again and must be the
saved one: the same workbook, versions and changes, not older than --max-plan-age.
Then it is applied without asking; else the run is a stale plan (exit code 3).
Each stack's apply checks its plan against the saved one again. Give the same
--prune, --prune-jobs and --prune-data as workbook plan had: others are a usage
error (exit code 2).`,
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			// --replan applies nothing; without the saved plan it would
			// be a plain apply.
			if replan && len(args) == 0 {
				return usageError{errors.New("--replan needs PLAN_FILE, the plan saved by workbook plan --out")}
			}
			if maxAge <= 0 {
				return usageError{fmt.Errorf("--max-plan-age must be positive, not %s", maxAge)}
			}

			var saved *tree.SavedPlan
			if len(args) == 1 {
				var err error
				if saved, err = savedPlanOf(cmd, args[0], &f); err != nil {
					return err
				}
			}

			s, plans, runner, err := treePlan(cmd, &f)
			if err != nil {
				return err
			}

			if saved != nil {
				approved, err := checkSavedPlan(cmd, args[0], saved, s, plans, runner, maxAge, replan)
				if err != nil || replan {
					return err
				}
				runner.Approved, yes = approved, true
			}

			changes, err := writePlan(cmd.OutOrStdout(), &f, s, plans, yesReally)
			if err != nil {
				return err
			}
			if blocked := firstBlocked(plans, s, yesReally); blocked != nil {
				return blocked
			}
			if s.versions != nil && s.versions.Mixed && !allowMixed {
				return fmt.Errorf("%w: the servers of the region %s run %s: an upgrade runs; give --allow-mixed-versions to apply anyway",
					tree.ErrBlocked, s.versions.Region, s.versions.ServerList())
			}
			if !changes {
				return nil
			}
			if !yes && !confirm(cmd.InOrStdin(), cmd.ErrOrStderr()) {
				return errors.New("not applied")
			}

			stacks := make([]*tree.Stack, 0, len(plans))
			for _, p := range plans {
				// A stack with nothing to do is not applied: an orphan
				// release without --prune, a stack in sync.
				if tree.HasChanges(p) {
					stacks = append(stacks, p.Stack)
				}
			}

			onFailure, scope, err := f.policy(s.cfg)
			if err != nil {
				return err
			}
			runner.TestAfterApply = test || s.cfg.Limits.Test == tree.TestAfterApply
			runner.RollbackRun = scope == tree.RollbackScopeRun
			runner.RollbackTests = runner.TestAfterApply && onFailure == tree.OnFailureRollback
			_, err = runner.Apply(cmd.Context(), stacks)
			return err
		},
	}

	f.register(cmd, true)
	f.registerFull(cmd)
	f.registerAdopt(cmd)
	f.registerRollbackScope(cmd)
	cmd.Flags().BoolVar(&yes, "yes", false, "Apply without asking")
	cmd.Flags().BoolVar(&yesReally, "yes-really", false, "Apply a run of more changes than limits.max_changes")
	cmd.Flags().BoolVar(&allowMixed, "allow-mixed-versions", false, "Apply although the servers of the region run different major.minor versions")
	cmd.Flags().BoolVar(&test, "test", false, "Run the release tests after each stack's operation (as limits.test = \"after-apply\")")
	cmd.Flags().DurationVar(&maxAge, "max-plan-age", tree.DefaultMaxPlanAge, "How old a saved plan may be")
	cmd.Flags().BoolVar(&replan, "replan", false, "With PLAN_FILE: show the plan made now against the saved one, apply nothing")
	return cmd
}

// savedPlanOf reads the saved plan at path for an apply of it, which plans
// as the saved plan was made: with --full when it was, and without the
// servers' check then; a --full the command line gives otherwise is
// refused. The prune flags are a consent to deletes, so the command line gives
// them again: without one the apply would leave out what the plan removes.
func savedPlanOf(cmd *cobra.Command, path string, f *treeFlags) (*tree.SavedPlan, error) {
	saved, err := tree.ReadSavedPlan(path)
	if err != nil {
		return nil, err
	}

	if cmd.Flags().Changed("full") && f.full != saved.Full {
		made := "without --full"
		if saved.Full {
			made = "with --full"
		}

		return nil, usageError{fmt.Errorf("--full=%t: the plan %s was made %s, and its apply plans the same way; leave --full out", f.full, path, made)}
	}

	f.full = saved.Full

	if made, given := saved.PruneFlags(), f.guards.PruneFlags(); made != given {
		return nil, usageError{fmt.Errorf("the plan %s was made with %s, and this command line has %s: the apply of a saved plan needs the same prune flags", path, made, given)}
	}

	return saved, nil
}

// checkSavedPlan compares the plan made now with the saved one read from
// path and returns the saved plans of the stacks, which the apply of each
// stack is checked against. A stale plan is blocked; with replan the result
// is only shown.
func checkSavedPlan(cmd *cobra.Command, path string, saved *tree.SavedPlan, s *treeSetup, plans []*tree.Planned, runner *tree.Runner, maxAge time.Duration, replan bool) (map[string]tree.SavedStack, error) {
	fresh := tree.NewSavedPlan(s.tree, s.region.Name, plans, runner.Guards, runner.Full, s.versions, buildVersion(), time.Now())
	stale := tree.CheckApply(saved, fresh, maxAge, time.Now())

	if replan {
		out := cmd.OutOrStdout()
		if stale != nil {
			fmt.Fprintf(out, "The saved plan %s (fingerprint %s) no longer holds: %v\n", path, short(saved.Fingerprint), stale)
			return nil, silentBlocked{stale}
		}
		fmt.Fprintf(out, "The saved plan %s (fingerprint %s) still holds.\n", path, short(saved.Fingerprint))
		return nil, nil
	}
	if stale != nil {
		return nil, stale
	}

	approved := map[string]tree.SavedStack{}
	for _, st := range saved.Stacks {
		approved[st.Stack] = st
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "applying the saved plan %s (fingerprint %s)\n", path, short(saved.Fingerprint))
	return approved, nil
}

// short is the first 12 characters of a fingerprint.
func short(fp string) string {
	if len(fp) > 12 {
		return fp[:12]
	}
	return fp
}

// silentBlocked is a blocked plan: exit code 3, its reason already shown by
// the plan.
type silentBlocked struct{ error }

func (e silentBlocked) Unwrap() error { return e.error }

// firstBlocked is the first reason the run may not be applied: a blocked
// stack, or more changes than limits.max_changes.
func firstBlocked(plans []*tree.Planned, s *treeSetup, yesReally bool) error {
	for _, p := range plans {
		if p.Blocked != nil {
			return fmt.Errorf("stack %s: %w", p.Stack.Name, p.Blocked)
		}
	}
	return tree.CheckChanges(plans, s.cfg.MaxChanges(), yesReally)
}

// treePlan reads the configuration and the tree, syncs the registries, and
// has the servers plan the stacks.
func treePlan(cmd *cobra.Command, f *treeFlags) (*treeSetup, []*tree.Planned, *tree.Runner, error) {
	if f.format != "text" && f.format != "json" {
		return nil, nil, nil, usageError{fmt.Errorf("--format %q: text or json", f.format)}
	}

	// A plan finds the releases of a namespace directory that is gone, so
	// --namespace and --stack may name its stack (removed with --prune).
	f.goneOK = true

	s, err := f.setup(false)
	if err != nil {
		return nil, nil, nil, err
	}
	// The stacks are built: the values directory is read no more.
	s.done()

	if err := tree.CheckSyntax(s.stacks); err != nil {
		return nil, nil, nil, err
	}

	stderr := cmd.ErrOrStderr()
	for _, w := range s.warnings {
		fmt.Fprintf(stderr, "[WARN] %s\n", w)
	}

	runner, err := f.runner(s, stderr)
	if err != nil {
		return nil, nil, nil, err
	}

	if s.versions, err = preflight(cmd, s, runner); err != nil {
		return nil, nil, nil, err
	}

	if err := runner.SyncRegistries(cmd.Context(), s.region.Name, s.cfg.SyncRegistries); err != nil {
		return nil, nil, nil, err
	}

	// The releases of generated stacks whose directories are gone: their
	// stacks are planned empty, so that the plan shows their removal, and
	// first, so that their namespaces are empty when workbook-shared deletes
	// them.
	switch {
	case !f.narrowed():
		orphans, err := runner.Orphans(cmd.Context(), s.stacks, s.region.Name)
		switch {
		case err != nil && f.guards.Prune:
			// --prune asks for their removal: without the search a run
			// would end well and leave them running.
			return nil, nil, nil, fmt.Errorf("--prune: the releases of removed namespace directories were not looked for: %w", err)
		case err != nil:
			fmt.Fprintf(stderr, "[WARN] the releases of removed namespace directories were not looked for: %v\n", err)
		}
		s.stacks = tree.WithOrphans(s.stacks, orphans, s.region.Name)
	case len(f.goneStacks) > 0:
		// A generated stack named by --stack or --namespace whose
		// directory is gone: its releases, if any, are removed.
		orphans, err := runner.Orphans(cmd.Context(), s.stacks, s.region.Name)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("the releases of %s: %w", strings.Join(f.goneStacks, ", "), err)
		}
		kept, missing := tree.OrphansOf(orphans, f.goneStacks)
		if len(missing) > 0 {
			return nil, nil, nil, usageError{fmt.Errorf("no stack of the workbook: %s (no directory, and no release of it on the servers)",
				strings.Join(missing, ", "))}
		}
		s.stacks = tree.WithOrphans(s.stacks, kept, s.region.Name)
	}

	plans, err := runner.Plan(cmd.Context(), s.stacks)
	return s, plans, runner, err
}

// planJSON is the JSON of a plan (design §10, §7.13).
type planJSON struct {
	Schema      string              `json:"schema"`
	Tree        string              `json:"workbook"`
	Environment string              `json:"environment,omitempty"`
	Region      string              `json:"region"`
	Warnings    []string            `json:"warnings,omitempty"`
	Stacks      []stackPlanJSON     `json:"stacks"`
	Changes     int                 `json:"changes"`
	Blocked     string              `json:"blocked,omitempty"`
	Versions    *tree.VersionReport `json:"versions,omitempty"`
}

type stackPlanJSON struct {
	Stack     string            `json:"stack"`
	Namespace string            `json:"namespace"`
	Plan      *gitops.StackPlan `json:"plan"`
	Warnings  []string          `json:"warnings,omitempty"`
	Blocked   string            `json:"blocked,omitempty"`
	// NotSent: the servers' check found the stack as they applied it last;
	// it was not sent, and its plan is empty.
	NotSent bool `json:"not_sent,omitempty"`
	// SendReason is why the servers' check had the stack sent, in words.
	SendReason string `json:"send_reason,omitempty"`
	// Hints are notes for the reader, such as a delete and a create that
	// may be a rename.
	Hints []string `json:"hints,omitempty"`
}

// writePlan writes the plans as text or JSON and reports whether there is
// anything to apply.
func writePlan(w io.Writer, f *treeFlags, s *treeSetup, plans []*tree.Planned, yesReally bool) (bool, error) {
	if f.format != "json" {
		changes := tree.RenderPlan(w, s.tree, s.region.Name, plans)
		if err := tree.CheckChanges(plans, s.cfg.MaxChanges(), yesReally); err != nil {
			fmt.Fprintf(w, "BLOCKED: %v\n", err)
		}
		return changes, nil
	}

	doc := planJSON{
		Schema: planSchema, Tree: s.tree.Manifest.Tree.Name, Environment: s.tree.Manifest.Tree.Environment,
		Region: s.region.Name, Warnings: s.tree.Warnings, Stacks: []stackPlanJSON{}, Versions: s.versions,
	}
	pending := false
	for _, p := range plans {
		sp := stackPlanJSON{Stack: p.Stack.Name, Namespace: p.Stack.Namespace, Plan: p.Plan, Warnings: p.Warnings, NotSent: p.NotSent, SendReason: p.SendReason}
		if p.Blocked != nil {
			sp.Blocked = p.Blocked.Error()
		}
		for _, rp := range p.Plan.Releases {
			for _, hint := range tree.RenameHints(rp) {
				sp.Hints = append(sp.Hints, "release "+rp.Release.Name+": "+hint)
			}
		}
		doc.Stacks = append(doc.Stacks, sp)
		doc.Changes += tree.Changes(p)
		pending = pending || tree.HasChanges(p)
	}
	if err := firstBlocked(plans, s, yesReally); err != nil {
		doc.Blocked = err.Error()
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return pending, enc.Encode(doc)
}

// reportTo writes the events of the runs of the stacks of a tree, the plans
// left out (the plan output shows them).
func reportTo(w io.Writer) func(gitops.Event) {
	return func(e gitops.Event) {
		if e.Phase == gitops.PhasePlan {
			return
		}
		fmt.Fprintf(w, "[%s] %s\n", e.Phase, e.Details)
	}
}

// confirm asks on in whether to apply.
func confirm(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "Apply these changes? [y/N] ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// preflight runs the version preflight (design §7.7): a version outside
// the requires block of the tree, or an endpoint of another region, is an
// error; mixed versions are a warning here and block an apply. A token
// that may not read the agent skips it with a warning, unless the tree
// requires versions.
func preflight(cmd *cobra.Command, s *treeSetup, runner *tree.Runner) (*tree.VersionReport, error) {
	stderr := cmd.ErrOrStderr()

	rep, err := tree.Preflight(cmd.Context(), runner.Client, s.region.Name, s.tree.Manifest.Requires, buildVersion())
	if err != nil {
		req := s.tree.Manifest.Requires
		if strings.Contains(err.Error(), "HTTP 403") && (req == nil || (req.Norca == "" && req.Deployer == "")) {
			fmt.Fprintf(stderr, "[WARN] the versions of the region are not checked: %v\n", err)
			return nil, nil
		}
		return nil, err
	}

	for _, w := range rep.Warnings {
		fmt.Fprintf(stderr, "[WARN] %s\n", w)
	}
	if rep.Mixed {
		fmt.Fprintf(stderr, "[WARN] the servers of the region %s run %s: an upgrade runs, an apply is blocked\n", rep.Region, rep.ServerList())
	}
	if len(rep.Problems) > 0 {
		return rep, fmt.Errorf("version preflight: %s", strings.Join(rep.Problems, "; "))
	}
	return rep, nil
}
