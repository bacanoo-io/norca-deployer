// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// defaultWatchTokenEnv is the environment variable with the token of the
// API of tree watch.
const defaultWatchTokenEnv = "NORCA_WORKBOOK_API_TOKEN" //nolint:gosec // G101: the name of a variable, not a token

// watchFlags are the flags of tree watch.
type watchFlags struct {
	tree       treeFlags
	listen     string
	mode       string
	noPoll     bool
	useLogin   bool
	allowLocal bool
}

// newTreeWatchCmd is tree watch: the GitOps controller with the one tree
// binding of the watch block of the startup configuration (design §11a).
func newTreeWatchCmd() *cobra.Command {
	f := &watchFlags{}
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Keep the platform on a workbook in Git: watch, plan and apply it continuously",
		Long: `Run the watcher of a workbook: the workbook binding of the watch block of the startup
configuration is polled and triggered by webhooks, and each new commit is
planned and applied in the order of the workbook, as the policy of the binding
allows. Drift is checked, and healed for the kinds the policy names.

The watcher never applies, heals or prunes its own job (watch.self, or the
job of the task environment when it runs as a Norca job).

API (token from api_token_env, default ` + defaultWatchTokenEnv + `; without one, loopback only):
  POST /v1/workbook/webhook   GET /healthz   GET /v1/workbook/status|runs|logs|drift
  POST /v1/workbook/sync|pause|resume   GET /metrics`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return f.run(cmd)
		},
	}

	fl := cmd.Flags()
	fl.StringVar(&f.tree.config, "config", "", "The startup configuration with the watch block (default: "+tree.ConfigEnv+", then ./"+tree.DefaultConfigFile+")")
	fl.StringVar(&f.tree.region, "region", "", "The region of the endpoint (default: the binding's region, else the only region of the startup configuration)")
	fl.StringVar(&f.tree.server, "server", "", "Norca HTTP API URL (default: the region's address, NORCA_ADDR, then http://127.0.0.1:4646)")
	fl.StringVar(&f.tree.tokenEnv, "norca-token-env", "", "Environment variable with the Norca ACL token (default: the region's token, then NORCA_TOKEN)")
	fl.StringVar(&f.tree.caCert, "norca-ca-cert", "", "CA certificate file of the Norca API (default: the region's, then NORCA_CACERT)")
	fl.BoolVar(&f.tree.insecure, "norca-insecure-skip-tls-verify", false, "Do not verify the certificate of the Norca API")
	fl.StringVar(&f.tree.placement, "placement", "", "Where this process runs: auto, local, proxy or node (default: the placement of the startup configuration)")
	fl.StringVar(&f.tree.proxy, "proxy", "", "A proxy block of the startup configuration the API is reached through, or none")
	fl.StringVar(&f.listen, "listen", "", "Listen address of the API (default: watch.listen, then "+tree.DefaultWatchListen+")")
	fl.StringVar(&f.mode, "mode", "", "apply or plan-only: wins over the policy's mode (plan-only for a first run)")
	fl.BoolVar(&f.noPoll, "no-poll", false, "Do not poll the Git host: run on webhooks only")
	fl.BoolVar(&f.useLogin, "use-login-credentials", false, useLoginUsage)
	fl.BoolVar(&f.allowLocal, "allow-local-sources", false, allowLocalUsage)
	return cmd
}

// watchSetup is what the startup configuration gives tree watch.
type watchSetup struct {
	cfg           *tree.Config
	bindings      []config.GitOpsBinding
	notifications []config.GitOpsNotification
	client        *gitops.HTTPClient
	self          *tree.SelfJob
}

// load reads the startup configuration and builds the binding (its secrets
// resolved), the notifications and the client of the region: at the start
// and on each reload.
func (f *watchFlags) load(cmd *cobra.Command) (*watchSetup, error) {
	cfg, warnings, err := tree.LoadConfig(f.tree.config, "")
	if err != nil {
		return nil, err
	}
	for _, w := range warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
	}
	if cfg.Watch == nil {
		return nil, usageError{errors.New("the startup configuration has no watch block: it names the workbook binding to watch (doc/workbook-watch.md)")}
	}

	b := cfg.Watch.Binding()
	if f.mode != "" {
		if f.mode != config.GitOpsModeApply && f.mode != config.GitOpsModePlanOnly {
			return nil, usageError{fmt.Errorf("--mode %q: apply or plan-only", f.mode)}
		}
		b = *b.WithMode(f.mode)
	}

	region, err := cfg.Region(firstOf(f.tree.region, b.Region))
	if err != nil {
		return nil, err
	}
	// Every region is its own cluster: the endpoint of one region never
	// serves a binding of another.
	if b.Region != "" && b.Region != region.Name {
		return nil, usageError{fmt.Errorf("--region %s: the binding %s is of the region %s: every region is its own cluster; "+
			"watch it with the region block of %s", region.Name, b.Name, b.Region, b.Region)}
	}
	if b.Region == "" {
		b.Region = region.Name
	}

	bindings, notifications, err := config.ResolveGitOps(cfg.Dir(), []config.GitOpsBinding{b}, cfg.Watch.Notifications, secretResolver())
	if err != nil {
		return nil, err
	}
	if err := gitops.CheckBinding(&bindings[0]); err != nil {
		return nil, err
	}

	client, err := f.tree.client(&treeSetup{cfg: cfg, region: region}, region.TokenSource())
	if err != nil {
		return nil, err
	}
	return &watchSetup{cfg: cfg, bindings: bindings, notifications: notifications, client: client, self: cfg.Watch.SelfJob()}, nil
}

func (f *watchFlags) run(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	s, err := f.load(cmd)
	if err != nil {
		return err
	}
	cfg := s.cfg
	git, err := gitPath(cmd, cfg)
	if err != nil {
		return err
	}

	applier := &tree.BindingApplier{Deployer: buildVersion(), Config: cfg, Self: s.self}
	size := cfg.Watch.LogBufferSize
	if size == 0 {
		size = 500
	}
	tlsCert, tlsKey := "", ""
	if cfg.Watch.TLSCert != "" {
		tlsCert, tlsKey = cfg.Path(cfg.Watch.TLSCert), cfg.Path(cfg.Watch.TLSKey)
	}
	listen := firstOf(f.listen, cfg.Watch.Listen, tree.DefaultWatchListen)

	logger := gitops.NewRingLogger(size)
	d := gitops.NewDaemon(gitops.DaemonConfig{
		ListenAddr:    listen,
		Bindings:      s.bindings,
		Logger:        logger,
		Client:        s.client,
		Debounce:      cfg.Watch.DebounceDuration(),
		APIToken:      os.Getenv(firstOf(cfg.Watch.APITokenEnv, defaultWatchTokenEnv)),
		TLSCertFile:   tlsCert,
		TLSKeyFile:    tlsKey,
		Store:         &gitops.VariableStore{Client: s.client},
		ErrOut:        cmd.ErrOrStderr(),
		NoPoll:        f.noPoll,
		Tree:          applier,
		Notifications: s.notifications,
		GitPath:       git,
		TreeAPI:       true,
		Sources:       daemonSources(f.useLogin, f.allowLocal),
	})

	bound := &s.bindings[0]
	poll := "off"
	if every := bound.PollInterval(); every > 0 && !f.noPoll {
		poll = every.String()
	}
	fmt.Fprintf(out, "=== Norca Deployer Workbook Watch ===\n")
	fmt.Fprintf(out, "Listening on: %s\n", listen)
	fmt.Fprintf(out, "Binding %s: region %q, mode %s, poll %s (%s)\n", bound.Name, bound.Region, bound.Mode(), poll, gitops.BindingSource(bound))
	if s.self != nil {
		fmt.Fprintf(out, "Own job: %s (never applied, healed or pruned by the watcher)\n", s.self)
	}
	fmt.Fprintf(out, "Notifications: %d\n", len(s.notifications))

	// SIGHUP reads the startup configuration again.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	done := make(chan struct{})
	defer func() { signal.Stop(hup); close(done) }()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-hup:
				f.reload(cmd, d, applier, logger, cfg)
			}
		}
	}()
	return serveDaemon(out, d)
}

// reload reads the startup configuration again (SIGHUP) and hands the
// binding, the notifications, the client (a new token) and the values,
// limits and own job of the new configuration to the running watcher. A
// configuration that can't be read changes nothing. first is the
// configuration the watcher started with: what differs from it in the
// keys only a restart changes is warned about.
func (f *watchFlags) reload(cmd *cobra.Command, d *gitops.Daemon, applier *tree.BindingApplier, logger *gitops.RingLogger, first *tree.Config) {
	logEntry := func(phase, details string, err error) {
		e := gitops.LogEntry{BindingName: d.Bindings()[0].Name, Trigger: "reload", Phase: phase, Details: details}
		if err != nil {
			e.Error = err.Error()
		}
		logger.Log(e)
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "[ERROR] %s: %v\n", details, err)
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n", details)
		}
	}

	s, err := f.load(cmd)
	if err != nil {
		logEntry("FAILED", "The startup configuration was not reloaded; the watcher goes on with the one it had", err)
		return
	}
	restart, err := d.Reload(gitops.Reload{
		Bindings: s.bindings, Notifications: s.notifications,
		Client: s.client, Store: &gitops.VariableStore{Client: s.client},
	})
	if err != nil {
		logEntry("FAILED", "The startup configuration was not reloaded; the watcher goes on with the one it had", err)
		return
	}
	applier.SetConfig(s.cfg, s.self)
	restart = append(restart, restartOnly(first.Watch, s.cfg.Watch)...)
	if !reflect.DeepEqual(first.Git, s.cfg.Git) || !reflect.DeepEqual(first.Proxies, s.cfg.Proxies) {
		restart = append(restart, "the git and proxy blocks (the path to the Git host)")
	}
	details := "The startup configuration is reloaded: the binding, its policy, the notifications, the tokens, values and limits"
	if len(restart) > 0 {
		details += "; changed but only a restart applies them: " + strings.Join(restart, ", ")
	}
	logEntry("RELOAD", details, nil)
}

// restartOnly names the keys of the watch block that differ and that only
// a restart changes.
func restartOnly(a, b *tree.WatchConfig) []string {
	var keys []string
	for _, k := range []struct {
		name     string
		old, now string
	}{
		{"listen", a.Listen, b.Listen},
		{"api_token_env", a.APITokenEnv, b.APITokenEnv},
		{"tls_cert", a.TLSCert, b.TLSCert},
		{"tls_key", a.TLSKey, b.TLSKey},
		{"debounce", a.Debounce, b.Debounce},
		{"log_buffer_size", fmt.Sprint(a.LogBufferSize), fmt.Sprint(b.LogBufferSize)},
	} {
		if k.old != k.now {
			keys = append(keys, k.name)
		}
	}
	return keys
}

// watchClientFlags are the flags of the commands that talk to a running
// tree watch.
type watchClientFlags struct {
	addr        string
	apiTokenEnv string
}

func (f *watchClientFlags) register(cmd *cobra.Command, required bool) {
	usage := "Address of the running workbook watch (host:port, :port or a URL)"
	def := ""
	if required {
		def = tree.DefaultWatchListen
	} else {
		usage += "; without it the status is read from the cluster"
	}
	cmd.Flags().StringVar(&f.addr, "addr", def, usage)
	cmd.Flags().StringVar(&f.apiTokenEnv, "api-token-env", defaultWatchTokenEnv, "Environment variable with the token of the watcher's API")
}

// call sends a request to the running watcher and returns its answer;
// another status than want is an error.
func (f *watchClientFlags) call(cmd *cobra.Command, method, path string, want int) ([]byte, error) {
	req, err := http.NewRequestWithContext(cmd.Context(), method, daemonURL(f.addr, path), nil)
	if err != nil {
		return nil, err
	}
	if token := os.Getenv(f.apiTokenEnv); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the watcher at %s: %w", f.addr, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("the watcher at %s: %w", f.addr, err)
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("the watcher at %s: HTTP %d: %s", f.addr, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// newTreeSyncCmd is tree sync: a run of the watcher now.
func newTreeSyncCmd() *cobra.Command {
	var (
		f      watchClientFlags
		conn   treeFlags
		object objectFlag
	)
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Have the running workbook watch run now",
		Long: `Have the running workbook watch run now, as a push would. It runs a Degraded
binding and a failed commit before its retry; a paused watcher does not run
(workbook resume first). It runs the branch or ref that the watch block names.
When the watch follows a tag or another branch that was pushed, use workbook
resume to run a failed version of it again.

With --object the Binding object of a workbook (in norca-system) gets a new
sync_request, which the operator norca-gitops serves; the API is reached as the
other workbook commands reach it, through the region block of the startup
configuration (--config, --region) and its placement.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if object.set() {
				if err := refuseWatcherFlags(cmd); err != nil {
					return err
				}
				return object.sync(cmd, conn.objectClient)
			}
			// Without --object the running watcher is asked: the cluster is
			// not reached.
			if err := refuseFlags(cmd, slices.Concat([]string{"config", "region"}, endpointFlags),
				"needs --object: without it workbook sync asks the running watcher (--addr)"); err != nil {
				return err
			}
			if _, err := f.call(cmd, http.MethodPost, "/v1/workbook/sync", http.StatusAccepted); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "run scheduled; workbook status --addr shows it")
			return nil
		},
	}
	f.register(cmd, true)
	conn.registerObject(cmd, "The startup configuration whose region block reaches the API, with --object (default: "+tree.ConfigEnv+", then ./"+tree.DefaultConfigFile+" if there)")
	object.register(cmd)
	return cmd
}

// endpointFlags are the flags of how a workbook command reaches the API
// (treeFlags.registerEndpoint).
var endpointFlags = []string{"server", "norca-token-env", "norca-ca-cert", "norca-insecure-skip-tls-verify", "placement", "proxy"}

// refuseFlags is a usage error for the first of the flags names that is set:
// it would do nothing (why).
func refuseFlags(cmd *cobra.Command, names []string, why string) error {
	for _, name := range names {
		if cmd.Flags().Changed(name) {
			return usageError{fmt.Errorf("--%s %s", name, why)}
		}
	}
	return nil
}

// refuseWatcherFlags refuses the flags that name a running watcher or daemon, for a command that
// changes the Binding object.
func refuseWatcherFlags(cmd *cobra.Command) error {
	return refuseFlags(cmd, []string{"addr", "api-token-env"}, "has no effect with --object: the Binding object is changed")
}

// newTreePauseCmd is tree pause and tree resume: they stop and start the
// applies of the watcher, which keeps watching and reporting. With --addr
// the running watcher changes its binding status; without, the status in
// the cluster is changed directly, for a watcher that is down.
func newTreePauseCmd(pause bool) *cobra.Command {
	var (
		f   watchClientFlags
		why string

		conn   treeFlags
		object objectFlag
	)
	use, short := "resume", "Let a paused or Degraded workbook watch apply again"
	if pause {
		use, short = "pause", "Stop the applies of workbook watch; it keeps watching"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if object.set() {
				if err := refuseWatcherFlags(cmd); err != nil {
					return err
				}
				return object.pause(cmd, conn.objectClient, pause, why)
			}
			// Without --object the binding and its region are those of the
			// watch block; with --addr the running watcher changes its status
			// and the cluster is not reached.
			if err := refuseFlags(cmd, []string{"region"}, "needs --object: without it the region is that of the watch block"); err != nil {
				return err
			}
			if f.addr != "" {
				if err := refuseFlags(cmd, slices.Concat([]string{"config"}, endpointFlags),
					"has no effect with --addr: the running watcher changes its status"); err != nil {
					return err
				}
			}
			path := "/v1/workbook/resume"
			if pause {
				path = "/v1/workbook/pause?" + url.Values{"reason": {why}}.Encode()
			}
			var st gitops.BindingStatus
			// A running watcher does not say whether it polls.
			next := "its next poll runs it, or its next push if its polls are off"
			if f.addr != "" {
				body, err := f.call(cmd, http.MethodPost, path, http.StatusOK)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(body, &st); err != nil {
					return fmt.Errorf("the answer of the watcher: %w", err)
				}
				if st.RejectedCommit != "" {
					next = "a deployment of the commit " + shortSHA(st.RejectedCommit) + " was " + st.RejectedText() + ", so it runs only when there is another one"
				}
			} else {
				b, err := pauseInCluster(cmd, &conn, pause, why, &st)
				if err != nil {
					return err
				}
				next = nextRun(b, &st, syncsAgain("workbook sync", b, &st))
			}
			if pause {
				fmt.Fprintf(cmd.OutOrStdout(), "workbook watch %s paused: it keeps watching and reporting\n", st.Binding)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "workbook watch %s resumed: %s (workbook sync runs its branch or ref now)\n", st.Binding, next)
			}
			return nil
		},
	}
	f.register(cmd, false)
	conn.registerObject(cmd, "The startup configuration: its watch block names the binding whose status in the cluster is changed; "+
		"its region block reaches the API (with --object too)")
	object.register(cmd)
	if pause {
		cmd.Flags().StringVar(&why, "reason", "", "Why the watcher is paused, for the status")
	}
	return cmd
}

// pauseInCluster pauses or resumes the binding of the watch block in its
// status in the cluster, reached through the region of the binding (the
// endpoint flags of tf winning).
func pauseInCluster(cmd *cobra.Command, tf *treeFlags, pause bool, why string, st *gitops.BindingStatus) (*config.GitOpsBinding, error) {
	cfg, _, err := tree.LoadConfig(tf.config, "")
	if err != nil {
		return nil, err
	}
	if cfg.Watch == nil {
		return nil, usageError{errors.New("give --addr of the running watcher, or a startup configuration with a watch block")}
	}
	b := cfg.Watch.Binding()
	region, err := cfg.Region(b.Region)
	if err != nil {
		return nil, err
	}
	client, err := tf.client(&treeSetup{cfg: cfg, region: region}, region.TokenSource())
	if err != nil {
		return nil, err
	}
	cur, err := gitops.UpdateStatus(cmd.Context(), &gitops.VariableStore{Client: client}, &b, func(st *gitops.BindingStatus) {
		if pause {
			st.Pause(why)
		} else {
			st.Resume()
		}
	})
	if err != nil {
		return nil, err
	}
	*st = *cur
	return &b, nil
}

// watchStatus shows the state of a running tree watch.
func watchStatus(cmd *cobra.Command, f *watchClientFlags, format string) error {
	body, err := f.call(cmd, http.MethodGet, "/v1/workbook/status", http.StatusOK)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if format == "json" {
		_, err := out.Write(body)
		return err
	}
	var res gitops.TreeWatchStatus
	if err := json.Unmarshal(body, &res); err != nil {
		return fmt.Errorf("the answer of the watcher: %w", err)
	}
	fmt.Fprintf(out, "Binding %s: %s, mode %s (%s)\n", res.Binding, res.State, res.Mode, res.Source)
	if res.StatusError != "" {
		fmt.Fprintf(out, "The binding status was not read: %s\n", res.StatusError)
		return nil
	}
	st := res.Status
	if st == nil {
		return nil
	}
	if st.Paused {
		fmt.Fprintf(out, "Paused%s\n", reasonSuffix(st.PauseReason))
	}
	if st.Frozen != "" {
		fmt.Fprintf(out, "Frozen: %s (only planned until a commit removes the freeze file)\n", st.Frozen)
	}
	if line := windowLine(st); line != "" {
		fmt.Fprintf(out, "Waiting: %s\n", line)
	}
	if ref := st.Followed(); ref != "" {
		fmt.Fprintf(out, "Follows: %s, which a push chose\n", ref)
	}
	if st.LastPollError != "" {
		fmt.Fprintf(out, "Last poll: %s\n", st.LastPollError)
	}
	fmt.Fprintf(out, "Phase %s; last seen %s, last applied %s, last good %s\n",
		firstOf(st.Phase, "-"), shortSHA(st.LastSeenCommit), shortSHA(st.LastAppliedCommit), shortSHA(st.LastGoodCommit))
	if st.LastError != "" {
		fmt.Fprintf(out, "Last error (%d in a row): %s\n", st.ConsecutiveFailures, st.LastError)
	}
	for i := range st.AwaitingApproval {
		fmt.Fprintf(out, "Awaiting approval: %s (commit %s)\n", st.AwaitingApproval[i].String(), shortSHA(st.ApprovalCommit))
	}
	if st.RejectedCommit != "" {
		fmt.Fprintf(out, "Not applied: a deployment of the commit %s was %s; the watch waits for a new commit or workbook sync, which runs its branch or ref\n",
			shortSHA(st.RejectedCommit), st.RejectedText())
	}
	for _, so := range st.Stacks {
		line := fmt.Sprintf("  %-28s %s", so.Stack, so.Outcome)
		if so.Reason != "" {
			line += ": " + so.Reason
		}
		fmt.Fprintln(out, line)
	}
	if n := len(st.Drifted); n > 0 {
		fmt.Fprintf(out, "%d drifted releases (GET /v1/workbook/drift)\n", n)
	}
	return nil
}

func reasonSuffix(r string) string {
	if r == "" {
		return ""
	}
	return ": " + r
}

// shortSHA is the first 12 characters of a commit, or - for none.
func shortSHA(c string) string {
	switch {
	case c == "":
		return "-"
	case len(c) > 12:
		return c[:12]
	}
	return c
}
