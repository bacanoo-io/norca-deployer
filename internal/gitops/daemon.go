// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// MaxWebhookBytes is the largest payload of the providers.
const MaxWebhookBytes = 25 << 20

// refusedLogEvery is how often a refused webhook request is logged at
// most: anyone can send them, and the log is shared with the runs.
const refusedLogEvery = time.Minute

// WebhookReaders bounds the webhook bodies read at once: a body is read
// before its signature can be checked, so the requests of a stranger must
// not hold the memory of many of them.
const WebhookReaders = 8

// DefaultMaintainEvery is how often the daemon runs its maintenance
// (DaemonConfig.Maintain) when the configuration does not say.
const DefaultMaintainEvery = time.Hour

// PhaseMaintain is the phase of the log entries of the maintenance of the
// daemon, and triggerMaintenance their trigger.
const (
	PhaseMaintain      = "MAINTAIN"
	triggerMaintenance = "maintenance"
)

// DaemonConfig holds parameters for running the GitOps background daemon.
type DaemonConfig struct {
	ListenAddr string

	// Bindings have their secrets resolved.
	Bindings []config.GitOpsBinding
	Logger   *RingLogger
	Client   APIClient
	Debounce time.Duration

	// APIToken protects the logs and the status. Without it they answer
	// only on the loopback interface.
	APIToken string

	// TLSCertFile and TLSKeyFile serve HTTPS.
	TLSCertFile string
	TLSKeyFile  string
	// Store keeps the status of the bindings; nil keeps it in memory.
	Store StatusStore
	// ErrOut is the error output of the program (Reconciler.SetErrorOutput).
	ErrOut io.Writer
	// NoPoll turns the polls of all bindings off.
	NoPoll bool
	// Tree runs the tree bindings.
	Tree TreeApplier
	// Notifications are the outgoing webhooks, their URLs resolved.
	Notifications []config.GitOpsNotification
	// GitPath is the hop of the connection layer to the Git servers.
	GitPath *netpath.Path
	// TreeAPI serves the API of tree watch (/v1/workbook/...) for the first
	// binding, a tree binding.
	TreeAPI bool
	// Sources are where the runs fetch the sources of their stacks.
	Sources Sources
	// Maintain, when set, runs when the daemon starts and then every
	// MaintainEvery (DefaultMaintainEvery if zero) until it shuts down,
	// whatever the bindings do: norca-deployer keeps the link CA of region
	// links with it. What it reports is logged; an empty report is a pass
	// with nothing to say, and an error is logged as a failure.
	Maintain      func(ctx context.Context) (string, error)
	MaintainEvery time.Duration
	// NodeCheck, when set, compares the nodes with the plan, in a loop of its
	// own beside Maintain: when the daemon starts and then NodeCheckEvery
	// (DefaultMaintainEvery if zero) after the end of each check. The daemon
	// logs what it found, sends node-drifted when that is something else than
	// before, and has the metrics of the nodes. It must return soon after ctx
	// ends, and close what it opened.
	NodeCheck      func(ctx context.Context) (NodeCheckResult, error)
	NodeCheckEvery time.Duration
}

// Daemon represents the active GitOps HTTP service.
type Daemon struct {
	// mu guards bindings, which a reload replaces.
	mu          sync.RWMutex
	poll        bool
	server      *http.Server
	reconciler  *Reconciler
	logger      *RingLogger
	metrics     *Metrics
	notifier    *Notifier
	bindings    []config.GitOpsBinding
	tree        TreeApplier
	apiToken    string
	tlsCertFile string
	tlsKeyFile  string
	// readers are the slots of the webhook bodies read at once.
	readers chan struct{}

	// refusedMu guards refusedLogged, when a refused request was last
	// logged, and refusedSince, how many were refused since without an
	// entry.
	refusedMu     sync.Mutex
	refusedLogged time.Time
	refusedSince  int

	// maintain and maintainEvery are those of the configuration, and nodes
	// is the check of the nodes (nil: none). The loops that run them end with
	// maintainCtx, which Shutdown cancels, and maintainWG waits for them.
	// maintainMu orders the start of the loops and Shutdown: once
	// maintainStopped is set, no loop starts.
	nodes           *nodeWatch
	maintain        func(ctx context.Context) (string, error)
	maintainEvery   time.Duration
	maintainCtx     context.Context
	maintainCancel  context.CancelFunc
	maintainWG      sync.WaitGroup
	maintainMu      sync.Mutex
	maintainStopped bool
}

// NewDaemon creates a new GitOps Daemon.
func NewDaemon(cfg DaemonConfig) *Daemon {
	if cfg.Logger == nil {
		cfg.Logger = NewRingLogger(500)
	}

	reconciler := NewReconciler(cfg.Logger, cfg.Client, cfg.Debounce)
	if cfg.Store != nil {
		reconciler.SetStore(cfg.Store)
	}
	if cfg.ErrOut != nil {
		reconciler.SetErrorOutput(cfg.ErrOut)
	}
	if cfg.Tree != nil {
		reconciler.SetTreeApplier(cfg.Tree)
	}
	metrics := NewMetrics()
	notifier := NewNotifier(cfg.Notifications, cfg.Logger, metrics)
	reconciler.SetMetrics(metrics)
	reconciler.SetGitPath(cfg.GitPath)
	reconciler.SetSources(cfg.Sources)
	reconciler.SetNotifier(notifier)
	for _, b := range cfg.Bindings {
		reconciler.RegisterBinding(b)
	}

	d := &Daemon{
		poll:        !cfg.NoPoll,
		reconciler:  reconciler,
		logger:      cfg.Logger,
		metrics:     metrics,
		notifier:    notifier,
		bindings:    cfg.Bindings,
		tree:        cfg.Tree,
		apiToken:    cfg.APIToken,
		tlsCertFile: cfg.TLSCertFile,
		tlsKeyFile:  cfg.TLSKeyFile,
		readers:     make(chan struct{}, WebhookReaders),

		maintain:      cfg.Maintain,
		maintainEvery: cmp.Or(cfg.MaintainEvery, DefaultMaintainEvery),
	}
	d.maintainCtx, d.maintainCancel = context.WithCancel(context.Background())
	if cfg.NodeCheck != nil {
		metrics.watchNodes()
		d.nodes = &nodeWatch{check: cfg.NodeCheck, every: cmp.Or(cfg.NodeCheckEvery, DefaultMaintainEvery),
			logger: cfg.Logger, notifier: notifier, metrics: metrics}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/gitops/webhook", d.handleWebhook)
	mux.HandleFunc("/webhook", d.handleWebhook) // Convenience route
	mux.HandleFunc("/v1/gitops/logs", d.protected(d.handleLogs))
	mux.HandleFunc("/v1/gitops/status", d.protected(d.handleStatus))
	mux.HandleFunc("/v1/gitops/sync/", d.protected(d.handleSync))
	mux.HandleFunc("/metrics", d.protected(metrics.ServeHTTP))
	mux.HandleFunc("/healthz", d.handleHealth)
	if cfg.TreeAPI {
		d.routeTree(mux)
	}

	addr := cfg.ListenAddr
	if addr == "" {
		addr = ":9095"
	}

	d.server = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}

	return d
}

// Start begins listening for webhook events, and once the listener is up
// starts the maintenance.
func (d *Daemon) Start() error {
	d.reconciler.SetNoPoll(!d.poll)
	d.reconciler.StartPolling()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", d.server.Addr)
	if err != nil {
		return err
	}
	d.startMaintenance()
	if d.tlsCertFile != "" {
		return d.server.ServeTLS(ln, d.tlsCertFile, d.tlsKeyFile)
	}
	return d.server.Serve(ln)
}

// Shutdown gracefully stops the daemon. A pass of the maintenance and a check
// of the nodes under way are cancelled and waited for, and none starts any
// more.
func (d *Daemon) Shutdown(ctx context.Context) error {
	err := d.server.Shutdown(ctx)
	d.maintainMu.Lock()
	d.maintainStopped = true
	d.maintainCancel()
	d.maintainMu.Unlock()
	d.maintainWG.Wait()
	d.reconciler.Close()
	d.notifier.Wait(ctx)
	return err
}

// startMaintenance starts the loops of the maintenance and of the check of the
// nodes, those that the daemon has, unless Shutdown has run; Shutdown ends
// them.
func (d *Daemon) startMaintenance() {
	d.maintainMu.Lock()
	defer d.maintainMu.Unlock()
	if d.maintainStopped {
		return
	}
	if d.maintain != nil {
		d.maintainWG.Go(func() { runMaintenance(d.maintainCtx, d.logger, d.maintain, d.maintainEvery) })
	}
	if d.nodes != nil {
		d.maintainWG.Go(func() { repeat(d.maintainCtx, d.nodes.every, d.nodes.pass) })
	}
}

// runMaintenance runs maintain now and then every interval until ctx ends,
// logging what each pass reports and its failure.
func runMaintenance(ctx context.Context, logger *RingLogger, maintain func(context.Context) (string, error), every time.Duration) {
	repeat(ctx, every, func(ctx context.Context) {
		report, err := maintain(ctx)
		switch {
		case ctx.Err() != nil:
			// a pass cut by the shutdown is no failure
		case err != nil:
			logger.Log(LogEntry{Trigger: triggerMaintenance, Phase: "FAILED", Details: "The maintenance of the daemon failed", Error: err.Error()})
		case report != "":
			logger.Log(LogEntry{Trigger: triggerMaintenance, Phase: PhaseMaintain, Details: report})
		}
	})
}

// repeat runs pass now and then every interval after the end of the one before,
// until ctx ends.
func repeat(ctx context.Context, every time.Duration, pass func(context.Context)) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		// When the timer and the end are both ready, select may pick the
		// timer: no pass with a context that has ended.
		if ctx.Err() != nil {
			return
		}
		pass(ctx)
		timer.Reset(every)
	}
}

// protected requires the API token, or a loopback client without one.
func (d *Daemon) protected(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.apiToken != "" {
			token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(token), []byte(d.apiToken)) != 1 {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
		} else if why := notLocal(r); why != "" {
			http.Error(w, "Forbidden: "+why+": set an API token to use the API so", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// notLocal says why a request is not one of a program on this machine,
// which is all that may use the API without a token; "" when it is. A
// loopback peer is not enough: a page in a browser here can send requests
// to 127.0.0.1 (a cross-site POST), or reach it through a name that
// resolves to it (DNS rebinding). Browsers mark their requests with Origin
// or Sec-Fetch-Site and send the name they used as Host; the CLI does
// neither.
func notLocal(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return "not from the loopback interface"
	}
	if r.Header.Get("Origin") != "" {
		return "a request of a web page"
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "none" {
		return "a request of a web page"
	}
	name := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		name = h
	}
	if name != "localhost" && !net.ParseIP(name).IsLoopback() {
		return "not addressed to a loopback name"
	}
	return ""
}

// ProviderMatches tells whether a signature fits the provider of a binding.
// Forgejo and Gitea share their API and payloads, and Forgejo sends the
// Gitea headers next to its own: a request with both is classed forgejo.
// So either signature fits a binding of either; GitHub and GitLab only
// their own.
func ProviderMatches(binding, signature string) bool {
	giteaLike := func(p string) bool { return p == "forgejo" || p == "gitea" }
	return binding == signature || (giteaLike(binding) && giteaLike(signature))
}

func (d *Daemon) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	select {
	case d.readers <- struct{}{}:
	default:
		http.Error(w, "Busy: too many webhook requests at once", http.StatusServiceUnavailable)
		return
	}
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxWebhookBytes))
	<-d.readers
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "Payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}

	// 1. The bindings whose secret signed the request. Without ?binding= a
	// shared webhook URL works for all of them.
	bindingName := r.URL.Query().Get("binding")
	var signed []config.GitOpsBinding
	provider := ""
	known := false
	var lastErr error
	for _, b := range d.Bindings() {
		if bindingName != "" && b.Name != bindingName {
			continue
		}
		known = true
		if b.Webhook == nil {
			continue
		}
		p, err := VerifyWebhookSignature(r, payload, b.Webhook.SecretKey)
		if err != nil {
			lastErr = err
			continue
		}
		if !ProviderMatches(b.EffectiveProvider(), p) {
			lastErr = fmt.Errorf("a %s signature for the %s binding %s", p, b.EffectiveProvider(), b.Name)
			continue
		}
		provider = p
		signed = append(signed, b)
	}
	// An unknown binding answers as a wrong signature does: a 404 would let
	// anyone probe the names of the bindings without the secret.
	if !known {
		lastErr = fmt.Errorf("no binding %q", bindingName)
	}
	if len(signed) == 0 {
		if lastErr == nil {
			lastErr = errors.New("no binding has a webhook")
		}
		d.logRefused(r, lastErr)
		d.metrics.Webhook(ClaimedProvider(r), "unauthorized")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// 2. Parse event
	event, err := ParseWebhookPayload(provider, WebhookEventType(provider, r), payload)
	if err != nil {
		d.metrics.Webhook(provider, "invalid")
		http.Error(w, "Bad request: "+err.Error(), http.StatusBadRequest)
		return
	}

	// 3. Trigger reconciliation after the debounce window. An event that
	// names no repository runs nothing: one secret may sign the events of
	// several repositories (a group webhook).
	matched := 0
	if event.RepoURL == "" && isDeployEvent(event) {
		d.logger.Log(LogEntry{
			Provider: provider,
			Trigger:  "webhook",
			Phase:    "WARN",
			Details:  fmt.Sprintf("A %s event that names no repository was ignored", event.Event),
		})
	}
	var recorded []<-chan struct{}
	for i := range signed {
		b := &signed[i]
		if WebhookRunsBinding(event, b) {
			matched++
			recorded = append(recorded, d.reconciler.Schedule(b.Name, event))
		}
	}
	d.reconciler.AwaitRecords(r.Context(), recorded...)

	if matched > 0 {
		d.metrics.Webhook(provider, "accepted")
	} else {
		d.metrics.Webhook(provider, "ignored")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"accepted","matched_bindings":%d,"provider":%q}`, matched, provider)))
}

// logRefused logs a refused webhook request, at most one in
// refusedLogEvery, with the count of those refused in between: they would
// push the entries of the runs out of the ring. The metric counts each.
func (d *Daemon) logRefused(r *http.Request, err error) {
	d.refusedMu.Lock()
	now, last := time.Now(), d.refusedLogged
	if !last.IsZero() && now.Sub(last) < refusedLogEvery {
		d.refusedSince++
		d.refusedMu.Unlock()
		return
	}
	more := d.refusedSince
	d.refusedLogged, d.refusedSince = now, 0
	d.refusedMu.Unlock()

	details := fmt.Sprintf("Webhook verification failed from %s: %v", r.RemoteAddr, err)
	if more > 0 {
		details += fmt.Sprintf(" (%d more refused since %s, not logged)", more, last.UTC().Format(time.RFC3339))
	}
	d.logger.Log(LogEntry{Trigger: "webhook", Phase: "FAILED", Details: details, Error: err.Error()})
}

func (d *Daemon) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	tailStr := r.URL.Query().Get("tail")
	bindingFilter := r.URL.Query().Get("binding")

	n := 50
	if tailStr != "" {
		if parsed, err := strconv.Atoi(tailStr); err == nil && parsed > 0 {
			n = parsed
		}
	}

	// after=log-n: all the entries after that one (gitops logs -f), how
	// many were dropped from the ring before they were read, and whether
	// the daemon restarted since (its numbers start again).
	entries, last := d.logger.TailAndLast(n, bindingFilter)
	if a := r.URL.Query().Get("after"); a != "" {
		after, ok := LogSeq(a)
		if !ok {
			after, ok = LogSeq("log-" + a)
		}
		if !ok {
			http.Error(w, fmt.Sprintf("after %q is not a log entry ID (log-<n>)", a), http.StatusBadRequest)
			return
		}
		var missed uint64
		var restarted bool
		entries, last, missed, restarted = d.logger.Since(after, bindingFilter)
		if missed > 0 {
			w.Header().Set("X-Gitops-Log-Missed", strconv.FormatUint(missed, 10))
		}
		if restarted {
			w.Header().Set("X-Gitops-Log-Restarted", "1")
		}
	}
	if last > 0 {
		w.Header().Set("X-Gitops-Log-Last", fmt.Sprintf("log-%d", last))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(entries)
}

func (d *Daemon) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	bindings := d.Bindings()
	status := make([]map[string]any, 0, len(bindings))
	for _, b := range bindings {
		repo := b.EffectiveRepo()
		recent := d.logger.Tail(1, b.Name)
		lastStatus := "Idle"
		lastTrigger := ""
		lastCommit, lastStack, lastOperation := "", "", ""
		if len(recent) > 0 {
			lastStatus = recent[0].Phase
			lastTrigger = recent[0].Timestamp.Format(time.RFC3339)
			lastCommit = recent[0].CommitSHA
			lastStack, lastOperation = recent[0].Stack, recent[0].Operation
		}

		entry := map[string]any{
			"name":           b.Name,
			"namespace":      b.Namespace,
			"region":         b.Region,
			"mode":           b.Mode(),
			"prune":          b.Prune(),
			"prune_data":     b.PruneData(),
			"provider":       b.EffectiveProvider(),
			"url":            SanitizeURL(repo.URL),
			"branch":         repo.Branch,
			"subpath":        repo.Subpath,
			"status":         lastStatus,
			"last_sync":      lastTrigger,
			"last_commit":    lastCommit,
			"last_stack":     lastStack,
			"last_operation": lastOperation,
			"poll_interval":  b.PollInterval().String(),
		}
		if st, err := d.reconciler.Status(r.Context(), b.Name); err == nil {
			entry["binding_status"] = st
		} else {
			entry["binding_status_error"] = err.Error()
		}
		status = append(status, entry)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}

// handleSync starts a run of a binding now (gitops sync): POST
// /v1/gitops/sync/<binding>. It runs a Degraded binding and a failed commit
// before its retry, not a paused binding.
func (d *Daemon) handleSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/v1/gitops/sync/")
	if _, ok := d.reconciler.binding(name); !ok || name == "" {
		http.Error(w, fmt.Sprintf("binding %q not found", name), http.StatusNotFound)
		return
	}
	d.reconciler.ScheduleTrigger(name, TriggerManual, nil)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "scheduled", "binding": name})
}
