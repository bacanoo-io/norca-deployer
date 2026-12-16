// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
)

// systemNamespace is the operations namespace of the Norca operators: the
// namespace of the lease and of the workbook bindings by default.
const systemNamespace = "norca-system"

// logEvery is how often the log of the runs is written to the program's.
const logEvery = time.Second

// regionEnv is the variable of the task environment with the region of the
// job (taskenv.Region in Norca).
const regionEnv = "NORCA_REGION"

// localRegion is the region the operator serves: the one of the task
// environment, else the one the local agent reports (a run outside a job, with
// a token the agent resolves). A workload identity is no ACL secret, so as a
// job the agent endpoint cannot be asked.
func localRegion(fromEnv string, fromAgent func() (string, error)) (string, error) {
	if fromEnv != "" {
		return fromEnv, nil
	}

	region, err := fromAgent()
	if err != nil {
		return "", fmt.Errorf("the region of the local agent (%s is not set): %w", regionEnv, err)
	}

	if region == "" {
		return "", fmt.Errorf("the region of the local agent is unknown: %s is not set and the agent reports none", regionEnv)
	}

	return region, nil
}

// Settings are the flags of norca-gitops (design 5.3).
type Settings struct {
	Namespace         string
	WorkbookNamespace string
	LeaseNamespace    string
	Listen            string
	MetricsAddr       string
	LogLevel          string
	Workers           int
	Resync            time.Duration
	LeaderElection    bool
	AllowFileURLs     bool
	DataDir           string
}

func (s *Settings) register(fs *flag.FlagSet) {
	fs.StringVar(&s.Namespace, "namespace", "*", `namespace of the Binding objects ("*": every namespace the token can read)`)
	fs.StringVar(&s.WorkbookNamespace, "workbook-namespace", systemNamespace, "the only namespace whose Bindings may be workbook bindings (a workbook binding writes into many namespaces)")
	fs.IntVar(&s.Workers, "workers", 2, "Bindings reconciled at once")
	fs.DurationVar(&s.Resync, "resync", 10*time.Minute, "time between two full looks at every Binding")
	fs.BoolVar(&s.LeaderElection, "leader-election", false, "run several instances, one of them active")
	fs.StringVar(&s.LeaseNamespace, "lease-namespace", systemNamespace, "namespace of the leader election lease")
	fs.StringVar(&s.Listen, "listen", "", "address of the endpoints /webhook, /healthz, /healthz/leader and /metrics (empty: off)")
	fs.StringVar(&s.MetricsAddr, "metrics-addr", "", "address of an endpoint with /metrics only, the series /metrics of -listen has (empty: off)")
	fs.StringVar(&s.LogLevel, "log-level", "info", "log level: debug, info, warn or error")
	fs.StringVar(&s.DataDir, "data-dir", defaultDataDir(), "the directory the operator keeps the sources of the stacks in between its runs (default: data/ of NORCA_ALLOC_DIR; empty: a temporary one for each pack)")
	fs.BoolVar(&s.AllowFileURLs, "allow-file-urls", false, "take Bindings whose repository, or a source of whose stacks, is a file:// URL or a local path: a repository on the operator's host, which every Binding author may then read (off: such a Binding is Degraded, such a source refused)")
}

// defaultDataDir is the data directory of the operator's allocation,
// which a restart of its task keeps: data/ of NORCA_ALLOC_DIR; "" outside
// a task.
func defaultDataDir() string {
	if dir := os.Getenv(allocDirEnv); dir != "" {
		return filepath.Join(dir, "data")
	}

	return ""
}

// sourceCache is the cache of the sources of the stacks in the data
// directory; "" without one.
func (s *Settings) sourceCache() string {
	if s.DataDir == "" {
		return ""
	}

	return filepath.Join(s.DataDir, "rigger-sources")
}

// sources are where the runs of the operator fetch the sources of their
// stacks: into the cache of the data directory, with the credentials of
// each Binding only. A source on the operator's host (a file:// URL, a
// path; the copy of another Binding's repository in the cache among them)
// is read only with -allow-file-urls, as a Binding's repository is.
func (s *Settings) sources() gitops.Sources {
	return gitops.Sources{Cache: s.sourceCache(), AllowLocal: s.AllowFileURLs}
}

// allocDirEnv is the directory of the operator's allocation in its task
// environment.
const allocDirEnv = "NORCA_ALLOC_DIR"

func (s *Settings) validate() error {
	switch {
	case s.Namespace == "":
		return errors.New("-namespace must not be empty")
	case s.WorkbookNamespace == "":
		return errors.New("-workbook-namespace must not be empty")
	case s.LeaderElection && s.LeaseNamespace == "":
		return errors.New("-lease-namespace must not be empty")
	case s.Workers < 1:
		return errors.New("-workers must be at least 1")
	case s.Resync <= 0:
		return errors.New("-resync must be positive")
	}

	return nil
}

// Run runs norca-gitops with the arguments until ctx ends. version is the
// version of the binary. The Norca API is read from the environment
// (NORCA_ADDR, NORCA_TOKEN); as a job, NORCA_ADDR is the task API socket and
// NORCA_TOKEN the workload identity.
func Run(ctx context.Context, args []string, version string) error {
	var s Settings

	fs := flag.NewFlagSet(controllerName, flag.ContinueOnError)
	s.register(fs)
	showVersion := fs.Bool("version", false, "print the version and exit")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if fs.NArg() > 0 {
		return fmt.Errorf("%s takes no arguments, got %q", controllerName, fs.Args())
	}

	if *showVersion {
		fmt.Println(version)
		return nil
	}

	if err := s.validate(); err != nil {
		return err
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(s.LogLevel)); err != nil {
		return fmt.Errorf("log level: %w", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	conf := api.DefaultConfig()

	client, err := controller.NewAPIClient()
	if err != nil {
		return fmt.Errorf("Norca API: %w", err)
	}

	// One operator per region: its own, the local agent's (design 6b, point
	// 4). No flag can point it at another.
	region, err := localRegion(os.Getenv(regionEnv), client.Agent().Region)
	if err != nil {
		return err
	}

	metrics := controller.NewTextMetrics()

	var election *controller.LeaderElectionConfig
	if s.LeaderElection {
		election = &controller.LeaderElectionConfig{Namespace: s.LeaseNamespace, ReleaseOnCancel: true}
	}

	cfg := controllerConfig{
		Backend:           controller.NewBackend(client),
		Secrets:           &APISecrets{Client: client},
		AgentAddr:         conf.Address,
		AgentToken:        conf.SecretID,
		AgentTLS:          conf.TLSConfig,
		Region:            region,
		Namespace:         s.Namespace,
		WorkbookNamespace: s.WorkbookNamespace,
		AllowFileURLs:     s.AllowFileURLs,
		Sources:           s.sources(),
		Workers:           s.Workers,
		Resync:            s.Resync,
		LeaderElection:    election,
		Version:           version,
		Logger:            logger,
		Metrics:           metrics,
	}

	// The operator's own job, as the task environment names it.
	if self := (*tree.WatchConfig)(nil).SelfJob(); self != nil {
		cfg.Self = *self
	}

	c, err := newBindingController(cfg)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	// The servers and the log forwarder end with ctx; cancel first, so they
	// end when the controller fails too.
	defer func() {
		cancel()
		wg.Wait()
	}()

	if s.Listen != "" {
		ln, err := listen(ctx, s.Listen, "webhook and health")
		if err != nil {
			return err
		}

		serve(ctx, &wg, ln, newMux(c), logger, "webhook and health")
	}

	if s.MetricsAddr != "" {
		ln, err := listen(ctx, s.MetricsAddr, "metrics")
		if err != nil {
			return err
		}

		mux := http.NewServeMux()
		mux.Handle("/metrics", c.metricsHandler())
		serve(ctx, &wg, ln, mux, logger, "metrics")
	}

	wg.Go(func() { forwardLog(ctx, c.ring, logger, logEvery) })

	logger.Info("norca-gitops started", "version", version, "namespace", s.Namespace, "region", region,
		"workbook_namespace", s.WorkbookNamespace, "job", cfg.Self.Job, "allow_file_urls", s.AllowFileURLs)

	return c.ctrl.Run(ctx)
}

// forwardLog writes the entries of the log of the runs to the log of the
// program every interval until ctx ends, and once more then: the logs of
// the runs are the logs of the operator's job. A failure or a warning is
// logged as a warning.
func forwardLog(ctx context.Context, ring *gitops.RingLogger, logger *slog.Logger, every time.Duration) {
	var after uint64

	flush := func() {
		entries, last, missed, _ := ring.Since(after, "")
		if missed > 0 {
			logger.Warn("entries of the log of the runs were dropped before they were written", "count", missed)
		}

		for i := range entries {
			logEntry(logger, &entries[i])
		}

		after = max(after, last)
	}

	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			flush()
			return
		case <-ticker.C:
			flush()
		}
	}
}

// logEntry writes an entry of the log of the runs.
func logEntry(logger *slog.Logger, e *gitops.LogEntry) {
	level := slog.LevelInfo
	if e.Phase == "FAILED" || e.Phase == "WARN" || e.Error != "" {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{slog.String("binding", e.BindingName), slog.String("trigger", e.Trigger), slog.String("phase", e.Phase)}
	for _, a := range []struct{ key, value string }{
		{"commit", e.CommitSHA}, {"stack", e.Stack}, {"operation", e.Operation}, {"error", e.Error},
	} {
		if a.value != "" {
			attrs = append(attrs, slog.String(a.key, a.value))
		}
	}

	if e.DurationMs > 0 {
		attrs = append(attrs, slog.Int64("duration_ms", e.DurationMs))
	}

	logger.LogAttrs(context.Background(), level, e.Details, attrs...)
}
