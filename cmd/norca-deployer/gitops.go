// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/netpath"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// clusterFlags are the flags that reach a Norca cluster. The environment
// variables are those of the norca CLI.
type clusterFlags struct {
	server     string
	tokenEnv   string
	caCert     string
	clientCert string
	clientKey  string
	insecure   bool
	// cmd is the command of the flags, for what the way to the cluster warns of.
	cmd *cobra.Command
}

func (f *clusterFlags) register(cmd *cobra.Command) {
	f.cmd = cmd
	cmd.Flags().StringVar(&f.server, "server", "", "Norca HTTP API URL (default: NORCA_ADDR, then http://127.0.0.1:4646)")
	cmd.Flags().StringVar(&f.tokenEnv, "norca-token-env", "NORCA_TOKEN", "Environment variable with the Norca ACL token")
	cmd.Flags().StringVar(&f.caCert, "norca-ca-cert", "", "CA certificate file of the Norca API (default: NORCA_CACERT)")
	cmd.Flags().StringVar(&f.clientCert, "norca-client-cert", "", "Client certificate file for a Norca API that verifies its clients (default: NORCA_CLIENT_CERT)")
	cmd.Flags().StringVar(&f.clientKey, "norca-client-key", "", "Key file of the client certificate (default: NORCA_CLIENT_KEY)")
	cmd.Flags().BoolVar(&f.insecure, "norca-insecure-skip-tls-verify", false, "Do not verify the certificate of the Norca API")
}

// clusterFlagNames are the flags clusterFlags.register registers.
var clusterFlagNames = []string{"server", "norca-token-env", "norca-ca-cert", "norca-client-cert", "norca-client-key", "norca-insecure-skip-tls-verify"}

func (f *clusterFlags) client() (*gitops.HTTPClient, error) {
	return f.clientOver(nil)
}

// clientOver is the client of the cluster over the placement of a startup
// configuration (--workbook-config), when it has a connection layer.
func (f *clusterFlags) clientOver(cfg *tree.Config) (*gitops.HTTPClient, error) {
	server := f.server
	if server == "" {
		server = os.Getenv("NORCA_ADDR")
	}
	if server == "" {
		server = "http://127.0.0.1:4646"
	}
	caFile := f.caCert
	if caFile == "" {
		caFile = os.Getenv("NORCA_CACERT")
	}
	caPEM := ""
	if caFile != "" {
		data, err := os.ReadFile(caFile) //nolint:gosec // G703: the CA file is named by the user (flag or NORCA_CACERT)
		if err != nil {
			return nil, err
		}
		caPEM = string(data)
	}
	c, err := gitops.NewHTTPClient(server, os.Getenv(f.tokenEnv), caPEM, f.insecure)
	if err != nil {
		return nil, err
	}
	if err := f.useClientCertificate(c); err != nil {
		return nil, err
	}
	if !cfg.HasConnectionLayer() {
		return c, nil
	}
	pl, err := cfg.RegionPlacement(nil, server, "", "", secretResolver())
	if err != nil {
		return nil, err
	}
	warnPath(f.cmd, pl.Path)
	return c, c.Over(pl.Path, caPEM, f.insecure, pl.TLSServerName)
}

// warnPath prints what a way to a cluster or to the Git servers warns of: the
// certificate for the login at its bastion ends soon.
func warnPath(cmd *cobra.Command, p *netpath.Path) {
	for _, w := range p.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
	}
}

// useClientCertificate has the client present the certificate of the flags,
// else of NORCA_CLIENT_CERT and NORCA_CLIENT_KEY (those of the norca CLI),
// for a cluster with security.verify_https_client. A certificate without
// its key is an error, not a client without one.
func (f *clusterFlags) useClientCertificate(c *gitops.HTTPClient) error {
	certFile := cmp.Or(f.clientCert, os.Getenv("NORCA_CLIENT_CERT"))
	keyFile := cmp.Or(f.clientKey, os.Getenv("NORCA_CLIENT_KEY"))
	switch {
	case certFile == "" && keyFile == "":
		return nil
	case certFile == "" || keyFile == "":
		return errors.New("a client certificate of the Norca API needs both its certificate and its key (--norca-client-cert and --norca-client-key, or NORCA_CLIENT_CERT and NORCA_CLIENT_KEY)")
	}
	certPEM, err := os.ReadFile(certFile) //nolint:gosec // G703: the certificate file is named by the user (flag or NORCA_CLIENT_CERT)
	if err != nil {
		return err
	}
	keyPEM, err := os.ReadFile(keyFile) //nolint:gosec // G703: the key file is named by the user (flag or NORCA_CLIENT_KEY)
	if err != nil {
		return err
	}
	return c.UseClientCertificate(certPEM, keyPEM)
}

// gitPath is the hop to the Git servers of a startup configuration; nil
// without a connection layer.
func gitPath(cmd *cobra.Command, cfg *tree.Config) (*netpath.Path, error) {
	if !cfg.HasConnectionLayer() {
		return nil, nil
	}
	p, err := cfg.GitPath(secretResolver())
	if err != nil {
		return nil, err
	}
	warnPath(cmd, p)
	return p, nil
}

// secretResolver decrypts !enc: values; one that can't be decrypted is an
// error, never a credential. A master key that was named but can't be used
// is the error of the first encrypted value.
func secretResolver() func(string) (string, error) {
	vault, keyErr := vaultIfAvailable()
	return func(v string) (string, error) {
		if !strings.HasPrefix(strings.TrimSpace(v), crypto.EncryptedPrefix) {
			return v, nil
		}
		if keyErr != nil {
			return "", keyErr
		}
		if vault == nil {
			return "", errors.New("an encrypted secret is configured but no master key is available " +
				"(use --secret-key, NORCA_DEPLOYER_SECRET_KEY, --secret-key-file or .norca-deployer.key)")
		}
		return vault.ResolveSecret(v)
	}
}

// planResolver resolves the values of a plan's bindings outside apply: the
// secrets as secretResolver, and the generated values and NKeys
// (!generate:, !nkey-seed:, !nkey-public:) as apply made them in the state
// directory of the plan, through the resolver apply uses. It never makes
// one: a value apply never made is an error that says to run apply first,
// not a literal "!generate:..." sent to the servers. A master key that was
// named but can't be used is the error of the first generated value, as
// secretResolver reports it at the first encrypted one.
func planResolver(plan *config.DeploymentPlan) func(string) (string, error) {
	secret := secretResolver()
	vault, keyErr := vaultIfAvailable()
	store := state.OpenReadOnly(plan, vault)
	return func(v string) (string, error) {
		res, ok, err := store.Generated(v, false)
		if !ok {
			return secret(v)
		}
		if keyErr != nil {
			return "", keyErr
		}
		return res, err
	}
}

// runFlags are the flags of gitops run.
type runFlags struct {
	cluster    clusterFlags
	binding    string
	url        string
	branch     string
	tag        string
	ref        string
	commit     string
	provider   string
	subpath    string
	token      string
	tokenEnv   string
	username   string
	password   string
	sshKeyFile string
	knownHosts string
	apiURL     string
	caCert     string
	insecure   bool
	namespace  string
	region     string
	mode       string
	prune      bool
	vars       []string
	verifyKeys []string
	noVerify   bool
	treeConfig string
	adopt      bool
	full       bool
	force      bool
}

// treeApplier is the applier of the tree bindings, with the startup
// configuration of the tree commands that --workbook-config names (its values
// block and limits).
func treeApplier(path string) (*tree.BindingApplier, error) {
	a := &tree.BindingApplier{Deployer: buildVersion()}
	if path == "" {
		return a, nil
	}
	cfg, _, err := tree.LoadConfig(path, "")
	if err != nil {
		return nil, err
	}
	a.Config = cfg
	return a, nil
}

// treeConfigUsage is the help of --workbook-config.
const treeConfigUsage = "Startup configuration of the workbook commands for workbook bindings: its values block (the workbook's key, directory, variables) and limits"

// flagsBinding names the binding that is made of the flags, in the output
// and the errors.
const flagsBinding = "command-line"

// pickBinding returns the binding to run: the one of --binding, the first of
// the plan when the flags name no repository, or one made of the flags; and the
// plan it is of, nil for one made of the flags. Its secrets are not resolved.
func (f *runFlags) pickBinding() (*config.GitOpsBinding, *config.DeploymentPlan, error) {
	if f.url == "" {
		plan, err := config.LoadFromFile(configFile)
		if err != nil {
			return nil, nil, fmt.Errorf("--url or a binding in the configuration is required: %w", err)
		}
		for _, b := range plan.AllGitOpsBindings() {
			if f.binding == "" || b.Name == f.binding {
				return &b, plan, nil
			}
		}
		if f.binding != "" {
			return nil, nil, fmt.Errorf("binding %q is not in the plan %s", f.binding, configFile)
		}
		return nil, nil, errors.New("--url or a configured binding is required")
	}

	// Without --provider, the host of the URL says which it is: a binding
	// without one would be forgejo, and its archive asked for at GitHub.
	b := &config.GitOpsBinding{Name: flagsBinding, Provider: cmp.Or(f.provider, gitops.DetectProvider(f.url))}
	repo := &config.RepoConfig{URL: f.url}
	switch b.EffectiveProvider() {
	case "gitea":
		b.Gitea = repo
	case "github":
		b.GitHub = &config.GitHubConfig{RepoConfig: *repo}
	case "gitlab":
		b.GitLab = &config.GitLabConfig{RepoConfig: *repo}
	default:
		b.Forgejo = repo
	}
	return b, nil, nil
}

// withFlags is a copy of a binding with what the flags change of it. The binding
// is of the plan and stays as it is.
func (f *runFlags) withFlags(cmd *cobra.Command, of *config.GitOpsBinding) (*config.GitOpsBinding, error) {
	b := *of
	if f.namespace != "" {
		b.Namespace = f.namespace
	}
	if f.region != "" {
		b.Region = f.region
	}

	policy := config.GitOpsPolicy{}
	if b.Policy != nil {
		policy = *b.Policy
	}
	switch f.mode {
	case "":
	case config.GitOpsModeApply, config.GitOpsModePlanOnly:
		policy.Mode = f.mode
	default:
		return nil, fmt.Errorf("--mode %q is not %s or %s", f.mode, config.GitOpsModeApply, config.GitOpsModePlanOnly)
	}
	if cmd.Flags().Changed("prune") {
		policy.Prune = f.prune
	}
	b.Policy = &policy

	if len(f.vars) > 0 {
		values := make(map[string]any, len(b.Values)+len(f.vars))
		maps.Copy(values, b.Values)
		b.Values = values
	}
	for _, v := range f.vars {
		k, val, ok := strings.Cut(v, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--var %q: expected name=value", v)
		}
		b.Values[k] = val
	}
	return &b, nil
}

// resolved is the binding that runs: a binding of the plan with its secrets, and
// what the flags change of it. No secret of another binding is read.
func (f *runFlags) resolved(cmd *cobra.Command, of *config.GitOpsBinding, plan *config.DeploymentPlan) (*config.GitOpsBinding, error) {
	if plan != nil {
		bindings, _, err := config.ResolveGitOps(plan.BaseDir(), []config.GitOpsBinding{*of}, nil, planResolver(plan))
		if err != nil {
			return nil, err
		}
		of = &bindings[0]
	}
	return f.withFlags(cmd, of)
}

// namesRevision reports whether a flag says what to fetch, which counts before
// the tag or branch that the binding follows.
func (f *runFlags) namesRevision() bool {
	return f.branch != "" || f.tag != "" || f.ref != "" || f.commit != ""
}

// fetchFlags reads the flags of the fetch, with the files and secrets that they
// name, and returns what they change of the options of a binding.
func (f *runFlags) fetchFlags() (func(*gitops.FetchOptions), error) {
	token := f.token
	if token == "" && f.tokenEnv != "" {
		token = os.Getenv(f.tokenEnv)
	}
	var password string
	var err error
	if token, err = secretResolver()(token); err != nil {
		return nil, err
	}
	if f.password != "" {
		if password, err = secretResolver()(f.password); err != nil {
			return nil, err
		}
	}
	var sshKey, knownHosts, caCert string
	for _, file := range []struct {
		path string
		text *string
	}{{f.sshKeyFile, &sshKey}, {f.knownHosts, &knownHosts}, {f.caCert, &caCert}} {
		if file.path == "" {
			continue
		}
		data, err := os.ReadFile(file.path)
		if err != nil {
			return nil, err
		}
		*file.text = string(data)
	}
	var verifyKeys []string
	if !f.noVerify {
		for _, file := range f.verifyKeys {
			data, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			verifyKeys = append(verifyKeys, string(data))
		}
	}

	return func(opts *gitops.FetchOptions) {
		// One of the three stays, the ref before the tag before the branch, so that
		// a flag never leaves a branch of the plan beside it.
		switch {
		case f.ref != "":
			opts.Ref, opts.Tag, opts.Branch = f.ref, "", ""
		case f.tag != "":
			opts.Ref, opts.Tag, opts.Branch = "", f.tag, ""
		case f.branch != "":
			opts.Ref, opts.Tag, opts.Branch = "", "", f.branch
		}
		opts.CommitSHA = f.commit
		opts.Subpath = cmp.Or(f.subpath, opts.Subpath)
		opts.APIURL = cmp.Or(f.apiURL, opts.APIURL)
		opts.Auth.Token = cmp.Or(token, opts.Auth.Token)
		opts.Auth.Username = f.username
		opts.Auth.Password = cmp.Or(password, opts.Auth.Password)
		if f.sshKeyFile != "" {
			opts.Auth.SSHPrivateKey = sshKey
		}
		if f.knownHosts != "" {
			opts.Auth.KnownHosts = knownHosts
		}
		if f.caCert != "" {
			opts.TLS.CACertPEM = caCert
		}
		if f.insecure {
			opts.TLS.InsecureSkipVerify = true
		}
		if f.noVerify || len(f.verifyKeys) > 0 {
			opts.VerifyKeys = verifyKeys
		}
	}, nil
}

// state reads the status of a binding of the plan, as far as the run needs it: b
// is the binding with the flags. The error is one of a blocked run when the
// binding is paused, at a rejected version or outside its change window, unless
// --force runs it anyway.
func (f *runFlags) state(ctx context.Context, cmd *cobra.Command, runner *gitops.Runner, ofPlan, b *config.GitOpsBinding,
	head func(*gitops.BindingStatus) (string, error),
) (*gitops.BindingStatus, error) {
	follows := gitops.MayFollow(ofPlan) && !f.namesRevision()
	if b.PlanOnly() && !follows {
		return &gitops.BindingStatus{}, nil // the run changes nothing
	}

	st, err := runner.LoadStatus(ctx, ofPlan)
	switch {
	case gitops.StatusOf(err) == http.StatusForbidden:
		var unknown []string
		if !b.PlanOnly() {
			unknown = append(unknown, "whether the binding is paused or its version was rejected")
		}
		if follows {
			unknown = append(unknown, "which tag or branch the last push chose, and takes the one of the plan")
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] The status of the binding %s was not read: the token has no right %s. The run goes on, but it does not know %s.\n",
			ofPlan.Name, gitops.StatusRight(ofPlan), strings.Join(unknown, ", nor "))
		st = &gitops.BindingStatus{}
	case err != nil:
		return nil, err
	}
	if b.PlanOnly() {
		return st, nil
	}

	st, err = runner.AsDecided(ctx, ofPlan, st)
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] GitOps binding %s: %v. The run goes by the status of the binding, which may not have a rejection yet.\n", ofPlan.Name, err)
	}

	held, err := st.Held(b, time.Now(), !follows, func() (string, error) { return head(st) })
	switch {
	case err != nil:
		return nil, err
	case held != "" && !f.force:
		return nil, fmt.Errorf("gitops binding %s: %w: %s, and --force runs the binding anyway", b.Name, tree.ErrBlocked, held)
	case held != "":
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] --force runs the binding %s, but %s\n", b.Name, held)
	}
	return st, nil
}

func (f *runFlags) run(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	applier, err := treeApplier(f.treeConfig)
	if err != nil {
		return err
	}
	client, err := f.cluster.clientOver(applier.Config)
	if err != nil {
		return err
	}
	ofPlan, plan, err := f.pickBinding()
	if err != nil {
		return err
	}
	b, err := f.withFlags(cmd, ofPlan)
	if err != nil {
		return err
	}
	// A take-over the servers refuse of an object this plan creates gets
	// the hint to adopt once.
	applier.PlanObjects = tree.PlanObjects(plan)
	flags, err := f.fetchFlags()
	if err != nil {
		return err
	}
	path, err := gitPath(cmd, applier.Config)
	if err != nil {
		return err
	}
	// fetch is the binding with its secrets, and what to fetch of it.
	fetch := func(st *gitops.BindingStatus) (*config.GitOpsBinding, *gitops.FetchOptions, error) {
		b, err := f.resolved(cmd, ofPlan, plan)
		if err != nil {
			return nil, nil, err
		}
		opts := gitops.FollowOptions(b, st)
		if f.namesRevision() {
			opts = gitops.FetchOptionsFor(b)
		}
		if f.commit != "" {
			// As a rollback: a tag that the filters let in vouches for its commit.
			opts = gitops.PinnedOptions(b, f.commit)
		}
		flags(opts)
		opts.Path = path
		return b, opts, nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Fprintf(out, "=== In-Memory GitOps Fetch & Apply ===\n")
	fmt.Fprintf(out, "Binding:      %s\n", b.Name)
	fmt.Fprintf(out, "Provider:     %s\n", b.EffectiveProvider())
	fmt.Fprintf(out, "Repository:   %s\n", gitops.SanitizeURL(b.EffectiveRepo().URL))
	if subpath := cmp.Or(f.subpath, b.EffectiveRepo().Subpath); subpath != "" {
		fmt.Fprintf(out, "Subpath:      %s\n", subpath)
	}
	fmt.Fprintf(out, "Target:       namespace %q, region %q (mode: %s, prune: %t)\n", b.Namespace, b.Region, b.Mode(), b.Prune())

	start := time.Now()
	// The link CA of region links before the stacks: a task of a region
	// link waits for it. A plan-only run only reports it.
	if plan != nil && plan.Security.RegionLinks != nil {
		vault, err := vaultIfAvailable()
		if err != nil {
			return err
		}
		res, err := keepLinkCA(ctx, plan, client, vault, b.Mode() == config.GitOpsModePlanOnly)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, res)
	}
	runner := gitops.Runner{Client: client, Tree: applier, Adopt: f.adopt, AdoptFlag: "norca-deployer gitops run --adopt", Full: f.full, Sources: cliSources(), Report: func(e gitops.Event) {
		fmt.Fprintf(out, "[%s] %s\n", e.Phase, e.Details)
	}}
	// explain says what ends the error of a tag that somebody removed.
	explain := func(st *gitops.BindingStatus, opts *gitops.FetchOptions, err error) error {
		if f.namesRevision() {
			return err
		}
		return gitops.ExplainGone(ctx, b, st, opts, err)
	}
	// The status of the binding, and only then its secrets: a binding that does
	// not run needs none.
	st := &gitops.BindingStatus{}
	if plan != nil {
		st, err = f.state(ctx, cmd, &runner, ofPlan, b, func(st *gitops.BindingStatus) (string, error) {
			b, opts, err := fetch(st)
			if err != nil {
				return "", err
			}
			head, err := runner.Head(ctx, b, opts)
			if err != nil {
				return "", fmt.Errorf("gitops binding %s: %w", b.Name, explain(st, opts, err))
			}
			return head, nil
		})
		if err != nil {
			return err
		}
	}
	b, opts, err := fetch(st)
	if err != nil {
		return err
	}
	if ref := gitops.Following(b, st); ref != "" && !f.namesRevision() {
		fmt.Fprintf(out, "Follows:      %s, which a push chose\n", ref)
	}
	// Without verify keys the run asks the servers before it sends the
	// stack to apply: only servers that evaluate stacks in a process of
	// their own take an unsigned one.
	res, err := runner.Run(ctx, b, opts, b.Values)
	if errors.Is(err, gitops.ErrNeedsVerify) {
		return fmt.Errorf("%w (flags: --verify-key-file, or --mode %s)", err, config.GitOpsModePlanOnly)
	}
	if err != nil {
		return explain(st, opts, err)
	}
	fmt.Fprintf(out, "[OK] %s, in %dms\n", res, time.Since(start).Milliseconds())
	return nil
}

// daemonFlags are the flags of gitops daemon.
type daemonFlags struct {
	noPoll      bool
	useLogin    bool
	allowLocal  bool
	treeConfig  string
	cluster     clusterFlags
	addr        string
	apiTokenEnv string
	tlsCert     string
	tlsKey      string
}

func (f *daemonFlags) run(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	plan, err := config.LoadFromFile(configFile)
	if err != nil {
		return fmt.Errorf("failed to load configuration (%s): %w", configFile, err)
	}
	bindings, err := plan.ResolvedGitOpsBindings(planResolver(plan))
	if err != nil {
		return err
	}
	if len(bindings) == 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] No GitOps bindings configured in %s\n", configFile)
	}
	for i := range bindings {
		if err := gitops.CheckBinding(&bindings[i]); err != nil {
			return err
		}
	}
	notifications, err := plan.ResolvedGitOpsNotifications(secretResolver())
	if err != nil {
		return err
	}
	applier, err := treeApplier(f.treeConfig)
	if err != nil {
		return err
	}
	applier.PlanObjects = tree.PlanObjects(plan)
	client, err := f.cluster.clientOver(applier.Config)
	if err != nil {
		return err
	}
	git, err := gitPath(cmd, applier.Config)
	if err != nil {
		return err
	}
	maintain, err := linkCAMaintenance(plan, client)
	if err != nil {
		return err
	}
	checkNodes, nodeWarnings, err := nodeCheck(plan)
	if err != nil {
		return err
	}
	logger := gitops.NewRingLogger(plan.GitOpsLogBufferSize())
	for _, w := range nodeWarnings {
		w = "node_drift_interval: " + w
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
		logger.Log(gitops.LogEntry{Trigger: gitops.TriggerNodes, Phase: "WARN", Details: w})
	}

	d := newDaemon(gitops.DaemonConfig{
		ListenAddr:    f.addr,
		Bindings:      bindings,
		Logger:        logger,
		Client:        client,
		Debounce:      plan.GitOpsDebounce(),
		APIToken:      os.Getenv(f.apiTokenEnv),
		TLSCertFile:   f.tlsCert,
		TLSKeyFile:    f.tlsKey,
		Store:         &gitops.VariableStore{Client: client},
		ErrOut:        cmd.ErrOrStderr(),
		NoPoll:        f.noPoll,
		Tree:          applier,
		Notifications: notifications,
		GitPath:       git,
		Sources:       daemonSources(f.useLogin, f.allowLocal),
		Maintain:      maintain,

		NodeCheck:      checkNodes,
		NodeCheckEvery: plan.NodeDriftInterval(),
	})
	fmt.Fprintf(out, "=== Norca Deployer GitOps Daemon ===\n")
	fmt.Fprintf(out, "Listening for webhooks on: %s\n", f.addr)
	fmt.Fprintf(out, "Endpoints:  POST /v1/gitops/webhook, GET /v1/gitops/logs, GET /v1/gitops/status, POST /v1/gitops/sync/<binding>, GET /metrics\n")
	if maintain != nil {
		fmt.Fprintf(out, "Region links: the link CA of region %s is checked at the start and every %s\n",
			plan.Metadata.Region, gitops.DefaultMaintainEvery)
	}
	if checkNodes != nil {
		fmt.Fprintf(out, "Nodes: the installed nodes are compared with the plan at the start and %s after each check; nothing is changed on them\n",
			plan.NodeDriftInterval())
	}
	fmt.Fprintf(out, "Notifications: %d\n", len(notifications))
	fmt.Fprintf(out, "Bindings registered: %d\n", len(bindings))
	for _, b := range bindings {
		poll := "off"
		if every := b.PollInterval(); every > 0 && !f.noPoll {
			poll = every.String()
		}
		fmt.Fprintf(out, "  - %s: namespace %q, mode %s, poll %s (%s)\n", b.Name, b.Namespace, b.Mode(), poll, gitops.BindingSource(&b))
	}

	return serveDaemon(out, d)
}

// keepLinkCA runs the link CA step of region links outside apply (gitops
// run and gitops daemon): it installs or renews the intermediate of the
// region, or with reportOnly (plan-only) says that one is due, and never
// creates the link root.
func keepLinkCA(ctx context.Context, plan *config.DeploymentPlan, client gitops.APIClient, vault *crypto.Vault, reportOnly bool) (engine.LinkCAResult, error) {
	res, err := engine.EnsureLinkCA(ctx, plan, client, engine.LinkCAOptions{Vault: vault, ReportOnly: reportOnly})
	if err != nil {
		return res, fmt.Errorf("region links: %w", err)
	}
	return res, nil
}

// linkCAMaintenance is the maintenance of gitops daemon for a plan with
// security.region_links: the link CA step on every pass; nil without it.
// A pass reports what it changed, and its warnings (a root key in the
// clear, the end of a root the deployer does not rotate) when they differ
// from those of the pass before: each once while it stays.
func linkCAMaintenance(plan *config.DeploymentPlan, client gitops.APIClient) (func(context.Context) (string, error), error) {
	if plan.Security.RegionLinks == nil {
		return nil, nil
	}
	vault, err := vaultIfAvailable()
	if err != nil {
		return nil, err
	}
	// The passes run one after the other, in the loop of the daemon.
	var warned string
	return func(ctx context.Context) (string, error) {
		res, err := keepLinkCA(ctx, plan, client, vault, false)
		if err != nil {
			return "", err
		}
		warnings := res.SteadyWarnings()
		newWarning := warnings != "" && warnings != warned
		warned = warnings
		if !res.Changed() && !newWarning {
			return "", nil
		}
		return res.String(), nil
	}, nil
}

// newDaemon is gitops.NewDaemon, whose configuration a test looks at.
var newDaemon = gitops.NewDaemon

// untilStopped is a context that ends when the process is told to stop. It is a
// variable for the tests.
var untilStopped = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// serveDaemon runs a daemon until it fails or the process is told to stop;
// then it shuts it down gracefully.
func serveDaemon(out io.Writer, d *gitops.Daemon) error {
	ctx, stop := untilStopped()
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- d.Start() }()
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("daemon: %w", err)
		}
		return nil
	case <-ctx.Done():
		fmt.Fprintln(out, "Shutting down...")
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return d.Shutdown(shutdown)
	}
}

// daemonURL is the URL of path on a running daemon: addr is host:port,
// :port or a URL.
func daemonURL(addr, path string) string {
	base := addr
	if strings.HasPrefix(base, ":") {
		base = "127.0.0.1" + base
	}
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	return strings.TrimRight(base, "/") + path
}

// logsFlags are the flags of gitops logs.
type logsFlags struct {
	addr        string
	tail        int
	follow      bool
	apiTokenEnv string
	// every is how often -f reads the logs again; 0 is every 2 seconds.
	every time.Duration
}

// url returns the logs URL of the daemon: addr is host:port, :port or a URL.
func (f *logsFlags) url(binding string) string {
	base := f.addr
	switch {
	case strings.HasPrefix(base, "http://"), strings.HasPrefix(base, "https://"):
	case strings.HasPrefix(base, ":"):
		base = "http://127.0.0.1" + base
	default:
		base = "http://" + base
	}
	q := url.Values{"tail": {fmt.Sprint(f.tail)}}
	if binding != "" {
		q.Set("binding", binding)
	}
	return strings.TrimRight(base, "/") + "/v1/gitops/logs?" + q.Encode()
}

// logsPage is what one read of the logs API gives: the entries, the ID of
// the newest entry of the daemon, how many entries were dropped from its
// log before they were read, and whether the daemon restarted since the
// entry asked after.
type logsPage struct {
	entries   []gitops.LogEntry
	last      string
	missed    string
	restarted bool
}

// urlAfter is the logs URL of the entries after the one with ID after; the
// last --tail entries when after is empty.
func (f *logsFlags) urlAfter(binding, after string) string {
	if after == "" {
		return f.url(binding)
	}
	q := url.Values{"after": {after}}
	if binding != "" {
		q.Set("binding", binding)
	}
	base, _, _ := strings.Cut(f.url(binding), "?")
	return base + "?" + q.Encode()
}

func (f *logsFlags) fetch(ctx context.Context, target string) (*logsPage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if token := os.Getenv(f.apiTokenEnv); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the daemon answered HTTP %d", resp.StatusCode)
	}
	page := &logsPage{last: resp.Header.Get("X-Gitops-Log-Last"), missed: resp.Header.Get("X-Gitops-Log-Missed"),
		restarted: resp.Header.Get("X-Gitops-Log-Restarted") != ""}
	if err := json.NewDecoder(resp.Body).Decode(&page.entries); err != nil {
		return nil, fmt.Errorf("failed to parse logs from daemon: %w", err)
	}
	return page, nil
}

func printLogEntry(out io.Writer, e gitops.LogEntry) {
	fmt.Fprintf(out, "[%s] [%-7s] [%-12s] %s (trigger: %s, duration: %dms)\n",
		e.Timestamp.Format("15:04:05"), e.Phase, e.BindingName, e.Details, e.Trigger, e.DurationMs)
	if e.Error != "" {
		fmt.Fprintf(out, "    -> Error: %s\n", e.Error)
	}
}

func (f *logsFlags) run(cmd *cobra.Command, binding string) error {
	out := cmd.OutOrStdout()
	target := f.url(binding)
	page, err := f.fetch(cmd.Context(), target)
	if err != nil {
		return fmt.Errorf("could not read the logs of the GitOps daemon at %s: %w (start it with: norca-deployer gitops daemon)", target, err)
	}
	fmt.Fprintf(out, "=== GitOps In-Memory Execution Logs (%d entries) ===\n", len(page.entries))
	for _, e := range page.entries {
		printLogEntry(out, e)
	}
	if !f.follow {
		return nil
	}

	// -f asks for every entry after the newest the daemon had, however
	// many came in between, and says when its log dropped some first.
	last := page.last

	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	every := f.every
	if every <= 0 {
		every = 2 * time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			page, err := f.fetch(ctx, f.urlAfter(binding, last))
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return err
			}
			if page.restarted {
				fmt.Fprintln(out, "[...] the daemon restarted: its log starts again")
				// A daemon without an entry yet: everything it logs.
				last = "log-0"
			}
			if page.missed != "" {
				fmt.Fprintf(out, "[...] %s entries were dropped from the log of the daemon before they were read (log_buffer_size)\n", page.missed)
			}
			for _, e := range page.entries {
				printLogEntry(out, e)
			}
			if page.last != "" {
				last = page.last
			}
		}
	}
}

// stackDir names the directory of a stack in its repository.
func stackDir(subpath string) string {
	if subpath == "" {
		return "the root of the repository"
	}
	return subpath
}

func newGitOpsCmd() *cobra.Command {
	cmd := asGroup(&cobra.Command{
		Use:   "gitops",
		Short: "Rigger stacks applied from Git repositories: one run, the webhook daemon and its logs",
	})

	// 1. norca-deployer gitops run
	run := &runFlags{}
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Fetch a stack directory into memory and have the servers plan and apply it",
		Long: `Fetch a stack directory into memory and have the servers plan and apply it: that of a
binding of the plan (--binding, by default the first), or that of the repository --url.

A binding of the plan runs at the tag or branch that it follows: the one of the last
push that its webhook filters let in, else the one that the plan names. --branch, --tag,
--ref and --commit name another one.

A binding that is paused or outside its change window does not run, and neither does a
version whose deployment was rejected: the servers would ask for the approval again. A
tag that the filters no longer let in does not run either. The command names each reason
and ends with exit code 3. --force runs the binding anyway. It ends
no pause, and a freeze file, the mode plan-only and the limits of the policy still count.
A run that only plans changes nothing, so it is not stopped. The token needs the right to
read the Variable gitops/<binding>/status. Without this right the command prints a
warning and runs the binding.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run.run(cmd)
		},
	}
	f := runCmd.Flags()
	run.cluster.register(runCmd)
	f.StringVar(&run.binding, "binding", "", "Binding of the configuration to run (default: the first)")
	f.StringVar(&run.url, "url", "", "Git repository URL")
	f.StringVar(&run.branch, "branch", "", "Branch to fetch (default: main)")
	f.StringVar(&run.tag, "tag", "", "Tag to fetch")
	f.StringVar(&run.ref, "ref", "", "Any revision to fetch")
	f.StringVar(&run.commit, "commit", "", "Commit to fetch")
	f.StringVar(&run.provider, "provider", "", "Git provider (forgejo, gitea, github, gitlab; default: from the host of --url)")
	f.StringVar(&run.subpath, "subpath", "", "Directory of the stack within the repository (it has the stack.hcl)")
	f.StringVar(&run.token, "token", "", "Git token, or !enc:v1:... (prefer --token-env: arguments are visible to other processes)")
	f.StringVar(&run.tokenEnv, "token-env", "", "Environment variable containing the Git token")
	f.StringVar(&run.username, "username", "", "Git username")
	f.StringVar(&run.password, "password", "", "Git password, or !enc:v1:...")
	f.StringVar(&run.sshKeyFile, "ssh-key-file", "", "SSH private key file of a deploy key")
	f.StringVar(&run.knownHosts, "known-hosts-file", "", "known_hosts file of the Git host")
	f.StringVar(&run.apiURL, "api-url", "", "API URL of a GitHub Enterprise Server or a GitLab instance")
	f.StringVar(&run.caCert, "ca-cert", "", "CA bundle file of the Git host")
	f.BoolVar(&run.insecure, "insecure-skip-tls-verify", false, "Do not verify the certificate of the Git host")
	f.StringVar(&run.namespace, "namespace", "", "Namespace of the stack: the one its rigger block names")
	f.StringVar(&run.region, "region", "", "Region of the stack: the one its rigger block names")
	f.StringVar(&run.mode, "mode", "", "apply: the servers apply the stack; plan-only: they plan it (default: the binding's, else apply)")
	f.BoolVar(&run.prune, "prune", false, "Uninstall the releases the stack owns and no longer has")
	f.StringArrayVar(&run.vars, "var", nil, "Variable of the stack as name=value (can be repeated)")
	f.StringArrayVar(&run.verifyKeys, "verify-key-file", nil, "Armored PGP public key file: require a commit or tag signed with it (can be repeated)")
	f.BoolVar(&run.noVerify, "no-verify", false, "Do not verify signatures, even if the binding requires it (an apply then needs servers that evaluate stacks in a process of their own)")
	runCmd.MarkFlagsMutuallyExclusive("verify-key-file", "no-verify")
	f.StringVar(&run.treeConfig, "workbook-config", "", treeConfigUsage)
	f.BoolVar(&run.adopt, "adopt", false, "Take over the objects that exist and no release owns, and the releases another stack or manager owns, for a stack or workbook binding (this run only; a binding never does)")
	f.BoolVar(&run.full, "full", false, "Send every stack, without asking the servers which of them changed since their last apply")
	f.BoolVar(&run.force, "force", false, "Run the binding also if it is paused or outside its change window, or if a deployment of the version was rejected")

	// 2. norca-deployer gitops daemon
	daemon := &daemonFlags{}
	daemonCmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run the continuous webhook listener daemon",
		Long: `daemon runs the GitOps bindings of the plan until it is stopped: when a webhook of a Git
host comes, and when it finds a new commit there by itself. Its metrics are at /metrics.

With node_drift_interval in the gitops block of the plan it also compares the installed
nodes with the plan, as the command plan does: when it starts, and again this long after
the end of each check. It changes nothing on a node. What a check found is in the log and
in the metrics, and the event node-drifted is sent when other nodes than before differ
from the plan. The check needs the SSH keys of the nodes, the master key, and the
directories .norca-deployer and certs beside the plan. The daemon does not start when a
key is missing.

The daemon reads the plan when it starts. Restart the daemon when you changed the plan:
each check of the nodes fails until then.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			return daemon.run(cmd)
		},
	}
	daemon.cluster.register(daemonCmd)
	daemonCmd.Flags().StringVar(&daemon.addr, "addr", ":9095", "HTTP listen address for incoming webhooks")
	daemonCmd.Flags().StringVar(&daemon.apiTokenEnv, "api-token-env", "NORCA_GITOPS_API_TOKEN", "Environment variable with the token of the logs and status API; without one they answer on loopback only")
	daemonCmd.Flags().StringVar(&daemon.tlsCert, "tls-cert", "", "TLS certificate file of the daemon")
	daemonCmd.Flags().StringVar(&daemon.tlsKey, "tls-key", "", "TLS key file of the daemon")
	daemonCmd.MarkFlagsRequiredTogether("tls-cert", "tls-key")
	daemonCmd.Flags().BoolVar(&daemon.noPoll, "no-poll", false, "Do not poll the Git hosts: run on webhooks only")
	daemonCmd.Flags().BoolVar(&daemon.useLogin, "use-login-credentials", false, useLoginUsage)
	daemonCmd.Flags().BoolVar(&daemon.allowLocal, "allow-local-sources", false, allowLocalUsage)
	daemonCmd.Flags().StringVar(&daemon.treeConfig, "workbook-config", "", treeConfigUsage)

	// 3. norca-deployer gitops status
	var (
		statusCluster clusterFlags
		withReleases  bool
		statusObject  objectFlag
	)
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Display status of configured GitOps bindings",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if statusObject.set() {
				return statusObject.status(cmd, statusCluster.client, "text")
			}
			out := cmd.OutOrStdout()
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			var store gitops.StatusStore
			if client, err := statusCluster.client(); err == nil {
				store = &gitops.VariableStore{Client: client}
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] The status of the bindings is not shown: no client for the cluster: %v\n", err)
			}

			bindings := plan.AllGitOpsBindings()
			fmt.Fprintf(out, "=== Configured GitOps Bindings (%d) ===\n", len(bindings))
			if len(bindings) == 0 {
				fmt.Fprintln(out, "No bindings configured.")
				return nil
			}
			for _, b := range bindings {
				repo := b.EffectiveRepo()
				fmt.Fprintf(out, "Binding:   %s\n", b.Name)
				if b.IsSource() {
					fmt.Fprintf(out, "  Stack:   %s (Namespace: %s, Region: %s)\n", gitops.BindingSource(&b), b.Namespace, b.Region)
					fmt.Fprintf(out, "  Policy:  mode: %s, prune: %t\n", b.Mode(), b.Prune())
				} else {
					fmt.Fprintf(out, "  Stack:   %s (Namespace: %s, Region: %s)\n", stackDir(repo.Subpath), b.Namespace, b.Region)
					fmt.Fprintf(out, "  Policy:  mode: %s, prune: %t, verify: %t\n", b.Mode(), b.Prune(), b.Verify.Active())
					fmt.Fprintf(out, "  Repo:    %s (%s, branch: %s)\n", gitops.SanitizeURL(repo.URL), b.EffectiveProvider(), repo.Branch)
				}
				if b.Webhook != nil {
					events := b.Webhook.Events
					if len(events) == 0 {
						events = []string{"push"} // the default of the daemon
					}
					fmt.Fprintf(out, "  Webhook: events: %v, branches: %v, tags: %v\n", events, b.Webhook.FilterBranches, b.Webhook.FilterTags)
				}
				if store != nil {
					writeBindingStatus(cmd, out, store, &b)
				}
				if store != nil && withReleases {
					writeBindingReleases(cmd, out, &statusCluster, &b)
				}
				fmt.Fprintln(out)
			}
			return nil
		},
	}
	statusCluster.register(statusCmd)
	statusObject.register(statusCmd)
	statusCmd.Flags().BoolVar(&withReleases, "releases", false, "Also list the releases the stacks of each binding own, with their revisions")

	// 4. norca-deployer gitops logs
	logs := &logsFlags{}
	logsCmd := &cobra.Command{
		Use:   "logs [binding-name]",
		Short: "Display in-memory ring-buffer execution and audit logs",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			binding := ""
			if len(args) > 0 {
				binding = args[0]
			}
			return logs.run(cmd, binding)
		},
	}
	logsCmd.Flags().IntVar(&logs.tail, "tail", 50, "Number of log lines to show")
	logsCmd.Flags().BoolVarP(&logs.follow, "follow", "f", false, "Follow the logs")
	logsCmd.Flags().StringVar(&logs.addr, "addr", ":9095", "Address of the running GitOps daemon")
	logsCmd.Flags().StringVar(&logs.apiTokenEnv, "api-token-env", "NORCA_GITOPS_API_TOKEN", "Environment variable with the token of the logs API")

	cmd.AddCommand(runCmd, daemonCmd, statusCmd, logsCmd, newGitOpsPauseCmd(true), newGitOpsPauseCmd(false), newGitOpsSyncCmd(), newGitOpsCancelCmd(),
		newGitOpsDestroyCmd(), newGitOpsRollbackCmd(), newGitOpsImagesCmd())
	return cmd
}

// writeBindingStatus writes the status of a binding as the cluster keeps it.
func writeBindingStatus(cmd *cobra.Command, out io.Writer, store gitops.StatusStore, b *config.GitOpsBinding) {
	st, err := store.Load(cmd.Context(), b)
	if err != nil {
		fmt.Fprintf(out, "  Status:  not read: %v\n", err)
		return
	}
	writeStatusRows(out, st, gitops.Following(b, st), gitops.Waits(b, st))
}

// writeStatusRows writes the rows of a binding status: the part of gitops
// status that is the same for a binding of the plan and a Binding object. follows is
// the tag or branch that a push chose, and waits is why it does not run by itself.
func writeStatusRows(out io.Writer, st *gitops.BindingStatus, follows, waits string) {
	if follows != "" {
		follows += ", which a push chose"
	}
	if strings.HasSuffix(st.LastPollError, waits) {
		waits = "" // the poll says it
	}
	phase := st.Phase
	if phase == "" {
		phase = "no run yet"
	}
	if st.Paused {
		phase = gitops.PhasePaused + " (" + phase + ")"
	}
	fmt.Fprintf(out, "  Status:  %s\n", phase)
	for _, row := range []struct{ name, value string }{
		{"Follows", follows}, {"Waits", waits}, {"Seen", short(st.LastSeenCommit)}, {"Applied", short(st.LastAppliedCommit)}, {"Good", short(st.LastGoodCommit)},
		{"Operation", st.LastOperation}, {"Failed", short(st.LastFailedCommit)}, {"Error", st.LastError}, {"Paused", st.PauseReason},
		{"Poll", st.LastPollError}, {"Frozen", st.Frozen}, {"Window", windowLine(st)},
	} {
		if row.value != "" {
			fmt.Fprintf(out, "    %-9s %s\n", row.name+":", row.value)
		}
	}
	if st.ConsecutiveFailures > 0 {
		retry := "not retried until " + gitops.UntilResume
		if st.Retryable && !st.NextRetry.IsZero() {
			retry = "retried from " + st.NextRetry.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(out, "    %-9s %d in a row, %s\n", "Failures:", st.ConsecutiveFailures, retry)
	}
	for _, s := range st.Stacks {
		line := s.Stack + " " + s.Outcome
		if s.Reason != "" {
			line += ": " + s.Reason
		}
		if s.SendReason != "" {
			line += " (sent: " + s.SendReason + ")"
		}
		fmt.Fprintf(out, "    %-9s %s\n", "Stack:", line)
	}
	writeApprovalRows(out, st)
	for _, d := range st.Drifted {
		var res []string
		for _, r := range d.Resources {
			res = append(res, r.Type+" "+r.Name+" "+r.Reason)
		}
		fmt.Fprintf(out, "    %-9s %s/%s: %s\n", "Drifted:", d.Namespace, d.Release, strings.Join(res, ", "))
	}
}

// writeApprovalRows writes the releases whose deployments wait for approval,
// with the commit they hold, and a commit a deployment of which was
// rejected or replaced by a newer version.
func writeApprovalRows(out io.Writer, st *gitops.BindingStatus) {
	for i := range st.AwaitingApproval {
		fmt.Fprintf(out, "    %-9s %s waits (commit %s)\n", "Approval:", st.AwaitingApproval[i].String(), short(st.ApprovalCommit))
	}
	switch {
	case st.RejectedCommit != "" && st.Replaced():
		fmt.Fprintf(out, "    %-9s %s: replaced by a newer version; the binding waits for %s\n", "Replaced:", short(st.RejectedCommit), gitops.UntilSync)
	case st.RejectedCommit != "":
		fmt.Fprintf(out, "    %-9s %s: the binding waits for %s\n", "Rejected:", short(st.RejectedCommit), gitops.UntilSync)
	}
}

// newGitOpsPauseCmd is gitops pause and gitops resume: they stop and start
// the runs of a binding, which keeps being watched (5.4). The status is in
// the cluster, so a running daemon sees it before its next run. Resume also
// clears the failures, so a Degraded binding runs again.
func newGitOpsPauseCmd(pause bool) *cobra.Command {
	var (
		cluster  clusterFlags
		why      string
		object   objectFlag
		workbook bool
	)
	use, short := "resume [<binding>]", "Let a paused or Degraded binding run again"
	if pause {
		use, short = "pause [<binding>]", "Stop the runs of a binding; it is still watched"
	}
	long := short + "."
	if pause {
		long += ` An apply leaves a paused binding out too.`
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Long: long + `

With --workbook, the command is for the workbook of the plan (its workbook block) and takes
no name. The workbook is no binding, but an apply leaves it out while it is paused.`,
		Args: argsOrFlag(&object, &workbook),
		RunE: func(cmd *cobra.Command, args []string) error {
			if object.set() {
				return object.pause(cmd, cluster.client, pause, why)
			}
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			var binding *config.GitOpsBinding
			if workbook {
				if binding = plan.WorkbookBinding(); binding == nil {
					return fmt.Errorf("%s has no workbook: --workbook is for a plan with a workbook block", configFile)
				}
			} else {
				all := plan.AllGitOpsBindings()
				i := slices.IndexFunc(all, func(b config.GitOpsBinding) bool { return b.Name == args[0] })
				switch {
				case i >= 0:
					binding = &all[i]
				case args[0] == "workbook" && plan.Tree != nil:
					return fmt.Errorf("binding %q is not in %s. For the workbook of the plan, use --workbook in place of the name", args[0], configFile)
				default:
					return fmt.Errorf("binding %q is not in %s", args[0], configFile)
				}
			}
			client, err := cluster.client()
			if err != nil {
				return err
			}
			store := &gitops.VariableStore{Client: client}
			st, err := gitops.UpdateStatus(cmd.Context(), store, binding, func(st *gitops.BindingStatus) {
				if pause {
					st.Pause(why)
				} else {
					st.Resume()
				}
			})
			if err != nil {
				return err
			}
			switch {
			case pause && workbook:
				fmt.Fprintf(cmd.OutOrStdout(), "the workbook of the plan is paused: an apply leaves it out until gitops resume --workbook\n")
			case pause:
				fmt.Fprintf(cmd.OutOrStdout(), "binding %s paused\n", binding.Name)
			case workbook:
				fmt.Fprintf(cmd.OutOrStdout(), "the workbook of the plan is resumed: the next apply runs it\n")
			default:
				fmt.Fprintf(cmd.OutOrStdout(), "binding %s resumed: %s (gitops sync runs its branch or ref now)\n", binding.Name, nextRun(binding, st, gitops.RunsAgain(binding, st)))
			}
			return nil
		},
	}
	cluster.register(cmd)
	object.register(cmd)
	cmd.Flags().BoolVar(&workbook, "workbook", false, "The workbook of the plan, instead of a binding")
	if pause {
		cmd.Flags().StringVar(&why, "reason", "", "Why the binding is paused, for the status")
	}
	return cmd
}

// nextRun says what runs a binding by itself after a resume, which starts no run and
// ends neither a rejection nor the wait for a push. again says what runs a rejected
// version again, "" when nothing does.
func nextRun(b *config.GitOpsBinding, st *gitops.BindingStatus, again string) string {
	refused := gitops.Refused(b, st)
	if refused != "" {
		refused += ", so it runs only when there is another one"
		if again != "" {
			again = "; " + again
		}
	} else {
		again = ""
	}
	switch waits := gitops.Waits(b, st); {
	case waits != "":
		return "nothing runs it by itself: " + waits
	case b.PollInterval() <= 0 && b.Webhook == nil:
		return "nothing runs it by itself, because its polls are off and it has no webhook" + again
	case refused != "":
		return refused + again
	case b.PollInterval() > 0:
		return "its next poll runs it"
	}
	return "its next push runs it, because its polls are off"
}

// syncsAgain says that the sync command named runs a rejected version again: it runs
// the branch or ref of the binding, so not when the binding follows what a push chose.
func syncsAgain(command string, b *config.GitOpsBinding, st *gitops.BindingStatus) string {
	if gitops.Following(b, st) != "" {
		return ""
	}
	return command + " runs this one again"
}

// newGitOpsSyncCmd is gitops sync: a run of a binding now, by the daemon.
func newGitOpsSyncCmd() *cobra.Command {
	var (
		addr, apiTokenEnv string
		cluster           clusterFlags
		object            objectFlag
	)
	cmd := &cobra.Command{
		Use:   "sync <binding>",
		Short: "Have the running daemon run a binding now",
		Long: `Have the running GitOps daemon run a binding now, as a push would. It runs a
Degraded binding and a failed commit before its retry; a paused binding does
not run (gitops resume first). It runs the branch or ref that the binding names.
When the binding follows a tag or another branch that was pushed, use gitops
resume to run a failed version of it again.

With --object the Binding object gets a new sync_request, which the operator
norca-gitops serves.`,
		Args: argsOrObject(&object, cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			// With --object the Binding object is changed through the API;
			// without, the running daemon is asked: the flags of the other
			// way would do nothing.
			if object.set() {
				if err := refuseWatcherFlags(cmd); err != nil {
					return err
				}
				return object.sync(cmd, cluster.client)
			}
			if err := refuseFlags(cmd, clusterFlagNames, "needs --object: without it gitops sync asks the running daemon (--addr)"); err != nil {
				return err
			}
			base := addr
			if strings.HasPrefix(base, ":") {
				base = "127.0.0.1" + base
			}
			if !strings.Contains(base, "://") {
				base = "http://" + base
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, strings.TrimRight(base, "/")+"/v1/gitops/sync/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return err
			}
			if token := os.Getenv(apiTokenEnv); token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return fmt.Errorf("the daemon at %s: %w", addr, err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			if resp.StatusCode != http.StatusAccepted {
				return fmt.Errorf("the daemon at %s: HTTP %d: %s", addr, resp.StatusCode, strings.TrimSpace(string(body)))
			}
			fmt.Fprintf(cmd.OutOrStdout(), "binding %s scheduled; gitops logs %s shows the run\n", args[0], args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "addr", ":9095", "Address of the running GitOps daemon")
	cmd.Flags().StringVar(&apiTokenEnv, "api-token-env", "NORCA_GITOPS_API_TOKEN", "Environment variable with the token of the daemon API")
	cluster.register(cmd)
	object.register(cmd)
	return cmd
}

// planBinding is a binding of the plan by its name.
func planBinding(name string) (*config.GitOpsBinding, error) {
	plan, err := config.LoadFromFile(configFile)
	if err != nil {
		return nil, err
	}
	for _, b := range plan.AllGitOpsBindings() {
		if b.Name == name {
			return &b, nil
		}
	}
	return nil, fmt.Errorf("binding %q is not in %s", name, configFile)
}

// newGitOpsCancelCmd is gitops cancel: cancel the running operation of a
// binding's stacks (5.10); the servers stop it before its next release.
func newGitOpsCancelCmd() *cobra.Command {
	var cluster clusterFlags
	cmd := &cobra.Command{
		Use:   "cancel <binding>",
		Short: "Cancel the running operation of a binding",
		Long: `Cancel the running operation of the stack of a binding (of each stack of a workbook
binding), as the binding status names the stacks. The servers stop it before its
next release; what it applied stays, and the binding runs again on its next commit
or after gitops resume.`,
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := planBinding(args[0])
			if err != nil {
				return err
			}
			client, err := cluster.client()
			if err != nil {
				return err
			}
			st, err := (&gitops.VariableStore{Client: client}).Load(cmd.Context(), b)
			if err != nil {
				return err
			}
			names, err := gitops.CancelOperations(cmd.Context(), client, b, st)
			out := cmd.OutOrStdout()
			for _, n := range names {
				fmt.Fprintf(out, "cancelled %s\n", n)
			}
			if err == nil && len(names) == 0 {
				fmt.Fprintf(out, "the binding %s has no running operation\n", b.Name)
			}
			return err
		},
	}
	cluster.register(cmd)
	return cmd
}

// resolvedBinding is a binding of the plan with its secrets resolved, for a
// command that fetches or applies.
func resolvedBinding(name string) (*config.GitOpsBinding, error) {
	plan, err := config.LoadFromFile(configFile)
	if err != nil {
		return nil, err
	}
	bindings, err := plan.ResolvedGitOpsBindings(planResolver(plan))
	if err != nil {
		return nil, err
	}
	for i := range bindings {
		if bindings[i].Name == name {
			return &bindings[i], gitops.CheckBinding(&bindings[i])
		}
	}
	return nil, fmt.Errorf("binding %q is not in %s", name, configFile)
}

// newGitOpsDestroyCmd is gitops destroy: uninstall every release of a
// binding's stacks, by hand only, and pause the binding (5.10).
func newGitOpsDestroyCmd() *cobra.Command {
	var (
		cluster clusterFlags
		yes     bool
		object  objectFlag
	)
	cmd := &cobra.Command{
		Use:   "destroy <binding>",
		Short: "Uninstall every release of a binding's stacks and pause the binding",
		Long: `Uninstall every release the stack of a binding owns (each stack of a workbook binding,
in reverse order) through the servers' stack destroy, then pause the binding, so
that the next push or poll does not install it again; gitops resume lets it run.
Never started by a push, a poll or a drift. Without --yes it lists the releases
and asks.

With --object the stacks of a Binding object of the operator norca-gitops are
destroyed: the binding and its status are those of the object, and the
servers are asked with the token of this command (--norca-token-env), not
with one of the Binding. The token needs the right to write the status of
the object too (write-status), which is checked before anything changes.
The object is paused in its spec before anything is uninstalled (gitops
resume --object lets the operator install it again); the command waits until
the operator took the pause and runs nothing, and destroys only when the
stacks and releases are still the ones it listed. When the status is not
written after the destroy, run the command again: it writes it.

  norca-deployer gitops destroy --object team-a/web`,
		Args: argsOrObject(&object, cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if object.set() {
				return object.destroy(cmd, cluster.client, yes)
			}
			b, err := planBinding(args[0])
			if err != nil {
				return err
			}
			client, err := cluster.client()
			if err != nil {
				return err
			}
			store := &gitops.VariableStore{Client: client}
			st, err := store.Load(cmd.Context(), b)
			if err != nil {
				return err
			}
			owned, err := gitops.OwnedReleases(cmd.Context(), client, b, st)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "The binding %s owns these releases, which are uninstalled with their resources:\n", b.Name)
			for _, o := range owned {
				fmt.Fprintf(out, "  - release %s/%s of the stack %s (revision %d)\n", o.Namespace, o.Release, o.Stack, o.Revision)
			}
			if !yes && !confirmWith(cmd, "Destroy the stacks of the binding "+b.Name+"?") {
				return errors.New("not destroyed")
			}
			runner := &gitops.Runner{Client: client, Report: func(e gitops.Event) { fmt.Fprintf(out, "[%s] %s\n", e.Phase, e.Details) }}
			if err := gitops.DestroyStacks(cmd.Context(), runner, b, st); err != nil {
				return err
			}
			if _, err := gitops.UpdateStatus(cmd.Context(), store, b, (*gitops.BindingStatus).Destroyed); err != nil {
				return err
			}
			fmt.Fprintf(out, "binding %s destroyed and paused\n", b.Name)
			return nil
		},
	}
	cluster.register(cmd)
	cmd.Flags().BoolVar(&yes, "yes", false, "Destroy without asking")
	object.register(cmd)
	return cmd
}

// newGitOpsRollbackCmd is gitops rollback: apply an earlier commit of a
// binding and pause it until a new commit (5.10).
func newGitOpsRollbackCmd() *cobra.Command {
	var (
		cluster    clusterFlags
		commit     string
		treeConfig string
		object     objectFlag
	)
	cmd := &cobra.Command{
		Use:   "rollback <binding>",
		Short: "Apply the last good commit of a binding, and pause it until a new commit",
		Long: `Apply the last good commit of the binding (or --commit): the last applied one when a
later commit failed, else the one applied before the last. It is verified as a run
is, and the binding is paused until a new commit arrives, so that the next poll does
not apply the head again; gitops resume ends the pause at once. A binding that was
paused before, by gitops pause or gitops destroy, stays paused until gitops resume. A
binding whose run only plans (mode plan-only, a freeze) is not rolled back: the command
fails. A rollback of one release is rigger release rollback, or workbook rollback for a
workbook.
A Binding object of the operator is rolled back by a revert commit: --object
is refused.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if object.set() {
				return nil // refused by RunE, with its reason
			}
			return usageArgs(cobra.ExactArgs(1))(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if object.set() {
				return errObjectRollback
			}
			b, err := resolvedBinding(args[0])
			if err != nil {
				return err
			}
			client, err := cluster.client()
			if err != nil {
				return err
			}
			store := &gitops.VariableStore{Client: client}
			st, err := store.Load(cmd.Context(), b)
			if err != nil {
				return err
			}
			if commit == "" {
				commit = st.RollbackCommit()
			}
			if commit == "" {
				return errors.New("the status names no good commit to go back to: give --commit")
			}
			opts := gitops.PinnedOptions(b, commit)
			var head string
			if b.IsSource() {
				v, err := gitops.ResolveSource(cmd.Context(), client, b, "")
				if err != nil {
					return err
				}
				head = v.Version
			} else if head, err = gitops.RollbackHead(cmd.Context(), b, st); err != nil {
				return err
			}

			applier, err := treeApplier(treeConfig)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			runner := &gitops.Runner{Client: client, Tree: applier, Sources: cliSources(), Report: func(e gitops.Event) { fmt.Fprintf(out, "[%s] %s\n", e.Phase, e.Details) }}
			res, err := runner.Run(cmd.Context(), b, opts, b.Values)
			if err != nil {
				return err
			}
			if res.Outcome == gitops.OutcomePlanned {
				why := "its mode is plan-only"
				if res.Frozen != "" {
					why = "the commit is frozen: " + res.Frozen
				}
				return fmt.Errorf("binding %s: the rollback to %s only planned (%s): nothing was applied, and the status is as it was",
					b.Name, commit, why)
			}
			after, err := gitops.UpdateStatus(cmd.Context(), store, b, func(st *gitops.BindingStatus) {
				st.Succeeded(res, time.Now())
				st.RolledBack(commit, head)
			})
			switch {
			case err != nil:
				return err
			case after.PausedHead == "":
				fmt.Fprintf(out, "binding %s rolled back to %s; it stays paused until gitops resume\n", b.Name, commit)
			default:
				fmt.Fprintf(out, "binding %s rolled back to %s and paused until a new commit\n", b.Name, commit)
			}
			return nil
		},
	}
	cluster.register(cmd)
	object.register(cmd)
	cmd.Flags().StringVar(&commit, "commit", "", "The commit to apply (default: the last good one)")
	cmd.Flags().StringVar(&treeConfig, "workbook-config", "", treeConfigUsage)
	return cmd
}

// writeBindingReleases writes the releases the stacks of a binding own.
func writeBindingReleases(cmd *cobra.Command, out io.Writer, cluster *clusterFlags, b *config.GitOpsBinding) {
	client, err := cluster.client()
	if err != nil {
		return
	}
	st, err := (&gitops.VariableStore{Client: client}).Load(cmd.Context(), b)
	if err != nil {
		return
	}
	owned, err := gitops.OwnedReleases(cmd.Context(), client, b, st)
	if err != nil {
		fmt.Fprintf(out, "  Releases: not read: %v\n", err)
		return
	}
	for _, o := range owned {
		fmt.Fprintf(out, "  Release: %s/%s (stack %s): revision %d, %s\n", o.Namespace, o.Release, o.Stack, o.Revision, o.Phase)
	}
}

// newGitOpsImagesCmd is gitops images: the pending image updates of a
// binding (gitops-rigger-design.md 5.11), and the deletion of one by hand.
func newGitOpsImagesCmd() *cobra.Command {
	var (
		cluster clusterFlags
		remove  string
	)
	cmd := &cobra.Command{
		Use:   "images <binding>",
		Short: "Show the pending image updates of a binding, or delete one",
		Long: `Show the markers of pending image updates of a binding: written by an image updater
when it opens a pull request (proposed) and when it is merged (applying); cleared by the
daemon once the image runs at its new tag in a healthy deployment; marked failed when the
operation or the test of it failed, so the updater does not propose it again. --delete
IMAGE removes the marker of an image by hand, after a failure was dealt with.`,
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := planBinding(args[0])
			if err != nil {
				return err
			}
			client, err := cluster.client()
			if err != nil {
				return err
			}
			entries, err := gitops.LoadImageUpdates(cmd.Context(), client, b)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if remove != "" {
				kept := entries[:0]
				for _, u := range entries {
					if u.Image != remove {
						kept = append(kept, u)
					}
				}
				if len(kept) == len(entries) {
					return fmt.Errorf("the binding %s has no pending update of the image %s", b.Name, remove)
				}
				if err := gitops.SaveImageUpdates(cmd.Context(), client, b, kept); err != nil {
					return err
				}
				fmt.Fprintf(out, "the marker of the image %s is deleted\n", remove)
				return nil
			}
			if len(entries) == 0 {
				fmt.Fprintf(out, "the binding %s has no pending image update\n", b.Name)
				return nil
			}
			for _, u := range entries {
				fmt.Fprintf(out, "%s  %s", u.String(), u.State)
				if u.Failures > 0 {
					fmt.Fprintf(out, " (%d failures: %s)", u.Failures, u.LastError)
				}
				if u.PullRequest != "" {
					fmt.Fprintf(out, "  %s", u.PullRequest)
				}
				fmt.Fprintln(out)
			}
			return nil
		},
	}
	cluster.register(cmd)
	cmd.Flags().StringVar(&remove, "delete", "", "Delete the marker of this image by hand")
	return cmd
}

// windowLine says when a binding that waits for its change window applies.
func windowLine(st *gitops.BindingStatus) string {
	if st.WindowWait.IsZero() {
		return ""
	}
	return "outside the change window: applies when it opens at " + st.WindowWait.Local().Format(time.RFC3339)
}
