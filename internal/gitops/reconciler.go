// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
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
	// chosen are the tags and branches that pushes and gitops sync chose for
	// the bindings and that the status does not have yet (choose).
	chosen map[string]choice
	// owed counts the runs that a person asked for and that ended before the
	// status knew of them: its next write makes them due (BindingStatus.ask).
	owed map[string]int
	// recorders write the choices of pushes; recordEvery is the time between
	// two tries, and recordWait how long a webhook waits for the first one.
	recorders               map[string]*choiceRecorder
	recordEvery, recordWait time.Duration
	// errOut takes what is lost with the process (SetErrorOutput).
	errOut io.Writer
	// tree runs the tree bindings.
	tree TreeApplier
	// noPoll turns the polls off; the drift checks go on.
	noPoll bool
	// metrics and notifier record and announce what the bindings do; nil
	// records and sends nothing.
	metrics  *Metrics
	notifier *Notifier
	// gitPath is the hop to the Git servers; nil connects directly.
	gitPath *netpath.Path
	// sources are where the runs fetch the sources of their stacks.
	sources Sources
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
	trigger string        // what the pending event came from
	next    *WebhookEvent // a push that came after the gitops sync that is pending
	waiting bool          // the timer is set
	running bool
	healing bool                    // the run under way is a heal, which carries no request
	recheck bool                    // the pending event is of a poll that looked during a run (stillNeeded)
	pushed  bool                    // a push chose a tag or branch since the last run took its event (chooseForRun)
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
		chosen:       make(map[string]choice),
		owed:         make(map[string]int),
		recorders:    make(map[string]*choiceRecorder),
		recordEvery:  30 * time.Second,
		recordWait:   3 * time.Second,
		errOut:       io.Discard,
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

// SetErrorOutput sets where a reconciler that closes says what is lost with it: its
// log ends with the process, and nobody reads it then (nowhere by default). Call it
// before the first run.
func (r *Reconciler) SetErrorOutput(w io.Writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errOut = w
}

// SetTreeApplier sets what runs the tree bindings. Call it before the first
// run.
func (r *Reconciler) SetTreeApplier(t TreeApplier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tree = t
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

// SetSources sets where the runs fetch the sources of their stacks (a
// temporary cache by default). Call it before the first run.
func (r *Reconciler) SetSources(s Sources) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sources = s
}

// sourcesOf is where the runs fetch the sources of their stacks.
func (r *Reconciler) sourcesOf() Sources {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sources
}

// fetchOptions are the fetch options of a binding over the Git path.
func (r *Reconciler) fetchOptions(b *config.GitOpsBinding) *FetchOptions {
	return r.overGitPath(FetchOptionsFor(b))
}

// overGitPath has the options reach the Git host over the Git path.
func (r *Reconciler) overGitPath(opts *FetchOptions) *FetchOptions {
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
// writes it, holding the binding's status lock. A tag or branch that was
// chosen for the binding is in every status that is read, and is written with
// the next change of it. change is called again when another writer came before
// (StatusStore.Change), so it sets each variable outside it at every call.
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
	// A run that started before a change of the plan has the binding of then.
	present, registered := r.bindings[b.Name]
	r.mu.Unlock()

	lock.Lock()
	defer lock.Unlock()

	pick, chosen := r.chosenFor(b.Name)
	owed := r.owes(b.Name, 0)
	if change == nil {
		st, err := store.Load(ctx, b)
		if err != nil {
			return nil, err
		}
		if chosen && !st.follow(pick, r.now()) {
			// The status has it already.
			r.recorded(b.Name, pick)
		}
		st.owe(owed)
		metrics.observe(b.Name, st)
		return st, nil
	}
	st, err := store.Change(ctx, b, func(st *BindingStatus) {
		if chosen {
			st.follow(pick, r.now())
		}
		if registered {
			st.keepFollowed(&present)
		}
		st.owe(owed)
		change(st)
		st.Updated = r.now()
	})
	if err != nil {
		return st, err
	}
	if chosen {
		r.recorded(b.Name, pick)
	}
	r.owes(b.Name, owed)
	metrics.observe(b.Name, st)
	return st, nil
}

// owe keeps that the run of an event of a person ended without its status. The next
// write of the status makes the run due, and gitops sync goes to the branch of the
// plan then too.
func (r *Reconciler) owe(b *config.GitOpsBinding, event *WebhookEvent) {
	if event.isFollowed() {
		return // the status has it (ScheduleFollowed)
	}
	ref, _ := chosenRef(b, event)
	r.chooseForRun(b, event, ref)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owed[b.Name]++
}

// owes returns how many runs the status of a binding does not know of (owe), and
// forgets the written ones first.
func (r *Reconciler) owes(name string, written int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owed[name] -= written; r.owed[name] <= 0 {
		delete(r.owed, name)
	}
	return r.owed[name]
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
// notification: a shutdown is no failure of a binding. Only the tag or branch
// of a push that has not run is written, for the next process. It can be
// called more than once.
func (r *Reconciler) Close() {
	r.cancelOnShutdown()

	asked := map[string]*WebhookEvent{}
	r.mu.Lock()
	r.closed = true
	for name, d := range r.debouncers {
		if d.pending != nil && d.trigger == TriggerManual {
			asked[name] = d.pending
		}
		if d.timer != nil {
			d.timer.Stop()
		}
		d.waiting, d.pending, d.next = false, nil, nil
	}
	for _, t := range r.windowTimers {
		t.Stop()
	}
	r.mu.Unlock()
	r.cancel(errClosed)
	r.wg.Wait()
	for name, event := range asked {
		if b, ok := r.binding(name); ok {
			r.owe(&b, event)
		}
	}
	r.recordChosen()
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
// sequential events become one run against the latest of them. What the push
// chose is written into the status at once: the channel is closed after the
// first try (AwaitRecords).
func (r *Reconciler) Schedule(name string, event *WebhookEvent) <-chan struct{} {
	return r.schedule(name, triggerWebhook, event)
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

// rankSync is the triggerRank of gitops sync and of a sync request.
const rankSync = 5

// triggerRank orders the events of a binding that become one run: what a person
// asked for, then a push, then a changed Binding (ScheduleFollowed), then the
// opening of the change window, a poll and a heal.
func triggerRank(trigger string, event *WebhookEvent) int {
	switch {
	case trigger == TriggerManual && !event.isFollowed():
		return rankSync
	case trigger == triggerWebhook:
		return 4
	case trigger == TriggerManual:
		return 3
	case trigger == triggerWindow:
		return 2
	case trigger == triggerPoll:
		return 1
	}
	return 0
}

// RunRequest is what a person asked of a binding beside a run: norca-gitops
// takes the requests of a Binding's spec with it (ScheduleRequest). Each
// request is named by its value in the spec. A request is kept in the status
// of the binding, pending until a run ended it (BindingStatus), so the runs
// read it there: a retry of a failed run, the run of a new leader and the run
// of a restarted operator carry it as the first run did.
type RunRequest struct {
	// Sync is a sync request (sync_request): the binding runs now, as a
	// push would.
	Sync string
}

// asks reports whether the request asks anything.
func (q RunRequest) asks() bool { return q.Sync != "" }

// String names the requests, for a log.
func (q RunRequest) String() string {
	return fmt.Sprintf("sync_request %q", q.Sync)
}

// ScheduleRequest takes the requests of a person for a binding: req is all
// the person asks of it now (the sync_request of the spec of a Binding,
// served or empty too). It records in the status those no run has ended as
// pending, and runs the binding by hand (TriggerManual). It reports whether
// it scheduled a run. A request the status names served is not taken again.
// A pending request req no longer names was taken back: it is dropped from
// the status, not served, and no run that starts after carries it.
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
			left = cur.takeRequest(req, r.now())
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

	r.ScheduleTrigger(name, TriggerManual, &WebhookEvent{ofRequest: true})

	return true, nil
}

// servesRequest reports whether a run that is no sync does what a sync request asks for: it
// applies the head of the branch or ref of the plan, read after the request was
// recorded. A poll read the head before, and outside the change window a run that
// no person started only plans.
func (r *Reconciler) servesRequest(b *config.GitOpsBinding, trigger string, event *WebhookEvent) bool {
	if ref, _ := chosenRef(b, event); ref != "" || trigger == triggerPoll {
		return false
	}
	_, closed := windowOpens(b, r.now())
	return trigger == TriggerManual || !closed
}

// giveWay schedules the sync that a pending request asks for in the place of a run
// that does not serve it. A push that chose another tag or branch runs after it,
// unless a newer event came.
func (r *Reconciler) giveWay(b *config.GitOpsBinding, trigger string, event *WebhookEvent) {
	var after *WebhookEvent
	if ref, _ := chosenRef(b, event); trigger == triggerWebhook && ref != "" {
		push := *event
		push.gaveWay = true
		after = &push
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.debouncer(b.Name)
	switch {
	case r.closed || (d.pending != nil && triggerRank(d.trigger, d.pending) == rankSync):
		return // the sync there is newer than the push
	case d.pending != nil && d.trigger == triggerWebhook:
		// It is newer than the push of the run.
		if after = nil; d.pushed {
			if ref, _ := chosenRef(b, d.pending); ref != "" {
				after = d.pending
			}
		}
	}
	d.pending, d.trigger, d.recheck, d.next = &WebhookEvent{ofRequest: true}, TriggerManual, false, after
	d.pushed = after != nil
	r.arm(b.Name, d)
}

// debouncer is the debouncer of a binding. r.mu is held.
func (r *Reconciler) debouncer(name string) *debouncer {
	d, ok := r.debouncers[name]
	if !ok {
		d = &debouncer{}
		r.debouncers[name] = d
	}
	return d
}

// arm starts the debounce time of the pending event. r.mu is held.
func (r *Reconciler) arm(name string, d *debouncer) {
	if d.timer != nil {
		d.timer.Stop()
	}
	d.waiting = true
	d.timer = time.AfterFunc(r.debounce, func() { r.fire(name, d) })
}

// ScheduleTrigger is Schedule with the name of what the event came from.
func (r *Reconciler) ScheduleTrigger(name, trigger string, event *WebhookEvent) {
	r.schedule(name, trigger, event)
}

func (r *Reconciler) schedule(name, trigger string, event *WebhookEvent) <-chan struct{} {
	nothing := make(chan struct{})
	close(nothing)
	var recorded <-chan struct{} = nothing
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return recorded
	}
	d := r.debouncer(name)
	if event == nil {
		event = &WebhookEvent{}
	}
	b := r.bindings[name]
	// The event may be of other bindings too.
	mine := *event
	mine.accepted = r.now()
	if trigger == triggerWebhook {
		mine.repo = SanitizeURL(b.EffectiveRepo().URL)
	}
	event = &mine
	if ref, ok := chosenRef(&b, event); ok && trigger == triggerWebhook {
		r.choose(name, chosenAt(&b, ref, event.accepted))
		d.pushed = true
		recorded = r.startRecord(name)
	}
	if d.pending != nil && triggerRank(trigger, event) < triggerRank(d.trigger, d.pending) {
		// The run that waits does what this event asks for too: it takes the
		// head as it is then. But a gitops sync goes to the branch of the plan,
		// so a push after it that chose something else runs after the sync.
		if ref, ok := chosenRef(&b, event); ok && trigger == triggerWebhook {
			if d.next = nil; ref != "" {
				d.next = event
			}
		}
		return recorded
	}
	d.next = nil
	d.pending, d.trigger = event, trigger
	d.recheck = trigger == triggerPoll && d.running
	r.arm(name, d)
	return recorded
}

func (r *Reconciler) fire(name string, d *debouncer) {
	r.mu.Lock()
	d.waiting = false
	if r.closed || d.running || d.pending == nil {
		r.mu.Unlock()
		return
	}
	event, trigger, recheck, chose := d.pending, d.trigger, d.recheck, d.pushed
	d.pending, d.trigger, d.recheck, d.next = d.next, triggerWebhook, false, nil
	d.pushed = d.pending != nil // only a push that chose something waits there
	d.running, d.healing = true, trigger == triggerHeal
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
		switch {
		case recheck && !r.stillNeeded(runCtx, name, event):
		case trigger != triggerWebhook || r.stillPushed(runCtx, name, event, chose):
			_ = r.reconcile(runCtx, name, trigger, event)
		case r.asked(runCtx, name):
			// The push stood in the place of a run that is due. As the push, that one
			// waits for the change window.
			_ = r.reconcile(runCtx, name, triggerPoll, &WebhookEvent{Event: eventFollowed})
		}

		r.mu.Lock()
		d.running, d.healing, d.cancel = false, false, nil
		again := d.pending != nil && !d.waiting && !r.closed
		r.mu.Unlock()
		if again {
			r.fire(name, d)
		}
	}()
}

// stillNeeded says whether the head that a poll saw during a run needs a run
// of its own now that the run has ended. The status the poll read did not
// have the outcome of that run, which may have been of the same commit.
func (r *Reconciler) stillNeeded(ctx context.Context, name string, event *WebhookEvent) bool {
	b, ok := r.binding(name)
	if !ok {
		return false
	}
	st, err := r.updateStatus(ctx, &b, nil)
	if err != nil {
		// The run reads the status itself, and says so when it cannot.
		return true
	}
	// Applying after its end: the run was stopped and wrote no outcome.
	return st.Phase == PhaseApplying || st.countsFor(&b).NeedsRun(getEventCommit(event), b.MaxFailures(), r.now())
}

// ReconcileBinding runs a binding: it fetches its stack directory and has
// the servers plan and apply it. The event selects what to fetch: its
// branch or tag at the commit the poll saw, or, for a webhook, at the head
// they have when the run starts. When the status holds a request of a person as
// pending (RunRequest), the run carries it if it applies what the request asks for
// (servesRequest), and otherwise the sync of the request runs first. A request is
// served when such a run succeeds, when it fails and is not retried, when its branch
// or ref is not there again and again (nothingThere), and when the binding is paused.
// Any other failure and a run that is stopped leave it pending for the next run.
func (r *Reconciler) ReconcileBinding(ctx context.Context, bindingName string, trigger string, event *WebhookEvent) error {
	if b, ok := r.binding(bindingName); ok && trigger == triggerWebhook {
		if ref, chooses := chosenRef(&b, event); chooses {
			r.chooseForRun(&b, event, ref)
		}
	}
	return r.reconcile(ctx, bindingName, trigger, event)
}

// reconcile is ReconcileBinding for an event of the debouncer: Schedule has recorded
// already what its push chose.
func (r *Reconciler) reconcile(ctx context.Context, bindingName string, trigger string, event *WebhookEvent) error {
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
	registered := binding
	env := r.prepare(ctx, binding)
	binding = env.binding

	// The binding may have changed after stillPushed looked.
	if why := unfitPush(&binding, event); why != "" {
		log("SKIPPED", "The push is left out: "+why, nil)
		r.sayLeftOut(ctx, &binding, why, log)
		metrics, _ := r.observers()
		metrics.ran(binding.Name, "skipped", 0)
		return nil
	}

	// The status decides whether this run may start: a paused binding, a
	// failed commit before its retry or a Degraded one do not run.
	// Without it the run does not start, as the poll does not: it may be
	// paused. The next poll or push tries again.
	st, err := r.updateStatus(ctx, &binding, nil)
	if err != nil {
		switch trigger {
		case TriggerManual:
			// The head may be the good commit, which no poll runs: what a person
			// asked for would be lost.
			r.owe(&binding, event)
		case triggerWindow:
			r.armWindow(binding.Name, r.now().Add(windowRetry))
		}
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
	st = st.countsFor(&registered)
	// The run takes what was asked for until now, with the binding as it is now:
	// one that changed since the start of the run still needs a run.
	asked := st.RunAsked
	if now, ok := r.binding(bindingName); !ok || !reflect.DeepEqual(now, registered) {
		asked = st.RunTaken
	}
	metrics, _ := r.observers()
	// A webhook is a trigger only: the run takes the head of the branch or
	// the tag as the Git host has it now, never the commit of the payload,
	// so a replayed or redelivered old push deploys nothing old. It is read after
	// the status, whose request of a person the run may serve.
	var headErr error // why the commit of this run is not known
	if trigger == triggerWebhook && event != nil && !binding.IsSource() && env.err == nil {
		event, headErr = r.currentHead(ctx, &binding, event)
		entry.CommitSHA = event.CommitSHA
	}
	// The opening of the change window and a changed Binding name no tag or
	// branch: the run takes the one that the binding follows.
	if trigger == triggerWindow || event.isFollowed() {
		event = followedEvent(&binding, st)
		if waits := followsOf(&binding, st).waits; waits != "" {
			log("SKIPPED", "Nothing runs by itself: "+waits, nil)
			metrics.ran(binding.Name, "skipped", 0)
			// Without polls nothing else tells the status.
			r.saveStatus(ctx, &binding, log, func(st *BindingStatus) { st.LastPollError = errWaits(waits).Error() })
			return nil
		}
		// Neither a window that opens nor a changed Binding is a word of a person
		// about the version. So the run needs the commit, as a poll does.
		if env.err == nil {
			if binding.IsSource() {
				event.CommitSHA, headErr = sourceHead(ctx, env.client, &binding, "")
			} else {
				event, headErr = r.currentHead(ctx, &binding, event)
			}
			entry.CommitSHA = event.CommitSHA
		}
		if trigger == triggerWindow && headErr != nil && !stopped(ctx, headErr) {
			// Nothing tells whether the commit may run. The wait stays in the status,
			// and the next poll or the timer looks again.
			log("SKIPPED", "The change window is open, but the head was not read: the run waits for the next try", headErr)
			metrics.ran(binding.Name, "skipped", 0)
			r.saveStatus(ctx, &binding, log, func(st *BindingStatus) { st.LastPollError = safeError(headErr) })
			r.armWindow(binding.Name, r.now().Add(windowRetry))
			return nil
		}
	}
	// A poll looks at the tag or branch that the binding followed then. When
	// a push chose another one since, a run would bring the older one back.
	if ref, ok := chosenRef(&binding, event); ok && trigger == triggerPoll && (ref != followedRef(&binding, st) || followsOf(&binding, st).waits != "") {
		log("SKIPPED", "The binding follows another tag or branch since the poll looked", nil)
		metrics.ran(binding.Name, "skipped", 0)
		return nil
	}
	// A sync request that is still pending after a run gets the commit before its sync. So a
	// failure before the run says its commit is one of this commit, and it answers the
	// request when no retry can end it. Without the head, the fetch says why.
	if event != nil && event.ofRequest && env.err == nil && !st.Paused && (st.FailedEarly || st.LastRun.After(st.SyncRequestedAt)) {
		if now, err := r.planHead(ctx, env, &binding); err == nil {
			now.ofRequest = true
			event, entry.CommitSHA = now, now.CommitSHA
		}
	}
	notifier := env.notifier
	// What a person asked of the binding and no run has ended yet. It is read from
	// the status only, so nothing is asked of the servers for a request that is not
	// recorded. A run of something else than the request asks for does not serve it, nor
	// one that does not start: the run of the request goes first.
	req := st.pendingRequest()
	runs, why := st.ShouldRun(getEventCommit(event), binding.MaxFailures(), r.now())
	bySync := trigger == TriggerManual && !event.isFollowed()
	plain := bySync && (event == nil || !event.ofRequest) // no request keeps it in the status
	serves := bySync || (runs && r.servesRequest(&binding, trigger, event))
	if !serves && trigger != triggerHeal && st.requestDue(r.now()) && (event == nil || !event.gaveWay) {
		log("TRIGGER", "The pending "+req.String()+" runs first", nil)
		r.giveWay(&binding, trigger, event)
		return nil
	}
	if !runs {
		// A changed Binding is no word about the version either, so it does not run a
		// rejected one. It runs one that failed: its run is due.
		if !bySync || st.Paused {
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
	if !serves {
		req = RunRequest{} // it stays pending
	}
	// gitops sync goes back to the branch of the plan, once it runs: one that
	// a pause skips changes nothing.
	if bySync {
		if event != nil && event.ofRequest && !st.SyncRequestedAt.IsZero() {
			event.accepted = st.SyncRequestedAt
		}
		ref, _ := chosenRef(&binding, event)
		r.chooseForRun(&binding, event, ref)
	}

	// started says that the status knows of the run, and fetched that it has the files
	// of its commit.
	started, fetched := false, false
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
			if trigger == TriggerManual && !started {
				r.owe(&binding, event)
			}
			return err
		}
		log("FAILED", "The run failed", err)
		failed := entry.CommitSHA
		if !started || (bySync && !fetched && IsTransient(err)) {
			// It did not come to the commit, also when the event names one.
			failed = ""
		}
		var degraded, ended bool
		r.saveStatus(ctx, &binding, log, func(st *BindingStatus) {
			was := st.Phase
			st.Failed(failed, err, binding.MaxFailures(), r.now())
			if failed != "" {
				st.FailedSpec = deployPrint(&registered)
			}
			st.take(asked)
			st.SyncDue = st.SyncDue || (failed == "" && plain)
			if entry.Operation != "" {
				st.LastOperation = entry.Operation
			}
			degraded = st.Phase == PhaseDegraded && was != PhaseDegraded
			// A failure that is retried keeps the requests of a person for
			// its retry; any other failure is their answer.
			gone := st.nothingThere(err, binding.MaxFailures())
			if ended = !st.retried() || gone; ended {
				st.endRequest(req)
			}
			if gone && req.asks() {
				st.LastError += fmt.Sprintf("; the sync ended after %d failures, ask again when it is there", st.ConsecutiveFailures)
			}
		})
		if req.asks() && trigger != triggerHeal {
			if ended {
				log("TRIGGER", "The failed run is not retried: "+req.String()+" ends with it; ask again once its cause is gone", nil)
			} else {
				log("TRIGGER", "The failed run is retried: its retry carries "+req.String(), nil)
			}
		}
		metrics.ran(binding.Name, "failed", time.Since(start))
		note := Notification{Event: config.NotifyFailed, Binding: binding.Name, Commit: entry.CommitSHA, Operation: entry.Operation,
			Summary: "the run failed", Error: safeError(err)}
		notifier.Notify(note)
		if degraded {
			note.Event = config.NotifyDegraded
			note.Summary = degradedText(&binding, err)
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
	if headErr != nil {
		// A run that fetched the tip would not see that the commit there was rejected.
		if trigger != triggerWebhook || st.RejectedCommit != "" || stopped(ctx, headErr) {
			return fail(fmt.Errorf("gitops binding %s: the head was not read: %w", binding.Name, headErr))
		}
		log("WARN", "The head was not read; the run fetches the tip of the branch or tag", headErr)
	}

	// Outside the change window a run only plans, and a run applies when
	// it opens; gitops sync applies. A heal decides for itself.
	var windowWait time.Time
	if at, closed := windowOpens(&binding, r.now()); closed && trigger != triggerHeal {
		if trigger == TriggerManual {
			log("TRIGGER", "gitops sync applies outside the change window "+binding.WindowText(r.now()), nil)
		} else {
			windowWait = at
			log("TRIGGER", fmt.Sprintf("Outside the change window %s: the run only plans; a run applies when it opens at %s",
				binding.WindowText(r.now()), windowWait.Format(time.RFC3339)), nil)
			binding = *binding.WithMode(config.GitOpsModePlanOnly)
		}
	}
	// The phase a heal keeps: never the Applying a stopped run left.
	phase := st.restingPhase()
	started = true
	took := asked
	r.saveStatus(ctx, &binding, log, func(st *BindingStatus) {
		asked = took
		if trigger == TriggerManual && !st.asked() {
			// A process that stops or dies during the run leaves it due.
			st.ask()
			asked = st.RunAsked
		}
		st.SyncDue = st.SyncDue || plain
		st.Phase = PhaseApplying
		if c := getEventCommit(event); c != "" {
			st.LastSeenCommit = c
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

	opts := r.fetchOptions(&binding)
	applyEvent(opts, event)
	if binding.IsSource() && event != nil {
		// The version the poll or a heal saw: the run applies that one.
		opts.CommitSHA = event.CommitSHA
	}

	// Only gitops sync is a run by hand; every other trigger runs what was
	// pushed without a person, so a stack without a signature is sent to
	// plan it only to servers that evaluate it in a process of their own.
	unattended := trigger != TriggerManual
	named := false
	runner := Runner{Client: env.client, Tree: env.tree, Unattended: unattended, Sources: r.sourcesOf(), Report: func(e Event) {
		// What the run has learnt names the entries from here on.
		if e.Commit != "" {
			entry.CommitSHA = e.Commit
		}
		fetched = fetched || e.Phase != PhaseFetch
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
	r.saveStatus(ctx, &binding, log, func(st *BindingStatus) {
		res.spec = deployPrint(&registered) // as the polls and the next runs see the binding
		before := *st
		st.Succeeded(res, r.now())
		if ran, _ := chosenRef(&binding, event); ran != followedRef(&binding, st) && before.RejectedCommit != res.Commit {
			// A sync that ran late: the binding goes on with a newer push, and what was
			// rejected of that stays so.
			st.RejectedCommit, st.RejectedReason, st.RejectedSpec = before.RejectedCommit, before.RejectedReason, before.RejectedSpec
		}
		st.take(asked)
		st.endRequest(req)
		if !windowWait.IsZero() {
			st.WindowWait = windowWait
			st.SyncDue = before.SyncDue // it applies outside the change window too
		}
	})
	if !windowWait.IsZero() {
		r.armWindow(binding.Name, windowWait)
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

	opts := r.overGitPath(PinnedOptions(b, commit))
	runner := Runner{Client: env.client, Tree: env.tree, Unattended: true, Sources: r.sourcesOf(), Report: func(e Event) { log(e.Phase, e.Details, nil) }}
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
	var head, ref string
	err := env.err
	opts := r.fetchOptions(&env.binding)
	if err == nil && filtersChoose(&env.binding) {
		st, serr := r.updateStatus(ctx, &b, nil)
		if serr != nil {
			// Only the status knows the tag or branch to look at: the head of
			// the branch of the plan may be a commit that nobody released.
			metrics, _ := r.observers()
			metrics.polled(b.Name, "error")
			r.logger.Log(LogEntry{BindingName: b.Name, Provider: b.EffectiveProvider(), Trigger: triggerPoll, Phase: "WARN", Details: "The binding status was not read: the poll does not look", Error: serr.Error()})
			return
		}
		f := followsOf(&env.binding, st)
		if ref = f.ref; f.waits != "" {
			err = errWaits(f.waits)
		}
		pointAt(opts, ref)
	}
	switch {
	case err != nil:
	case b.IsSource():
		head, err = sourceHead(ctx, env.client, &env.binding, "")
	default:
		head, err = r.head(ctx, opts)
	}

	if unregistered(ctx) {
		return
	}

	var (
		run, asked bool
		due        *WebhookEvent
		gated      *BindingStatus
	)
	_, serr := r.updateStatus(ctx, &b, func(st *BindingStatus) {
		run, due, gated = false, nil, nil
		if len(st.AwaitingApproval) > 0 {
			cp := *st
			gated = &cp
		}
		st.LastPoll = r.now()
		asked = st.requestDue(r.now())
		if err != nil {
			st.LastPollError = safeError(err)
			return
		}
		st.LastPollError = ""
		if ref != followedRef(&env.binding, st) {
			// A push chose another tag or branch while the poll looked, and
			// runs it.
			return
		}
		if st.SyncDue && st.mayRetry(r.now()) {
			due = headEvent(&b, opts, head)
		}
		now := st.countsFor(&b)
		run = now.NeedsRun(head, b.MaxFailures(), r.now())
		if !run && st.Phase == PhaseApplying && !r.active(name) {
			// No run of this process is behind the Applying: a run or heal
			// was stopped (a shutdown, a lost lease) and wrote nothing
			// more. It runs again, the good commit too, as it may.
			run, _ = now.ShouldRun(head, b.MaxFailures(), r.now())
		}
		// Watched also while paused or Degraded.
		st.LastSeenCommit = head
	})
	// The poll looks at the deployments that wait for approval too: the
	// binding is InSync when they succeed.
	if gated != nil && env.err == nil && !r.active(name) {
		r.checkApproval(ctx, env, gated, triggerApproval)
	}
	if asked && serr == nil && !r.active(name) {
		// The process that took the request is gone, or a run of something else came
		// first. What the poll saw is not what the request asks for.
		r.ScheduleTrigger(name, TriggerManual, &WebhookEvent{ofRequest: true})
		run = false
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
	switch {
	case due != nil && !r.active(name):
		r.ScheduleTrigger(name, TriggerManual, due)
		return
	case !run:
		return
	}

	r.ScheduleTrigger(name, triggerPoll, headEvent(&b, opts, head))
}

// headEvent is the event of a run at the head that a poll read with the options.
func headEvent(b *config.GitOpsBinding, opts *FetchOptions, head string) *WebhookEvent {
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
	return event
}

// stackKey names the stack directory of a binding and where it goes.
func stackKey(b *config.GitOpsBinding) string {
	if b.IsSource() {
		return strings.Join([]string{b.Region, b.Namespace, "source", b.RegistryName(), b.Source}, "/")
	}
	repo := b.EffectiveRepo()
	host, _ := repoHostPath(repo.URL)
	subpath, _ := cleanSubpath(repo.Subpath)
	return strings.Join([]string{b.Region, b.Namespace, host, repoPath(repo.URL), subpath}, "\x00")
}

// planHead is the event of a run at the head of what the plan of a binding names.
func (r *Reconciler) planHead(ctx context.Context, env *runEnv, b *config.GitOpsBinding) (*WebhookEvent, error) {
	var head string
	var err error
	opts := r.fetchOptions(b)
	if b.IsSource() {
		head, err = sourceHead(ctx, env.client, b, "")
	} else {
		head, err = r.head(ctx, opts)
	}
	if err != nil {
		return nil, err
	}
	return headEvent(b, opts, head), nil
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
		return "a deployment of the commit " + shortCommit(st.RejectedCommit) + " was " + st.RejectedText() + "; the binding waits for " + UntilSync
	case st.FailedApprovalCommit != "" && st.FailedApprovalCommit == st.LastFailedCommit:
		// The deployed revision of the release is the version that failed,
		// which never became stable: a heal would submit it for approval
		// again.
		return "a deployment of the commit " + shortCommit(st.FailedApprovalCommit) + " failed after the approval; the binding waits for " + UntilResume
	case st.Frozen != "":
		return "the commit is frozen (" + st.Frozen + ")"
	case !b.ChangeWindow().Open(now):
		return "outside the change window " + b.WindowText(now)
	}
	return ""
}

// windowRetry is the time until a run at the opening of a change window is tried
// again, when it was not known what to run. A binding may have no polls.
const windowRetry = time.Minute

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
