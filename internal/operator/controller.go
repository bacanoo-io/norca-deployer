// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"

	"github.com/bacanoo-io/norca-deployer/internal/fedverify"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// controllerName is the name of the controller: its logs, its metrics and
// its lease, the Variable controller-lease/norca-gitops.
const controllerName = "norca-gitops"

// Finalizer keeps a deleted Binding until its binding is unregistered and its
// run, polls and drift checks have ended.
const Finalizer = "gitops.norca.io/binding"

// loopSourceName is the name of the source that runs the gitops loop.
const loopSourceName = "gitops-loop"

// reasonInvalidSpec is the reason of the event and the conditions of a
// Binding whose spec is invalid.
const reasonInvalidSpec = "InvalidSpec"

// errReadOnly refuses a request of the operator's own identity that is not
// a read: no change is ever made with it (design 5.2).
var errReadOnly = errors.New("the operator's own identity only reads")

const (
	// notLeaderWait is when a Binding is reconciled again by an instance
	// that does not lead (it reconciles nothing).
	notLeaderWait = time.Minute
	// loopWait is when a Binding is reconciled again whose term has no
	// gitops loop yet: the loop starts at the same time as the reconciles,
	// and they wait until it set the pauses of the Bindings it found.
	loopWait = 250 * time.Millisecond
	// notifyWait bounds the wait for the notifications under way when a
	// term ends.
	notifyWait = 10 * time.Second
)

// controllerConfig is what the controller of the Bindings is made of: Run
// fills it from the flags and the environment, the tests with fakes.
type controllerConfig struct {
	Backend controller.Backend
	// Secrets reads the secrets the Bindings name.
	Secrets SecretReader
	// AgentAddr is the API of the local agent (gitops.AgentEndpoint), where
	// the tokens of the runs go. AgentToken is the operator's own token: it
	// only reads (the drift checks); its client refuses anything else.
	AgentAddr, AgentToken string
	// AgentTLS are the TLS settings of the SDK for an https AgentAddr.
	AgentTLS *api.TLSConfig
	// Region is the region of the operator; Namespace the namespace of the
	// Bindings it serves ("*": every one); WorkbookNamespace the only one
	// whose Bindings may be workbook bindings.
	Region, Namespace, WorkbookNamespace string
	// AllowFileURLs lets a Binding's repository be a file:// URL or a
	// local path: a repository on the operator's host (-allow-file-urls).
	AllowFileURLs bool
	Workers       int
	Resync        time.Duration
	// LeaderElection, when set, runs the reconciles and the gitops loop on
	// the leader only.
	LeaderElection *controller.LeaderElectionConfig
	// Self is the operator's own job, which no workbook binding applies.
	Self tree.SelfJob
	// Version is the version of the program (the version preflight of a
	// workbook).
	Version string
	// Debounce coalesces the triggers of a binding (gitops.DefaultDebounce
	// when 0).
	Debounce time.Duration
	Logger   *slog.Logger
	Metrics  controller.Metrics
	// Leading, when set, is the fence of the side effects in place of the
	// controller's Leading (tests take the lease away with it).
	Leading func(ctx context.Context) error
	// BeforePauses, when set, is called by a term after it registered the
	// Bindings it found and before it sets their pauses (tests change a
	// Binding there).
	BeforePauses func(ctx context.Context)
}

// bindingController is the controller of the Binding objects
// (controller.Reconciler, design 5.3): it registers each valid Binding as a
// binding of a gitops.Reconciler, the gitops loop, which runs, polls and
// heals them as the daemon does, and keeps the spec's requests (pause,
// sync, resume). The loop runs only while the instance leads: it is the
// source gitops-loop, which the controller SDK runs for each term of
// leadership.
type bindingController struct {
	ctrl              *controller.Controller
	logger            *slog.Logger
	region            string
	workbookNamespace string
	allowFileURLs     bool
	debounce          time.Duration
	// leading is the fence of every side effect: the controller's Leading.
	leading func(ctx context.Context) error
	// beforePauses is controllerConfig.BeforePauses.
	beforePauses func(ctx context.Context)

	// client is the operator's own identity: the gitops loop reads with it,
	// every run applies with the client its preparer makes.
	client   gitops.APIClient
	preparer *Preparer
	status   *ObjectStatusStore
	ring     *gitops.RingLogger
	metrics  *gitops.Metrics
	notifier *gitops.Notifier
	// sdkMetrics are the series of the controller SDK, served at /metrics
	// next to the gitops ones.
	sdkMetrics controller.Metrics
	// web is what the webhook handler keeps between requests.
	web webhookState

	mu sync.Mutex
	// rec is the gitops loop of the term; nil while there is none, and while
	// a term starts until the pauses of the Bindings it found are set.
	rec *gitops.Reconciler
	// specs are the registered bindings of the term's loop, by their name;
	// a starting term fills them before it publishes rec.
	specs map[string]registration
}

// registration is a registered binding: its object and the spec it was
// registered with, which its runs read their secrets by.
type registration struct {
	key  controller.ObjectKey
	spec *BindingSpec
}

var _ controller.Reconciler = (*bindingController)(nil)

// newBindingController returns the controller of the Bindings; its
// controller's Run runs it.
func newBindingController(cfg controllerConfig) (*bindingController, error) {
	base, hc, err := agentEndpoint(cfg.AgentAddr, cfg.AgentTLS)
	if err != nil {
		return nil, err
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	ring := gitops.NewRingLogger(500)
	metrics := gitops.NewMetrics()

	c := &bindingController{
		logger:            logger,
		region:            cfg.Region,
		workbookNamespace: cfg.WorkbookNamespace,
		allowFileURLs:     cfg.AllowFileURLs,
		debounce:          cfg.Debounce,
		// The operator's own identity reads (drift checks); anything else is
		// refused before it is sent.
		client: &gitops.HTTPClient{BaseURL: base, Token: cfg.AgentToken, HTTP: hc,
			Fence: func(context.Context) error { return errReadOnly }},
		ring:       ring,
		metrics:    metrics,
		sdkMetrics: cfg.Metrics,
		// The notifier of the runs: each run's notifications go to the
		// targets its preparer read, and a term waits for them.
		notifier:     gitops.NewNotifier(nil, ring, metrics),
		specs:        map[string]registration{},
		beforePauses: cfg.BeforePauses,
	}
	// Every change a run sends (plans, applies, heals, the image-update
	// markers, with the scoped clients of a workbook too) is fenced by the
	// leadership right before it goes.
	c.preparer = &Preparer{Secrets: cfg.Secrets, AgentAddr: cfg.AgentAddr, HTTP: hc, Specs: c.spec, Self: cfg.Self, Deployer: cfg.Version,
		Fence: func(ctx context.Context) error { return c.leading(ctx) }}

	sources := []controller.Source{&loopSource{c: c}}
	// The Binding federation lives in norca-system: an operator that serves
	// it watches the events of the pointer.
	if cfg.Namespace == "*" || cfg.Namespace == config.SystemNamespace {
		sources = append(sources, federationEvents(c))
	}

	c.ctrl, err = controller.New(cfg.Backend, c, controller.Options{
		Name:           controllerName,
		Kind:           Kind,
		Storage:        controller.StorageNative,
		Namespace:      cfg.Namespace,
		Workers:        cfg.Workers,
		ResyncPeriod:   cfg.Resync,
		Sources:        sources,
		LeaderElection: cfg.LeaderElection,
		Metrics:        cfg.Metrics,
		Logger:         logger,
	})
	if err != nil {
		return nil, err
	}

	lead := c.ctrl.Leading
	if cfg.Leading != nil {
		lead = cfg.Leading
	}

	// A refusal of the fence is marked gitops.ErrNotLeader: the run it
	// stops is no failure of the binding (no status, no notification).
	c.leading = func(ctx context.Context) error {
		if err := lead(ctx); err != nil {
			return notLeading{err}
		}

		return nil
	}

	if c.status, err = newObjectStatusStore(cfg.Backend, c.key, c.leading); err != nil {
		return nil, err
	}

	return c, nil
}

// Reconcile brings the binding of a Binding in line with its spec: a deleted
// Binding is unregistered (its finalizer removed when its work ended), an
// invalid one unregistered and Degraded, a valid one registered, its pause
// set as the spec says, and run when its spec changed or a new sync is
// asked for. An instance that does not lead does nothing.
func (c *bindingController) Reconcile(ctx context.Context, key controller.ObjectKey) (time.Duration, error) {
	if !c.ctrl.IsLeader() {
		return notLeaderWait, nil
	}

	rec := c.loop()
	if rec == nil {
		return loopWait, nil
	}

	name := BindingName(key.Namespace, key.Name)

	// The object as the servers have it: the cache can be behind the
	// status the last run wrote.
	obj, err := c.ctrl.Objects().Get(ctx, key)
	switch {
	case errors.Is(err, controller.ErrNotFound):
		c.ctrl.Recorder().Forget(key)
		return 0, c.unregister(ctx, rec, name)
	case err != nil:
		return 0, err
	case obj.Deleting():
		return 0, c.finishDeletion(ctx, rec, obj)
	}

	if !obj.HasFinalizer(Finalizer) {
		if err := c.leading(ctx); err != nil {
			return 0, err
		}

		next, err := c.ctrl.Objects().AddFinalizer(ctx, obj, Finalizer)
		switch {
		case errors.Is(err, controller.ErrConflict), errors.Is(err, controller.ErrNotFound):
			// Deleted meanwhile: the next reconcile sees it.
			return loopWait, nil
		case err != nil:
			return 0, err
		}

		obj = next
	}

	spec, b, err := c.binding(obj)
	if err != nil {
		return 0, c.invalid(ctx, rec, obj, err)
	}

	if !c.register(rec, obj.Key, spec, b) {
		// The term ended meanwhile.
		return loopWait, nil
	}

	return 0, c.keep(ctx, rec, obj, spec, b.Name)
}

// binding reads the spec of a Binding, the operator's region in place of an
// empty one (a federation Binding keeps none), checks it (a repository on the
// operator's host only with -allow-file-urls), and maps it onto the binding
// of the reconciler.
func (c *bindingController) binding(obj *controller.Object) (*BindingSpec, config.GitOpsBinding, error) {
	var spec BindingSpec
	if err := obj.DecodeSpec(&spec); err != nil {
		return nil, config.GitOpsBinding{}, err
	}

	// The tree of a workbook binding is built for its region: the local one.
	// A federation Binding names no region: the package applies in the
	// region of the servers, and checkFederation refuses a region.
	if spec.Region == "" && spec.Federation == nil {
		spec.Region = c.region
	}

	if err := spec.Validate(obj.Key.Namespace, obj.Key.Name, c.region, c.workbookNamespace); err != nil {
		return nil, config.GitOpsBinding{}, err
	}

	if spec.Repository != nil && spec.Repository.Local() && !c.allowFileURLs {
		return nil, config.GitOpsBinding{}, errLocalRepository
	}

	b, err := spec.GitOpsBinding(obj.Key.Namespace, obj.Key.Name)
	if err != nil {
		return nil, config.GitOpsBinding{}, err
	}

	return &spec, b, nil
}

// keep acts on the requests of the spec of a registered binding: a new resume
// request clears the failures, the pause is set as the spec says, and a
// changed spec, a sync request or a prune-guarded request that no run has
// ended runs the binding. It records the resume request and the spec it
// acted on; the sync and prune-guarded requests are recorded by the
// reconciler, pending when it takes them and served when a run ended them.
func (c *bindingController) keep(ctx context.Context, rec *gitops.Reconciler, obj *controller.Object, spec *BindingSpec, name string) error {
	var cur Status
	if obj.DecodeStatus(&cur) != nil {
		// Every request counts as new.
		cur = Status{}
	}
	// Whether the spec before this one was invalid is read before the
	// pause is set: setting it writes the status, and its Degraded no
	// longer names InvalidSpec.
	wasInvalid := cur.invalidSpec()

	if spec.ResumeRequest != "" && spec.ResumeRequest != cur.ResumeRequestServed {
		if _, err := rec.SetPaused(ctx, name, false, ""); err != nil {
			return err
		}
	}

	if err := c.setPause(ctx, rec, name, spec); err != nil {
		return err
	}

	// A paused binding does not run: the sync it is asked for is served
	// as skipped, but a changed spec is served only by a run, so while
	// paused its hash is not recorded, and the unpause runs it.
	hash := specHash(spec)
	changed := hash != cur.SpecHash
	if spec.Paused {
		hash, changed = cur.SpecHash, false
	}

	// A sync or prune-guarded request is a person's: it applies the package
	// of a federation binding, which a run of a changed spec only plans
	// before the first apply. Validate took prune_guarded_request only of
	// a federation Binding. The reconciler keeps a request in the status of
	// the binding until a run ended it, so a run that fails and is retried,
	// a new leader and a restarted operator still serve it; it starts no
	// second run for a request that already has one. A request it cannot
	// record fails the reconcile, which is made again.
	var req gitops.RunRequest
	if spec.SyncRequest != cur.SyncRequestServed {
		req.Sync = spec.SyncRequest
	}

	if spec.PruneGuardedRequest != cur.PruneGuardedRequestServed {
		req.PruneGuarded = spec.PruneGuardedRequest
	}

	scheduled := false
	if req.Sync != "" || req.PruneGuarded != "" {
		var err error
		if scheduled, err = rec.ScheduleRequest(ctx, name, req); err != nil {
			return err
		}
	}

	if !scheduled && changed {
		rec.ScheduleTrigger(name, gitops.TriggerManual, nil)
	}

	return c.status.Update(ctx, obj.Key, func(s *Status) {
		s.Observe(obj)
		s.Binding = name
		s.SpecHash, s.ResumeRequestServed = hash, spec.ResumeRequest

		// The error of the invalid spec before this one is gone; the run
		// of this spec says how it goes.
		if s.invalidSpec() || (wasInvalid && s.Phase == gitops.PhaseDegraded && s.LastError == cur.LastError) {
			s.Phase, s.LastError = "", ""
		}

		s.setConditions(time.Now())
	})
}

// setPause sets the pause of a registered binding as its spec says: paused
// with the spec's reason, or unpaused with its failures kept (only a
// resume_request clears them, design 6b point 2).
func (c *bindingController) setPause(ctx context.Context, rec *gitops.Reconciler, name string, spec *BindingSpec) error {
	st, err := rec.Status(ctx, name)
	if err != nil {
		return err
	}

	switch {
	case spec.Paused && (!st.Paused || st.PauseReason != spec.PauseReason):
		_, err = rec.SetPaused(ctx, name, true, spec.PauseReason)
	case !spec.Paused && st.Paused:
		_, err = rec.Unpause(ctx, name)
	}

	return err
}

// invalid unregisters the binding of a Binding whose spec is invalid and
// makes the Binding Degraded with the error, which an event reports once.
func (c *bindingController) invalid(ctx context.Context, rec *gitops.Reconciler, obj *controller.Object, cause error) error {
	name := BindingName(obj.Key.Namespace, obj.Key.Name)
	if err := c.unregister(ctx, rec, name); err != nil {
		return err
	}

	if err := c.leading(ctx); err != nil {
		return err
	}

	msg := cause.Error()

	var cur Status
	if obj.DecodeStatus(&cur) != nil || !cur.invalidSpec() || cur.LastError != msg {
		c.ctrl.Recorder().Event(ctx, obj.Key, controller.EventTypeWarning, reasonInvalidSpec, msg)
	}

	return c.status.Update(ctx, obj.Key, func(s *Status) {
		s.Observe(obj)
		s.Binding = name
		// The spec is not acted on: the next valid one runs.
		s.SpecHash = ""
		s.setInvalid(msg, time.Now())
	})
}

// finishDeletion unregisters the binding of a deleted Binding and, when its
// run and loops have ended, removes the finalizer.
func (c *bindingController) finishDeletion(ctx context.Context, rec *gitops.Reconciler, obj *controller.Object) error {
	if err := c.unregister(ctx, rec, BindingName(obj.Key.Namespace, obj.Key.Name)); err != nil {
		return err
	}

	if !obj.HasFinalizer(Finalizer) {
		return nil
	}

	// The wait for the run can be long: the instance may no longer lead.
	if err := c.leading(ctx); err != nil {
		return err
	}

	if _, err := c.ctrl.Objects().RemoveFinalizer(ctx, obj, Finalizer); err != nil {
		return fmt.Errorf("removing the finalizer of the Binding %s: %w", obj.Key, err)
	}

	c.logger.Info("the binding of a deleted Binding is unregistered", "binding", obj.Key.String())

	return nil
}

// unregister removes a binding from rec and waits until its run, polls and
// drift checks have ended; the work cancelled writes nothing.
func (c *bindingController) unregister(ctx context.Context, rec *gitops.Reconciler, name string) error {
	select {
	case <-rec.UnregisterBinding(name):
	case <-ctx.Done():
		return context.Cause(ctx)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.rec == rec {
		delete(c.specs, name)
	}

	return nil
}

// register registers the binding b of the Binding key in rec, with the spec
// its runs read their secrets by; false when the term of rec ended.
func (c *bindingController) register(rec *gitops.Reconciler, key controller.ObjectKey, spec *BindingSpec, b config.GitOpsBinding) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.rec != rec {
		return false
	}

	c.specs[b.Name] = registration{key: key, spec: spec}
	rec.RegisterBinding(b)

	return true
}

// loop returns the gitops loop of the term; nil while there is none.
func (c *bindingController) loop() *gitops.Reconciler {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.rec
}

// spec gives the spec and the object of a registered binding
// (Preparer.Specs).
func (c *bindingController) spec(name string) (*BindingSpec, controller.ObjectKey, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	r, ok := c.specs[name]

	return r.spec, r.key, ok
}

// key gives the object of a registered binding (ObjectStatusStore.Keys).
func (c *bindingController) key(name string) (controller.ObjectKey, bool) {
	_, key, ok := c.spec(name)
	return key, ok
}

// prepare is the preparer of the runs, polls and heals: an instance that no
// longer leads starts none of them.
func (c *bindingController) prepare(ctx context.Context, b config.GitOpsBinding) (*gitops.RunSetup, error) {
	if err := c.leading(ctx); err != nil {
		return nil, err
	}

	return c.preparer.Prepare(ctx, b)
}

// loopSource is the gitops loop as a source of the controller: the SDK runs
// it while the instance leads.
type loopSource struct{ c *bindingController }

func (s *loopSource) Name() string { return loopSourceName }

func (s *loopSource) Run(ctx context.Context, sc *controller.SourceContext) {
	s.c.runLoop(ctx, sc.Objects())
}

// runLoop runs the gitops loop of a term of leadership until ctx ends: a
// reconciler with the valid Bindings of the cache, each paused as its spec
// says, their polls and drift checks, and a poll of every binding at once,
// as the instance that led before may have stopped polling a while ago. The
// reconciles of the term wait until the pauses are set: a spec changed
// meanwhile is acted on after them, and the cached one never overrides it.
// The runs under way when the term ends are cancelled and waited for.
func (c *bindingController) runLoop(ctx context.Context, objects []*controller.Object) {
	rec := gitops.NewReconciler(c.ring, c.client, c.debounce)
	rec.SetStore(c.status)
	rec.SetPreparer(c.prepare)
	rec.SetMetrics(c.metrics)
	rec.SetNotifier(c.notifier)
	// The Binding federation applies the packages of the federation once
	// they are verified against its trusted keys.
	rec.SetFederationVerifier(fedverify.Verify)
	// A Binding created or changed during the term gets its loops, at its
	// intervals, when its reconcile registers it.
	rec.SetLoopsOnRegister(true)

	registered := map[string]*BindingSpec{}

	c.mu.Lock()

	for _, obj := range objects {
		// A Binding without the finalizer was never reconciled (or is
		// gone): its reconcile registers it, after the finalizer.
		if obj.Deleting() || !obj.HasFinalizer(Finalizer) {
			continue
		}

		// An invalid one is reported by its reconcile.
		spec, b, err := c.binding(obj)
		if err != nil {
			continue
		}

		// The status of the binding is written by its object: the specs are
		// there before the pauses are set.
		c.specs[b.Name] = registration{key: obj.Key, spec: spec}
		rec.RegisterBinding(b)
		registered[b.Name] = spec
	}

	c.mu.Unlock()

	defer c.stopLoop(rec)

	if c.beforePauses != nil {
		c.beforePauses(ctx)
	}

	// The pause of each spec is set before the first poll: a Binding paused
	// while no instance led does not run. rec is not published yet, so no
	// reconcile acts on it meanwhile (they wait, loopWait). One whose pause
	// can't be set leaves the term: its reconcile registers it again and
	// sets its pause before it runs. Nothing of it runs yet, no loop, no
	// run, so it leaves at once.
	for name, spec := range registered {
		if err := c.setPause(ctx, rec, name, spec); err != nil {
			if ctx.Err() != nil {
				// The term ended.
				return
			}

			c.logger.Warn("the pause of a binding was not set: it waits for its reconcile", "binding", name, "error", err)

			<-rec.UnregisterBinding(name)

			c.mu.Lock()
			delete(c.specs, name)
			c.mu.Unlock()
		}
	}

	// The reconciles of the term act on the specs as they are now.
	c.mu.Lock()
	c.rec = rec
	c.mu.Unlock()

	rec.StartPolling()
	c.logger.Info("the gitops loop runs", "bindings", len(registered))

	rec.PollAll(ctx)
	<-ctx.Done()
}

// stopLoop ends the gitops loop rec of a term.
func (c *bindingController) stopLoop(rec *gitops.Reconciler) {
	c.mu.Lock()
	c.rec = nil
	c.mu.Unlock()

	rec.Close()

	c.mu.Lock()
	clear(c.specs)
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), notifyWait)
	defer cancel()
	c.notifier.Wait(ctx)

	c.logger.Info("the gitops loop stopped")
}

// notLeading is a refusal of the fence, marked with gitops.ErrNotLeader; its
// text stays that of the fence, and the error it wraps (the SDK's
// controller.ErrNotLeader) is still found.
type notLeading struct{ error }

func (e notLeading) Unwrap() error { return e.error }

func (notLeading) Is(target error) bool { return target == gitops.ErrNotLeader }

// specHash is the hash of the spec without paused, pause_reason and the
// requests, which the operator acts on by themselves.
func specHash(s *BindingSpec) string {
	settings := *s
	settings.Paused, settings.PauseReason, settings.SyncRequest, settings.ResumeRequest = false, "", "", ""
	settings.PruneGuardedRequest = ""

	data, err := json.Marshal(&settings)
	if err != nil {
		// A spec decoded from JSON encodes again; an empty hash runs it.
		return ""
	}

	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:16])
}
