// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// DefaultDebounce coalesces rapid sequential pushes.
const DefaultDebounce = 5 * time.Second

// Reconciler manages GitOps bindings, webhook events, and debounced reconciliations.
type Reconciler struct {
	logger   *RingLogger
	client   APIClient
	debounce time.Duration

	mu         sync.Mutex
	bindings   map[string]config.GitOpsBinding
	debouncers map[string]*debouncer
	locks      map[string]*sync.Mutex
	closed     bool

	// store keeps the status of the bindings; statusLocks serialize its
	// read-change-write per binding (a poll and a run both change it).
	store       StatusStore
	statusLocks map[string]*sync.Mutex
	// now and head are the clock and the look at the head of a
	// repository; tests replace them.
	now  func() time.Time
	head func(ctx context.Context, opts *FetchOptions) (string, error)
	// tree runs the tree bindings.
	tree TreeApplier
	// federation verifies the packages of a federation binding; nil: such a
	// binding fails its runs (norca-gitops sets it).
	federation FederationVerifier
	// noPoll turns the polls off; the drift checks go on.
	noPoll bool
	// metrics and notifier record and announce what the bindings do; nil
	// records and sends nothing.
	metrics  *Metrics
	notifier *Notifier
	// gitPath is the hop to the Git servers; nil connects directly.
	gitPath *netpath.Path
	// windowTimers start a run of a binding when its change window opens;
	// afterFunc is time.AfterFunc, which tests replace.
	windowTimers map[string]*time.Timer
	afterFunc    func(time.Duration, func()) *time.Timer
	// preparer reads the secrets of a binding per run; nil: the bindings
	// are resolved. loops cancel the poll and drift loops of a binding.
	preparer RunPreparer
	loops    map[string]*loopSet
	// polling is set by StartPolling; with loopsOnRegister, bindings
	// registered later get loops too (SetLoopsOnRegister).
	polling         bool
	loopsOnRegister bool

	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup
}

// debouncer is the pending event of a binding. A push during a run waits for
// it, and only the latest one runs.
type debouncer struct {
	timer   *time.Timer
	pending *WebhookEvent
	trigger string // what the pending event came from
	waiting bool   // the timer is set
	running bool
	healing bool                    // the run under way is a heal, which carries no request
	cancel  context.CancelCauseFunc // cancels the run under way
	done    chan struct{}           // closed when the last run ended
}

// NewReconciler creates a new GitOps reconciler. A debounce of 0 uses
// DefaultDebounce.
func NewReconciler(logger *RingLogger, client APIClient, debounce time.Duration) *Reconciler {
	if logger == nil {
		logger = NewRingLogger(200)
	}
	if debounce <= 0 {
		debounce = DefaultDebounce
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Reconciler{
		logger:       logger,
		client:       client,
		debounce:     debounce,
		bindings:     make(map[string]config.GitOpsBinding),
		debouncers:   make(map[string]*debouncer),
		locks:        make(map[string]*sync.Mutex),
		store:        &MemoryStore{},
		statusLocks:  make(map[string]*sync.Mutex),
		now:          time.Now,
		head:         HeadCommit,
		windowTimers: make(map[string]*time.Timer),
		afterFunc:    time.AfterFunc,
		loops:        make(map[string]*loopSet),
		ctx:          ctx,
		cancel:       cancel,
	}
}

// SetStore sets where the status of the bindings is kept (MemoryStore by
// default). Call it before the first run.
func (r *Reconciler) SetStore(s StatusStore) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store = s
}

// SetTreeApplier sets what runs the tree bindings. Call it before the first
// run.
func (r *Reconciler) SetTreeApplier(t TreeApplier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tree = t
}

// SetFederationVerifier sets what verifies the packages of a federation
// binding. Call it before the first run.
func (r *Reconciler) SetFederationVerifier(v FederationVerifier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.federation = v
}

// federationVerifier is what verifies the packages of a federation binding.
func (r *Reconciler) federationVerifier() FederationVerifier {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.federation
}

// apiClient is the client of the cluster.
func (r *Reconciler) apiClient() APIClient {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.client
}

// SetClient replaces the client of the cluster (a reload with a new token);
// a run under way keeps the client it started with.
func (r *Reconciler) SetClient(c APIClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.client = c
}

// SetMetrics sets the metrics the reconciler records. Call it before the
// first run.
func (r *Reconciler) SetMetrics(m *Metrics) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metrics = m
}

// SetNotifier sets the notifier of the events of the bindings. Call it
// before the first run.
func (r *Reconciler) SetNotifier(n *Notifier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notifier = n
}

// SetGitPath sets the hop of the connection layer to the Git servers.
// Call it before the first run.
func (r *Reconciler) SetGitPath(p *netpath.Path) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gitPath = p
}

// fetchOptions are the fetch options of a binding over the Git path.
func (r *Reconciler) fetchOptions(b *config.GitOpsBinding) *FetchOptions {
	opts := FetchOptionsFor(b)
	r.mu.Lock()
	opts.Path = r.gitPath
	r.mu.Unlock()
	return opts
}

// observers returns the metrics and the notifier.
func (r *Reconciler) observers() (*Metrics, *Notifier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metrics, r.notifier
}

// binding returns a registered binding.
func (r *Reconciler) binding(name string) (config.GitOpsBinding, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.bindings[name]
	return b, ok
}

// updateStatus reads the status of a binding, lets change change it, and
// writes it, holding the binding's status lock.
func (r *Reconciler) updateStatus(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	if change != nil && unregistered(ctx) {
		return nil, context.Cause(ctx)
	}
	r.mu.Lock()
	lock, ok := r.statusLocks[b.Name]
	if !ok {
		lock = &sync.Mutex{}
		r.statusLocks[b.Name] = lock
	}
	store, metrics := r.store, r.metrics
	r.mu.Unlock()

	lock.Lock()
	defer lock.Unlock()

	st, err := store.Load(ctx, b)
	if err != nil {
		return nil, err
	}
	if change == nil {
		metrics.observe(b.Name, st)
		return st, nil
	}
	change(st)
	st.Updated = r.now()
	if err := store.Save(ctx, b, st); err != nil {
		return st, err
	}
	metrics.observe(b.Name, st)
	return st, nil
}

// Status returns the status of a binding.
func (r *Reconciler) Status(ctx context.Context, name string) (*BindingStatus, error) {
	b, ok := r.binding(name)
	if !ok {
		return nil, fmt.Errorf("binding %q not found", name)
	}
	return r.updateStatus(ctx, &b, nil)
}

// Running reports whether a run of the binding is in progress.
func (r *Reconciler) Running(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.debouncers[name]
	return ok && d.running
}

// active reports whether a run of the binding is in progress or scheduled.
func (r *Reconciler) active(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.debouncers[name]
	return ok && (d.running || d.waiting)
}

// carrying reports whether a run that carries the requests of a person is in
// progress or scheduled: any run but a heal, which carries none.
func (r *Reconciler) carrying(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.debouncers[name]
	return ok && ((d.running && !d.healing) || (d.waiting && d.trigger != triggerHeal))
}

// SetPaused pauses (with why) or resumes a binding in its status: the
// next run sees it.
func (r *Reconciler) SetPaused(ctx context.Context, name string, pause bool, why string) (*BindingStatus, error) {
	b, ok := r.binding(name)
	if !ok {
		return nil, fmt.Errorf("binding %q not found", name)
	}
	return r.updateStatus(ctx, &b, func(st *BindingStatus) {
		if pause {
			st.Pause(why)
		} else {
			st.Resume()
		}
	})
}

// Unpause ends the pause of a binding in its status and keeps its failures:
// a Degraded binding stays Degraded (SetPaused(false), gitops resume, clears
// them too).
func (r *Reconciler) Unpause(ctx context.Context, name string) (*BindingStatus, error) {
	b, ok := r.binding(name)
	if !ok {
		return nil, fmt.Errorf("binding %q not found", name)
	}
	return r.updateStatus(ctx, &b, (*BindingStatus).Unpause)
}

// RegisterBinding adds a binding whose secrets are resolved to the
// reconciler, or replaces a registered one. Its poll and drift loops start
// with StartPolling; after it, only SetLoopsOnRegister starts the loops of a
// new binding and replaces those of a binding registered again with other
// intervals.
func (r *Reconciler) RegisterBinding(b config.GitOpsBinding) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, known := r.bindings[b.Name]
	r.bindings[b.Name] = b
	if !r.loopsOnRegister || !r.polling || r.closed {
		return
	}
	r.startLoops(b.Name, &b)
	if !known {
		r.wg.Go(func() { r.armStoredWindows(r.ctx, []string{b.Name}) })
	}
}

// Close stops the pending events, cancels the running reconciliations and
// waits for them. The runs it cancels write no status and send no
// notification: a shutdown is no failure of a binding. It can be called more
// than once.
func (r *Reconciler) Close() {
	r.cancelOnShutdown()

	r.mu.Lock()
	r.closed = true
	for _, d := range r.debouncers {
		if d.timer != nil {
			d.timer.Stop()
		}
		d.waiting, d.pending = false, nil
	}
	for _, t := range r.windowTimers {
		t.Stop()
	}
	r.mu.Unlock()
	r.cancel(errClosed)
	r.wg.Wait()
}

// cancelOnShutdown cancels the running operations of the bindings whose
// policy says cancel_on_shutdown (5.10); by default an operation runs on
// when the daemon stops.
func (r *Reconciler) cancelOnShutdown() {
	r.mu.Lock()
	var running []config.GitOpsBinding
	for name, d := range r.debouncers {
		b, ok := r.bindings[name]
		if d.running && ok && b.Policy != nil && b.Policy.CancelOnShutdown && !r.closed {
			running = append(running, b)
		}
	}
	r.mu.Unlock()

	for i := range running {
		b := &running[i]
		ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
		st, err := r.updateStatus(ctx, b, nil)
		if err == nil {
			// The operations of the binding's stacks are cancelled with the
			// client of its run (of each stack, when its tree applier gives
			// them their own tokens), never the reconciler's own identity.
			env := r.prepare(ctx, *b)
			if err = env.err; err == nil {
				clientFor := env.stackClients(&env.binding)
				if clientFor == nil {
					clientFor = func(string) (APIClient, error) { return env.client, nil }
				}

				var names []string
				names, err = cancelOperations(ctx, clientFor, &env.binding, st)
				for _, n := range names {
					r.logger.Log(LogEntry{BindingName: b.Name, Provider: b.EffectiveProvider(), Trigger: "shutdown", Phase: "CANCEL", Details: "The operation " + n + " is cancelled: the daemon stops", Operation: n})
				}
			}
		}
		if err != nil {
			r.logger.Log(LogEntry{BindingName: b.Name, Provider: b.EffectiveProvider(), Trigger: "shutdown", Phase: "WARN", Details: "The running operation was not cancelled", Error: err.Error()})
		}
		cancel()
	}
}

// Schedule runs a binding for an event after the debounce window: rapid
// sequential events become one run against the latest of them.
func (r *Reconciler) Schedule(name string, event *WebhookEvent) {
	r.ScheduleTrigger(name, triggerWebhook, event)
}

// The triggers of a run (gitops-rigger-design.md 5.3).
const (
	triggerWebhook = "webhook"
	triggerPoll    = "poll"
	// TriggerManual is gitops sync: it runs a Degraded binding, or a failed
	// commit before its retry, but not a paused binding.
	TriggerManual = "manual"
	// triggerWindow is the run when the change window of a binding opens.
	triggerWindow = "window"
)

// triggerWeight orders the triggers of the debounce window: of a pending
// trigger and a new one, the one that weighs more is the run's. A heal
// weighs least, gitops sync most.
func triggerWeight(trigger string) int {
	switch trigger {
	case triggerHeal:
		return 0
	case triggerPoll:
		return 1
	case TriggerManual:
		return 3
	}
	return 2 // webhook, window
}

// RunRequest is what a person asked of a binding beside a run: norca-gitops
// takes the requests of a Binding's spec with it (ScheduleRequest). Each
// request is named by its value in the spec. A request is kept in the status
// of the binding, pending until a run ended it (BindingStatus), so the runs
// read it there: a retry of a failed run, the run of a new leader and the run
// of a restarted operator carry it as the first run did. Only a federation
// binding acts on a request beyond running.
type RunRequest struct {
	// Sync is a sync request (sync_request): a federation binding applies
	// the package of its pointer, which it only plans otherwise when it is
	// its first package, when its policy only plans, or when the package is
	// older than the applied one.
	Sync string
	// PruneGuarded is a prune-guarded request (prune_guarded_request): a
	// federation run applies, as for Sync, with PruneGuarded, so the servers
	// delete and change the resources a federation run holds otherwise.
	PruneGuarded string
}

// asks reports whether the request asks anything.
func (q RunRequest) asks() bool { return q.Sync != "" || q.PruneGuarded != "" }

// String names the requests, for a log.
func (q RunRequest) String() string {
	var parts []string
	if q.Sync != "" {
		parts = append(parts, fmt.Sprintf("sync_request %q", q.Sync))
	}

	if q.PruneGuarded != "" {
		parts = append(parts, fmt.Sprintf("prune_guarded_request %q", q.PruneGuarded))
	}

	return strings.Join(parts, " and ")
}

// ScheduleRequest takes the requests of a person for a binding: req is all
// the person asks of it now (the sync_request and the prune_guarded_request
// of the spec of a Binding, served or empty too). It records in the status
// those no run has ended as pending, and runs the binding by hand
// (TriggerManual). It reports whether it scheduled a run. A request the
// status names served is not taken again. A pending request req no longer
// names was taken back: it is dropped from the status, not served, and no
// run that starts after carries it. A sync of a federation binding is taken
// for the pointer the status shows (BindingStatus.SyncRequestCommit), and a
// prune-guarded request for the package whose plan it shows
// (BindingStatus.PruneGuardedRequestObject); while the status shows no plan
// of the package of the pointer, the prune-guarded request ends as it is
// taken, served and without a run (BindingStatus.RequestEnded).
//
// A request that is pending already is run only when nothing else will run
// it: no run of this reconciler that carries requests is under way or
// scheduled (a heal carries none, so a run is scheduled after it), and no
// retry of a failed run waits for its time (BindingStatus.NextRetry), so
// that the reconciles of a Binding whose request is pending start no run
// each. A request that cannot be recorded is an error, and nothing runs for
// it: the caller asks again.
func (r *Reconciler) ScheduleRequest(ctx context.Context, name string, req RunRequest) (bool, error) {
	b, ok := r.binding(name)
	if !ok {
		return false, fmt.Errorf("binding %q not found", name)
	}

	// Read before the status: a run that ends in between has served the
	// request by then, and the status says so. A heal carries no request,
	// so a request waits for no heal.
	active := r.carrying(name)

	st, err := r.updateStatus(ctx, &b, nil)
	if err != nil {
		return false, fmt.Errorf("gitops binding %s: the status was not read, so %s is not taken: %w", name, req, err)
	}

	left, fresh := st.unserved(req)
	if fresh || st.withdraws(req) {
		// Under the lock of the status, as it is now: a run reads its
		// requests under it too, so one that starts after this write does
		// not carry what was taken back.
		if st, err = r.updateStatus(ctx, &b, func(cur *BindingStatus) {
			cur.withdrawRequest(req)
			left = cur.takeRequest(req, b.IsFederation())
		}); err != nil {
			return false, fmt.Errorf("gitops binding %s: %s is not recorded, so no run is started for it: %w", name, req, err)
		}
	}

	if !left.asks() {
		return false, nil
	}

	waitsForRetry := st.retried() && r.now().Before(st.NextRetry)
	if !fresh && (waitsForRetry || active) {
		return false, nil
	}

	r.schedule(name, TriggerManual, nil)

	return true, nil
}

// ScheduleTrigger is Schedule with the name of what the event came from.
func (r *Reconciler) ScheduleTrigger(name, trigger string, event *WebhookEvent) {
	r.schedule(name, trigger, event)
}

func (r *Reconciler) schedule(name, trigger string, event *WebhookEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	d, ok := r.debouncers[name]
	if !ok {
		d = &debouncer{}
		r.debouncers[name] = d
	}
	if event == nil {
		event = &WebhookEvent{}
	}
	if d.pending != nil && triggerWeight(trigger) < triggerWeight(d.trigger) {
		if trigger == triggerHeal {
			// The run that waits applies the stack, which heals too; the
			// heal would apply the last good commit instead.
			return
		}
		// A push or poll after gitops sync: its newer event, run as the
		// sync (which also runs a Degraded binding).
		trigger = d.trigger
		// A lighter event of another branch or tag (a poll of the last
		// good branch) does not replace the one that waits (a push to
		// another branch), which would be lost: the poll watches the last
		// good branch only. Of the same ref, or after an event that names
		// none (gitops sync), the newer event is run.
		if eventRef(d.pending) != "" && eventRef(d.pending) != eventRef(event) {
			event = d.pending
		}
	}
	d.pending, d.trigger = event, trigger
	if d.timer != nil {
		d.timer.Stop()
	}
	d.waiting = true
	d.timer = time.AfterFunc(r.debounce, func() { r.fire(name, d) })
}

func (r *Reconciler) fire(name string, d *debouncer) {
	r.mu.Lock()
	d.waiting = false
	if r.closed || d.running || d.pending == nil {
		r.mu.Unlock()
		return
	}
	event, trigger := d.pending, d.trigger
	d.pending, d.running, d.healing = nil, true, trigger == triggerHeal
	// UnregisterBinding cancels this run alone.
	runCtx, cancel := context.WithCancelCause(r.ctx)
	done := make(chan struct{})
	d.cancel, d.done = cancel, done
	r.wg.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.wg.Done()
		defer close(done)
		defer cancel(nil)
		// The outcome is in the log and the status.
		_ = r.ReconcileBinding(runCtx, name, trigger, event)

		r.mu.Lock()
		d.running, d.healing, d.cancel = false, false, nil
		again := d.pending != nil && !d.waiting && !r.closed
		r.mu.Unlock()
		if again {
			r.fire(name, d)
		}
	}()
}

// ReconcileBinding runs a binding: it fetches its stack directory and has
// the servers plan and apply it. The event selects what to fetch: its
// branch or tag at the commit the poll saw, or, for a webhook, at the head
// they have when the run starts. The run carries the requests of a person
// the status holds as pending (RunRequest), whatever started it, and ends
// them: they are served when it succeeds, when it fails and is not retried,
// and when the binding is paused; a failure that is retried and a run that
// is stopped leave them pending for the next run. A run of a federation
// binding applies and prunes only for the requests asked for the package of
// the pointer it reads: one asked for another package ends without that
// (BindingStatus.settleRequests), and a run that only recorded a promotion
// leaves a prune-guarded request pending and schedules a run for it.
func (r *Reconciler) ReconcileBinding(ctx context.Context, bindingName string, trigger string, event *WebhookEvent) error {
	r.mu.Lock()
	binding, ok := r.bindings[bindingName]
	r.mu.Unlock()
	if !ok {
		return fmt.Errorf("binding %q not found", bindingName)
	}

	start := time.Now()
	entry := LogEntry{
		BindingName: binding.Name,
		Provider:    binding.EffectiveProvider(),
		Trigger:     trigger,
		CommitSHA:   getEventCommit(event),
		Author:      getEventAuthor(event),
	}
	log := func(phase, details string, err error) {
		e := entry
		e.Phase, e.Details = phase, details
		if err != nil {
			e.Error = err.Error()
		}
		if phase == "SUCCESS" || phase == "FAILED" {
			e.DurationMs = time.Since(start).Milliseconds()
		}
		r.logger.Log(e)
	}
	log("TRIGGER", fmt.Sprintf("Reconciliation triggered via %s", trigger), nil)

	// The secrets of the binding, the client of its stacks and the notifier
	// of its events, as this run has them.
	env := r.prepare(ctx, binding)
	binding = env.binding

	// A webhook is a trigger only: the run takes the head of the branch or
	// the tag as the Git host has it now, never the commit of the payload,
	// so a replayed or redelivered old push deploys nothing old.
	if trigger == triggerWebhook && event != nil && !binding.IsSource() && !binding.IsFederation() && env.err == nil {
		var err error
		if event, err = r.currentHead(ctx, &binding, event); err != nil {
			log("WARN", "The head was not read; the run fetches the tip of the branch or tag", err)
		}
		entry.CommitSHA = event.CommitSHA
	}

	// The status decides whether this run may start: a paused binding, a
	// failed commit before its retry or a Degraded one do not run.
	// Without it the run does not start, as the poll does not: it may be
	// paused. The next poll or push tries again.
	st, err := r.updateStatus(ctx, &binding, nil)
	if err != nil {
		log("SKIPPED", "The binding status was not read: the run does not start", err)
		metrics, _ := r.observers()
		metrics.ran(binding.Name, "skipped", 0)
		return fmt.Errorf("gitops binding %s: the status was not read, so the run did not start: %w", binding.Name, err)
	}
	// Deployments that waited for approval may be decided by now: a
	// rejected commit is not run again by itself, and the releases that
	// still wait are added to those this run applies.
	if len(st.AwaitingApproval) > 0 && env.err == nil && trigger != triggerHeal {
		r.checkApproval(ctx, env, st, trigger)
		if cur, err := r.updateStatus(ctx, &binding, nil); err == nil {
			st = cur
		}
	}
	metrics, _ := r.observers()
	notifier := env.notifier
	// What a person asked of the binding and no run has ended yet: the run
	// carries it, whatever started it. It is read from the status only, so
	// nothing is asked of the servers for a request that is not recorded.
	req := st.pendingRequest()
	if ok, why := st.ShouldRun(getEventCommit(event), binding.MaxFailures(), r.now()); !ok {
		if trigger != TriggerManual || st.Paused {
			log("SKIPPED", why, nil)
			// A paused binding does not run, and its pause is a person's too:
			// the requests end here, and are asked again after the pause.
			if st.Paused && req.asks() && trigger != triggerHeal {
				log("TRIGGER", "The binding is paused: "+req.String()+" is served without a run; ask again when the pause ended", nil)
				r.saveStatus(ctx, &binding, log, func(st *BindingStatus) { st.endRequest(req) })
			}
			metrics.ran(binding.Name, "skipped", 0)
			return nil
		}
		log("TRIGGER", "gitops sync runs it anyway: "+why, nil)
	}

	// fail records a failed run: the status, the metrics and the events.
	fail := func(err error) error {
		switch {
		case unregistered(ctx):
			// The binding is gone: no status, no metric, no notification.
			log("CANCELLED", "The binding is unregistered: the run is cancelled", nil)
			return err
		case stopped(ctx, err):
			// No failure of the binding: the instance no longer leads, or the
			// reconciler closed. The next leader or start runs it.
			log("CANCELLED", "The run is stopped: the instance no longer leads or stops", err)
			return err
		}
		log("FAILED", "The run failed", err)
		var (
			degraded, ended bool
			moved           RunRequest
		)
		r.saveStatus(ctx, &binding, log, func(st *BindingStatus) {
			was := st.Phase
			// A request asked for another package than the one this run
			// read ends here, whatever the failure; one that has no
			// revision yet gets it before the status shows this one.
			if binding.IsFederation() {
				moved = st.settleRequests(entry.CommitSHA, "")
			}
			st.Failed(entry.CommitSHA, err, binding.MaxFailures(), r.now())
			if entry.Operation != "" {
				st.LastOperation = entry.Operation
			}
			degraded = st.Phase == PhaseDegraded && was != PhaseDegraded
			// A failure that is retried keeps the requests of a person for
			// its retry; any other failure is their answer.
			if ended = !st.retried(); ended {
				st.endRequest(req)
			}
		})
		if moved.asks() {
			log("TRIGGER", moved.String()+" was asked for another package than "+entry.CommitSHA+": it ends without an apply or a prune for it; ask again", nil)
		}
		// What is left of the requests this run carried.
		left := req
		if moved.Sync == left.Sync {
			left.Sync = ""
		}
		if moved.PruneGuarded == left.PruneGuarded {
			left.PruneGuarded = ""
		}
		if left.asks() && trigger != triggerHeal {
			if ended {
				log("TRIGGER", "The failed run is not retried: "+left.String()+" ends with it; ask again once its cause is gone", nil)
			} else {
				log("TRIGGER", "The failed run is retried: its retry carries "+left.String(), nil)
			}
		}
		metrics.ran(binding.Name, "failed", time.Since(start))
		note := Notification{Event: config.NotifyFailed, Binding: binding.Name, Commit: entry.CommitSHA, Operation: entry.Operation,
			Summary: "the run failed", Error: safeError(err)}
		notifier.Notify(note)
		if degraded {
			note.Event = config.NotifyDegraded
			note.Summary = fmt.Sprintf("the binding is Degraded (max_failures = %d reached): it waits for a new commit or gitops sync", binding.MaxFailures())
			notifier.Notify(note)
		}
		if entry.Operation != "" || errors.Is(err, ErrTestFailed) {
			// A failed operation or test fails the pending image updates;
			// a run that did not reach the servers' operation does not.
			r.settleImages(ctx, env, &binding, entry.CommitSHA, err, log)
		}
		return err
	}

	// A heal reports a failed preparer itself.
	if env.err != nil && trigger != triggerHeal {
		return fail(env.err)
	}

	// Outside the change window a run only plans, and a run applies when
	// it opens; gitops sync applies. A heal decides for itself.
	var windowWait time.Time
	if w := binding.ChangeWindow(); trigger != triggerHeal && !binding.PlanOnly() && !w.Open(r.now()) {
		if trigger == TriggerManual {
			log("TRIGGER", "gitops sync applies outside the change window "+binding.Policy.Window, nil)
		} else {
			windowWait = w.Next(r.now())
			log("TRIGGER", fmt.Sprintf("Outside the change window %s: the run only plans; a run applies when it opens at %s",
				binding.Policy.Window, windowWait.Format(time.RFC3339)), nil)
			binding = *binding.WithMode(config.GitOpsModePlanOnly)
		}
	}
	// The phase a heal keeps: never the Applying a stopped run left.
	phase := st.restingPhase()
	r.saveStatus(ctx, &binding, log, func(st *BindingStatus) {
		st.Phase = PhaseApplying
		// The commit of a heal is the good one it sets the releases back
		// to, not what the pointer of a federation binding names: the
		// status of such a binding goes on showing the pointer the poll
		// saw, which a request taken now is for.
		if c := getEventCommit(event); c != "" && (trigger != triggerHeal || !binding.IsFederation()) {
			st.sees(c, binding.IsFederation())
		}
	})

	// One run of a stack directory at a time: two bindings may name the
	// same one. The servers run one operation of a stack at a time too.
	lockKey := stackKey(&binding)
	r.mu.Lock()
	lock, ok := r.locks[lockKey]
	if !ok {
		lock = &sync.Mutex{}
		r.locks[lockKey] = lock
	}
	r.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()

	if trigger == triggerHeal {
		return r.heal(ctx, env, &binding, phase, start, log)
	}

	// A federation run compares the package with the one applied last: a
	// run that held the lock before this one may have applied or recorded
	// one since the status was read above.
	applied, appliedDigest := st.LastAppliedCommit, st.LastAppliedDigest
	var (
		appliedObject, appliedLineage string
		bound                         *boundRequest
	)
	if binding.IsFederation() {
		cur, err := r.updateStatus(ctx, &binding, nil)
		if err != nil {
			log("SKIPPED", "The binding status was not read again under the lock of its stack: the run does not start", err)
			metrics.ran(binding.Name, "skipped", 0)
			return fmt.Errorf("gitops binding %s: the status was not read again under the lock of its stack, so the run did not start: %w", binding.Name, err)
		}
		applied, appliedDigest, appliedObject = cur.LastAppliedCommit, cur.LastAppliedDigest, cur.LastAppliedObject
		appliedLineage = cur.LastAppliedLineage
		// The requests as they are recorded now: the run with prune-guarded
		// is the run of a request the status holds, never of one it lost or
		// a person took back. Each counts for the package it was asked for
		// only (the sync for the revision of a pointer, the prune-guarded
		// request for the object of the package whose plan the status
		// showed), which the run knows once it read the pointer: it then
		// decides whether it applies, prunes what is held, or applies a
		// package older than the applied one (a sync taken when the status
		// showed that package as older; a prune-guarded request is not
		// about going back).
		bound = cur.boundRequest()
		req = bound.RunRequest
	}

	opts := r.fetchOptions(&binding)
	applyEvent(opts, event)
	if (binding.IsSource() || binding.IsFederation()) && event != nil {
		// The version the poll or a heal saw: the run applies that one. A
		// federation run applies the package of the pointer as it reads it,
		// which may be newer.
		opts.CommitSHA = event.CommitSHA
	}

	// Only gitops sync is a run by hand; every other trigger runs what was
	// pushed without a person, so a stack without a signature is sent to
	// plan it only to servers that evaluate it in a process of their own.
	unattended := trigger != TriggerManual
	named, seen := false, !binding.IsFederation()
	runner := Runner{Client: env.client, Tree: env.tree, Unattended: unattended, Federation: r.federationVerifier(), Applied: applied, AppliedDigest: appliedDigest, Report: func(e Event) {
		// What the run has learnt names the entries from here on.
		if e.Commit != "" {
			entry.CommitSHA = e.Commit
			// The run read the pointer: a sync that has no revision yet is
			// for this one from here on, also when the run is stopped or
			// its end is not written.
			if !seen {
				seen = true
				if _, err := r.updateStatus(ctx, &binding, func(cur *BindingStatus) { cur.sees(e.Commit, true) }); err != nil && !unregistered(ctx) {
					log("WARN", "The pointer the run read was not recorded in the status", err)
				}
			}
		}
		if e.Stack != "" {
			entry.Stack = e.Stack
			// A status that names no stack yet (the first apply) names
			// it now: gitops cancel and cancel_on_shutdown find the
			// running operation of the stack there.
			if !named && !binding.IsTree() {
				named = true
				if _, err := r.updateStatus(ctx, &binding, func(cur *BindingStatus) {
					if cur.Stack == "" && len(cur.Stacks) == 0 {
						cur.Stack = e.Stack
					}
				}); err != nil && !unregistered(ctx) {
					log("WARN", "The stack was not named in the status", err)
				}
			}
		}
		if e.Operation != "" {
			entry.Operation = e.Operation
		}
		log(e.Phase, e.Details, nil)
	}}
	// Only a federation run holds resources, so only it prunes them, for a
	// request of bound that counts for its package.
	runner.AppliedObject, runner.AppliedLineage, runner.Request = appliedObject, appliedLineage, bound
	res, err := runner.Run(ctx, &binding, opts, binding.Values)
	if err != nil {
		return fail(err)
	}
	// The releases this run left waiting for approval; a release of an
	// earlier apply whose deployment still waits keeps the binding waiting
	// too, also when this run had nothing to do.
	gated := len(res.Gated)
	if res.Outcome == OutcomeApplied || res.Outcome == OutcomeInSync {
		res.Gated = mergeGated(res.Gated, st.AwaitingApproval)
	}

	log("SUCCESS", fmt.Sprintf("%s, in %dms", res, time.Since(start).Milliseconds()), nil)
	var (
		moved RunRequest
		again bool
	)
	r.saveStatus(ctx, &binding, log, func(st *BindingStatus) {
		if binding.IsFederation() {
			// The run applied and pruned only for the requests asked for
			// its package: the others end with a word to ask again.
			moved = st.settleRequests(res.Commit, res.Object)
		}
		st.Succeeded(res, r.now())
		end := req
		if binding.IsFederation() {
			// What an ended request left to say is said until a run without
			// a request ends InSync.
			if !moved.asks() && !req.asks() && st.Phase == PhaseInSync {
				st.RequestEnded = ""
			}
			// A run that only recorded a promotion pruned nothing: the
			// prune-guarded request stays for the next run of this package.
			if res.Recorded && end.PruneGuarded != "" && end.PruneGuarded == st.PruneGuardedRequestPending {
				end.PruneGuarded, again = "", true
			}
		}
		st.endRequest(end)
		if st.LastGoodCommit == res.Commit && res.Commit != "" {
			st.LastGoodRef = followedRef(&binding, opts)
		}
		if !windowWait.IsZero() {
			st.WindowWait = windowWait
		}
	})
	if !windowWait.IsZero() {
		r.armWindow(binding.Name, windowWait)
	}
	if moved.asks() {
		log("TRIGGER", moved.String()+" was asked for another package than "+res.Commit+": it ended because the package changed, and the run went on as the policy says; ask again", nil)
	}
	if again {
		log("TRIGGER", fmt.Sprintf("The run recorded a promotion and pruned nothing: prune_guarded_request %q is run again for %s", req.PruneGuarded, res.Commit), nil)
		r.schedule(binding.Name, TriggerManual, nil)
	}
	metrics.ran(binding.Name, res.Outcome, time.Since(start))
	switch {
	case res.Outcome == OutcomeApplied && len(res.Gated) > 0:
		// Not applied yet: the deployments wait for an operator. The image
		// updates are settled when they are decided.
		log("APPROVAL", "The apply waits for approval: "+gatedText(res.Gated), nil)
		if gated > 0 && !unregistered(ctx) {
			notifier.Notify(Notification{Event: config.NotifyAwaitingApproval, Binding: binding.Name, Commit: res.Commit, Operation: res.Operation,
				Summary: "the apply waits for approval: " + gatedText(res.Gated)})
		}
	case res.Outcome == OutcomeApplied:
		note := Notification{Event: config.NotifyApplied, Binding: binding.Name, Commit: res.Commit, Operation: res.Operation, Summary: res.String()}
		if trigger == triggerHeal {
			note.Event, note.Summary = config.NotifyHealed, "the drift is healed: "+res.String()
		}
		if !unregistered(ctx) {
			notifier.Notify(note)
			r.settleImages(ctx, env, &binding, res.Commit, nil, log)
		}
	}
	return nil
}

// heal sets the drifted releases of a binding back to what they deployed
// (gitops-rigger-design.md 5.5): each is rolled back to its deployed
// revision, which writes the resources of that revision again, without a
// fetch, a plan or the value forms of a tree. A revision holds no
// write-only secrets (writeOnlySecretTypes), so a release whose drift
// includes them is not rolled back: a tree binding applies the stacks of
// such releases again from its last good commit with their secrets
// (Runner.HealTree), and a stack binding, whose secrets the deployer does
// not hold, leaves them drifted and says so. The drift is read again
// first; a release whose drift the policy no longer heals, or that no
// longer drifts, is left alone. phase is the phase of the binding before
// the heal, which it keeps.
func (r *Reconciler) heal(ctx context.Context, env *runEnv, b *config.GitOpsBinding, phase string, start time.Time, log func(phase, details string, err error)) error {
	metrics, _ := r.observers()
	notifier := env.notifier
	st, err := r.updateStatus(ctx, b, nil)
	if err != nil {
		st = &BindingStatus{Binding: b.Name}
	}

	restore := func(change func(*BindingStatus)) {
		r.saveStatus(ctx, b, log, func(st *BindingStatus) {
			st.Phase = phase
			if change != nil {
				change(st)
			}
		})
	}

	fail := func(err error) error {
		switch {
		case unregistered(ctx):
			log("CANCELLED", "The binding is unregistered: the heal is cancelled", nil)
			return err
		case stopped(ctx, err):
			// No failure of the heal: the next drift check of the leader heals.
			log("CANCELLED", "The heal is stopped: the instance no longer leads or stops", err)
			return err
		}
		log("FAILED", "The heal failed", err)
		restore(func(st *BindingStatus) { st.LastError = safeError(err) })
		metrics.ran(b.Name, "failed", healTook(start))
		notifier.Notify(Notification{Event: config.NotifyFailed, Binding: b.Name, Commit: st.LastGoodCommit,
			Summary: "the heal failed", Error: safeError(err)})
		return err
	}

	if env.err != nil {
		return fail(env.err)
	}

	if why := healHeld(b, st, r.now()); why != "" {
		log("SKIPPED", "Not healed now: "+why+"; the next drift check heals it", nil)
		restore(func(st *BindingStatus) { st.HealPending = true })
		metrics.ran(b.Name, "skipped", 0)
		return nil
	}

	drifted, err := Drifted(ctx, r.apiClient(), b.Region, st.stackRefs(b))
	if err != nil {
		return fail(err)
	}

	ok, err := healAllowedBy(env.tree, b, drifted)
	switch {
	case err != nil:
		return fail(err)
	case len(drifted) == 0 || !ok:
		log("SUCCESS", "Nothing to heal: the drift is gone, or the policy does not heal it now", nil)
		restore(func(st *BindingStatus) { st.Drifted, st.LastDriftCheck = drifted, r.now() })
		metrics.ran(b.Name, OutcomeInSync, healTook(start))
		return nil
	}

	rollback, reapply, unhealed := healPaths(env.tree, b, drifted)

	// A release whose write-only secrets drifted is not rolled back: the
	// rollback would not restore them and would hide the drift. It stays
	// drifted and reported.
	if len(unhealed) > 0 {
		texts := make([]string, 0, len(unhealed))
		for i := range unhealed {
			texts = append(texts, notHealedText(&unhealed[i]))
		}
		log("DRIFT", "Not healed: "+strings.Join(texts, "; "), nil)
		if !unregistered(ctx) {
			notifier.Notify(Notification{Event: config.NotifyDrifted, Binding: b.Name, Commit: st.LastGoodCommit,
				Summary: strings.Join(texts, "; "), Drifted: unhealed})
		}
	}

	// Each release is rolled back with the client of its stack (the stack's
	// own token in norca-gitops); a stack that has none blocks the heal
	// before anything is rolled back or applied.
	clients := make([]APIClient, len(rollback))
	for i, d := range slices.Concat(rollback, reapply) {
		c, err := env.stackClient(b, d.Stack)
		if err != nil {
			return fail(err)
		}
		if i < len(rollback) {
			clients[i] = c
		}
	}

	var healed []string
	for i, d := range rollback {
		if d.Revision == 0 {
			return fail(fmt.Errorf("the release %s/%s has no deployed revision to restore", d.Namespace, d.Release))
		}
		rev, err := RollbackRelease(ctx, clients[i], ReleaseRef{Namespace: d.Namespace, Name: d.Release}, b.Region, d.Revision)
		if err != nil {
			return fail(err)
		}
		log(PhaseApply, fmt.Sprintf("release %s/%s set back to revision %d (now revision %d)", d.Namespace, d.Release, d.Revision, rev), nil)
		healed = append(healed, d.Namespace+"/"+d.Release)
	}

	var operation string
	if len(reapply) > 0 {
		res, err := r.healTree(ctx, env, b, st.LastGoodCommit, reapply, log)
		if err != nil {
			return fail(err)
		}
		operation = res.Operation
		for _, d := range reapply {
			log(PhaseApply, fmt.Sprintf("release %s/%s applied again from commit %s with the secrets of the workbook", d.Namespace, d.Release, shortCommit(st.LastGoodCommit)), nil)
			healed = append(healed, d.Namespace+"/"+d.Release)
		}
	}

	if len(healed) == 0 {
		log("SKIPPED", "Nothing healed: no drifted release can be set back without its secrets", nil)
		restore(func(st *BindingStatus) { st.HealPending = false })
		metrics.ran(b.Name, "skipped", 0)
		return nil
	}

	summary := "the drift is healed: " + strings.Join(healed, ", ")
	log("SUCCESS", fmt.Sprintf("%s, in %dms", summary, time.Since(start).Milliseconds()), nil)
	// The drift stays recorded: the next check replaces it, and a drift
	// the heal did not end is not healed again.
	restore(func(st *BindingStatus) { st.LastError, st.HealPending = "", false })
	metrics.ran(b.Name, OutcomeApplied, healTook(start))
	if !unregistered(ctx) {
		notifier.Notify(Notification{Event: config.NotifyHealed, Binding: b.Name, Commit: st.LastGoodCommit, Operation: operation,
			Summary: summary, Drifted: slices.Concat(rollback, reapply)})
	}
	return nil
}

// healPaths sorts the drifted releases of a heal: those rolled back to
// their deployed revision; those of a tree binding whose write-only
// secrets drifted, which the tree applier applies again from the last
// good commit with their secrets; and those whose write-only secrets
// drifted but that nothing here can restore (a stack binding: the
// deployer does not hold its secrets), which are left drifted.
func healPaths(tree TreeApplier, b *config.GitOpsBinding, drifted []DriftedRelease) (rollback, reapply, unhealed []DriftedRelease) {
	_, healer := tree.(TreeHealer)

	for _, d := range drifted {
		switch {
		case len(writeOnlyDrift(&d)) == 0:
			rollback = append(rollback, d)
		case b.IsTree() && healer:
			reapply = append(reapply, d)
		default:
			unhealed = append(unhealed, d)
		}
	}
	return rollback, reapply, unhealed
}

// healTree applies the stacks of the drifted releases of a tree binding
// again from the commit, with the daemon's client: the tree applier sends
// their write-only secrets, which a rollback can't.
func (r *Reconciler) healTree(ctx context.Context, env *runEnv, b *config.GitOpsBinding, commit string, drifted []DriftedRelease, log func(phase, details string, err error)) (*Result, error) {
	if commit == "" {
		return nil, errors.New("the binding has no good commit to apply again")
	}

	opts := r.fetchOptions(b)
	opts.CommitSHA = commit
	runner := Runner{Client: env.client, Tree: env.tree, Unattended: true, Report: func(e Event) { log(e.Phase, e.Details, nil) }}
	return runner.HealTree(ctx, b, opts, drifted)
}

// settleImages settles the pending image updates of a binding after a run
// that applied (runErr nil) or failed (5.11): it logs and notifies what it
// cleared and what failed. A binding that only plans settles nothing. The
// markers are read and written with the client of the run: with a preparer
// (norca-gitops), the binding's token, never the reconciler's own identity.
// When the tree applier gives the stacks tokens of their own (StackClients),
// what a stack runs is read with its client, a stack without one is left
// out, and the marker goes with the binding's own client.
func (r *Reconciler) settleImages(ctx context.Context, env *runEnv, b *config.GitOpsBinding, commit string, runErr error, log func(phase, details string, err error)) {
	if b.PlanOnly() {
		return
	}
	ctx = context.WithoutCancel(ctx)
	st, err := r.updateStatus(ctx, b, nil)
	if err != nil {
		log("WARN", "The pending image updates were not looked at: the status was not read", err)
		return
	}
	marker, err := env.bindingClient(b)
	if err != nil {
		log("WARN", "The pending image updates were not settled", err)
		return
	}
	cleared, failed, err := settleImageUpdates(ctx, marker, env.stackClients(b), b, st, runErr)
	if err != nil {
		log("WARN", "The pending image updates were not settled", err)
	}
	notifier := env.notifier
	for _, u := range cleared {
		log("IMAGE", "The image update "+u.String()+" runs and is healthy: its marker is cleared", nil)
		notifier.Notify(Notification{Event: config.NotifyImageUpdated, Binding: b.Name, Commit: commit,
			Summary: "the image update " + u.String() + " is applied and healthy"})
	}
	for _, u := range failed {
		log("IMAGE", fmt.Sprintf("The image update %s failed (%d times): the updater proposes it no more until its marker is deleted", u.String(), u.Failures), nil)
		notifier.Notify(Notification{Event: config.NotifyImageFailed, Binding: b.Name, Commit: commit,
			Summary: "the image update " + u.String() + " failed", Error: u.LastError})
	}
}

// saveStatus changes the status of a binding; a status that can't be kept
// is logged, it does not fail the run. The context of a run that was
// cancelled still lets the status be written.
func (r *Reconciler) saveStatus(ctx context.Context, b *config.GitOpsBinding, log func(phase, details string, err error), change func(*BindingStatus)) {
	if unregistered(ctx) {
		// The binding is gone: nothing is written for it.
		return
	}
	ctx = context.WithoutCancel(ctx)
	if _, err := r.updateStatus(ctx, b, change); err != nil {
		log("WARN", "The binding status was not written", err)
	}
}

// SetLoopsOnRegister has RegisterBinding after StartPolling start the poll
// and drift loops of a new binding and replace those of a binding registered
// again with other intervals (norca-gitops, whose Bindings come and change
// while it runs). Off, the default, the loops are those StartPolling
// started: the daemon and the workbook watcher register their bindings again
// on a reload, whose intervals only a restart changes. Call it before
// StartPolling.
func (r *Reconciler) SetLoopsOnRegister(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loopsOnRegister = on
}

// SetNoPoll turns the polls off; the drift checks still run.
func (r *Reconciler) SetNoPoll(off bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.noPoll = off
}

// StartPolling starts a poll of every binding that has a poll interval, and
// a drift check of every binding that has a drift interval
// (gitops-rigger-design.md 5.3): it asks the Git host for the head of the
// binding's branch or tag and starts a run when the head is a commit the
// binding has not applied, as a webhook would. Close stops it.
func (r *Reconciler) StartPolling() {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.bindings))
	for name := range r.bindings {
		names = append(names, name)
	}
	r.polling = true
	r.wg.Go(func() { r.armStoredWindows(r.ctx, names) })
	for name, b := range r.bindings {
		// The loops of a binding end with the reconciler or with
		// UnregisterBinding.
		r.startLoops(name, &b)
	}
}

// pollLoop polls a binding until the reconciler closes, the first time
// after a random part of the interval, so that many bindings do not ask at
// once, then every interval with a jitter of a tenth.
func (r *Reconciler) pollLoop(ctx context.Context, name string, every time.Duration) {
	wait := time.Duration(rand.Int64N(int64(every))) //nolint:gosec // G404: the jitter of a poll, no secret
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		r.PollOnce(ctx, name)
		wait = every + time.Duration(rand.Int64N(int64(every)/10+1)) //nolint:gosec // G404: the jitter of a poll, no secret
	}
}

// PollOnce looks at the head of a binding once, records it, and schedules a
// run when the head needs one.
func (r *Reconciler) PollOnce(ctx context.Context, name string) {
	b, ok := r.binding(name)
	if !ok {
		return
	}
	// The secrets and the client of the binding, read for this poll.
	env := r.prepare(ctx, b)
	var head string
	err := env.err
	opts := r.fetchOptions(&env.binding)
	if pollsAnotherRef(&env.binding) {
		// The poll follows the tag or branch the filters deployed last.
		if st, serr := r.updateStatus(ctx, &b, nil); serr == nil {
			pollRef(opts, st.LastGoodRef)
		}
	}
	switch {
	case err != nil:
	case b.IsFederation():
		head, err = r.federationHead(ctx, env.client, &env.binding)
	case b.IsSource():
		head, err = r.sourceHead(ctx, env.client, &env.binding)
	default:
		head, err = r.head(ctx, opts)
	}

	if unregistered(ctx) {
		return
	}

	var (
		run   bool
		gated *BindingStatus
	)
	_, serr := r.updateStatus(ctx, &b, func(st *BindingStatus) {
		if len(st.AwaitingApproval) > 0 {
			cp := *st
			gated = &cp
		}
		st.LastPoll = r.now()
		if err != nil {
			st.LastPollError = safeError(err)
			return
		}
		st.LastPollError = ""
		run = st.NeedsRun(head, b.MaxFailures(), r.now())
		if !run && st.Phase == PhaseApplying && !r.active(name) {
			// No run of this process is behind the Applying: a run or heal
			// was stopped (a shutdown, a lost lease) and wrote nothing
			// more. It runs again, the good commit too, as it may.
			run, _ = st.ShouldRun(head, b.MaxFailures(), r.now())
		}
		// Watched also while paused or Degraded.
		st.sees(head, b.IsFederation())
	})
	// The poll looks at the deployments that wait for approval too: the
	// binding is InSync when they succeed.
	if gated != nil && env.err == nil && !r.active(name) {
		r.checkApproval(ctx, env, gated, triggerApproval)
	}
	metrics, _ := r.observers()
	switch {
	case err != nil:
		metrics.polled(b.Name, "error")
		r.logger.Log(LogEntry{BindingName: b.Name, Provider: b.EffectiveProvider(), Trigger: triggerPoll, Phase: "WARN", Details: "The poll failed", Error: err.Error()})
		return
	case serr != nil:
		r.logger.Log(LogEntry{BindingName: b.Name, Provider: b.EffectiveProvider(), Trigger: triggerPoll, Phase: "WARN", Details: "The binding status was not read", Error: serr.Error()})
	}
	metrics.polled(b.Name, "ok")
	if !run {
		return
	}

	event := &WebhookEvent{Provider: b.EffectiveProvider(), Event: "poll", CommitSHA: head}
	switch {
	case opts.Tag != "":
		event.Tag = opts.Tag
	case opts.Branch != "":
		event.Branch = opts.Branch
	default:
		// A ref or the default branch: the commit pins the run.
		event.Branch = namedRef(opts, defaultBranch)
	}
	r.ScheduleTrigger(name, triggerPoll, event)
}

// stackKey names the stack directory of a binding and where it goes.
func stackKey(b *config.GitOpsBinding) string {
	if b.IsFederation() {
		return strings.Join([]string{b.Namespace, federationStack}, "/")
	}
	if b.IsSource() {
		return strings.Join([]string{b.Region, b.Namespace, "source", b.RegistryName(), b.Source}, "/")
	}
	repo := b.EffectiveRepo()
	host, _ := repoHostPath(repo.URL)
	subpath, _ := cleanSubpath(repo.Subpath)
	return strings.Join([]string{b.Region, b.Namespace, host, repoPath(repo.URL), subpath}, "\x00")
}

// currentHead returns the event with the commit its branch or tag has now
// in place of the commit of its payload; on an error, with no commit, so
// the fetch takes the tip by its name.
func (r *Reconciler) currentHead(ctx context.Context, b *config.GitOpsBinding, event *WebhookEvent) (*WebhookEvent, error) {
	now := *event
	now.CommitSHA = ""
	opts := r.fetchOptions(b)
	applyEvent(opts, &now)
	head, err := r.head(ctx, opts)
	if err != nil {
		return &now, err
	}
	if head != event.CommitSHA {
		// The message was of the pushed commit.
		now.Message = ""
	}
	now.CommitSHA = head
	return &now, nil
}

// pollsAnotherRef tells whether the webhook filters of a binding may
// deploy a tag or branch other than the one it names: then the good commit
// may come from another ref than the poll's.
func pollsAnotherRef(b *config.GitOpsBinding) bool {
	if b.IsSource() || b.EffectiveRepo().Ref != "" || b.Webhook == nil {
		return false
	}
	return len(b.Webhook.FilterTags) > 0 || len(b.Webhook.FilterBranches) > 0
}

// followedRef is the tag or branch a successful run fetched, which the poll
// follows from then on (LastGoodRef); empty for a binding whose filters
// deploy only what it names.
func followedRef(b *config.GitOpsBinding, opts *FetchOptions) string {
	switch {
	case !pollsAnotherRef(b):
		return ""
	case opts.Tag != "":
		return "refs/tags/" + opts.Tag
	case opts.Branch != "":
		return "refs/heads/" + opts.Branch
	}
	return ""
}

// pollRef points the options of a poll at the tag or branch the good
// commit came from (followedRef), when there is one.
func pollRef(opts *FetchOptions, ref string) {
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		opts.Tag, opts.Branch = tag, ""
	} else if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		opts.Branch, opts.Tag = branch, ""
	}
}

// applyEvent points the options at what an event carries: its branch or
// tag, and the commit the run takes (the head the poll or currentHead
// read). A binding pinned by ref keeps its ref: the ref is resolved by its
// own rule (refNames), never as the event names it, so a tag pushed with
// the name of the branch the ref names, or a branch named after the tag,
// does not take its place; only the commit is taken.
func applyEvent(opts *FetchOptions, event *WebhookEvent) {
	switch {
	case event == nil:
	case opts.Ref != "":
		opts.CommitSHA = event.CommitSHA
	case event.Tag != "":
		opts.Tag, opts.Branch, opts.Ref = event.Tag, "", ""
		opts.CommitSHA = event.CommitSHA
	case event.Branch != "":
		opts.Branch, opts.Ref = event.Branch, ""
		opts.CommitSHA = event.CommitSHA
	}
}

func getEventCommit(e *WebhookEvent) string {
	if e != nil {
		return e.CommitSHA
	}
	return ""
}

func getEventAuthor(e *WebhookEvent) string {
	if e != nil {
		return e.Author
	}
	return ""
}

// healTook is how long a heal took, at least a nanosecond: a heal that ran
// is timed even when the clock did not move (coarse clocks).
func healTook(start time.Time) time.Duration {
	return max(time.Since(start), time.Nanosecond)
}

// healHeld says why a drift of the binding is not healed now: deployments
// that wait for approval, one that was rejected, replaced or failed after its
// approval, the freeze file of its commit, or a change window that is
// closed; "" when it may.
func healHeld(b *config.GitOpsBinding, st *BindingStatus, now time.Time) string {
	switch {
	case st.Phase == PhaseAwaitingApproval:
		// The releases that wait are deployed as they should be: a rollback
		// would submit their versions again.
		return "the deployments of the commit " + shortCommit(st.ApprovalCommit) + " wait for approval"
	case st.RejectedCommit != "":
		// Their job is back on its previous version, which the servers
		// report as drift: a heal would submit the rejected version again.
		return "a deployment of the commit " + shortCommit(st.RejectedCommit) + " was " + st.RejectedText() + "; a new commit or gitops sync applies it again"
	case st.FailedApprovalCommit != "" && st.FailedApprovalCommit == st.LastFailedCommit:
		// The deployed revision of the release is the version that failed,
		// which never became stable: a heal would submit it for approval
		// again.
		return "a deployment of the commit " + shortCommit(st.FailedApprovalCommit) + " failed after the approval; a new commit or gitops sync applies it again"
	case st.Frozen != "":
		return "the commit is frozen (" + st.Frozen + ")"
	case !b.ChangeWindow().Open(now):
		return "outside the change window " + b.Policy.Window
	}
	return ""
}

// armWindow starts a run of the binding at the opening of its change
// window, in place of a timer set before.
func (r *Reconciler) armWindow(name string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if t, ok := r.windowTimers[name]; ok {
		t.Stop()
	}
	r.windowTimers[name] = r.afterFunc(max(at.Sub(r.now()), 0), func() {
		r.ScheduleTrigger(name, triggerWindow, nil)
	})
}

// armStoredWindows sets the timers of the bindings whose status waits for
// the change window: a restarted daemon applies when it opens.
func (r *Reconciler) armStoredWindows(ctx context.Context, names []string) {
	for _, name := range names {
		st, err := r.Status(ctx, name)
		if err == nil && !st.WindowWait.IsZero() {
			r.armWindow(name, st.WindowWait)
		}
	}
}

// eventRef is the branch or tag an event names, "" when none. A full ref
// is the branch or tag it names: the poll of a binding of ref =
// "refs/heads/main" names the ref as it is written, a push the branch.
func eventRef(e *WebhookEvent) string {
	if e == nil {
		return ""
	}
	full := func(r string) string {
		if t, ok := strings.CutPrefix(r, "refs/tags/"); ok {
			return "tag " + t
		}
		if b, ok := strings.CutPrefix(r, "refs/heads/"); ok {
			return "branch " + b
		}
		return ""
	}
	switch {
	case e.Tag != "":
		if r := full(e.Tag); r != "" {
			return r
		}
		return "tag " + e.Tag
	case e.Branch != "":
		if r := full(e.Branch); r != "" {
			return r
		}
		// Another ref (refs/pull/1/head) is no branch: compared as it is.
		if strings.HasPrefix(e.Branch, "refs/") {
			return e.Branch
		}
		return "branch " + e.Branch
	}
	if r := full(e.Ref); r != "" {
		return r
	}
	return e.Ref
}
