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

	"github.com/bacanoo-io/norca/norca/controller"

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

const (
	// notLeaderWait is when a Binding is reconciled again by an instance
	// that does not lead (it reconciles nothing).
	notLeaderWait = time.Minute
	// loopWait is when a Binding is reconciled again whose term has no
	// gitops loop yet: the loop starts at the same time as the reconciles.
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
	// only reads (drift checks, image updates), it never applies.
	AgentAddr, AgentToken string
	// Region is the region of the operator; Namespace the namespace of the
	// Bindings it serves ("*": every one); WorkbookNamespace the only one
	// whose Bindings may be workbook bindings.
	Region, Namespace, WorkbookNamespace string
	Workers                              int
	Resync                               time.Duration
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
	debounce          time.Duration

	// client is the operator's own identity: the gitops loop reads with it,
	// every run applies with the client its preparer makes.
	client   gitops.APIClient
	preparer *Preparer
	status   *ObjectStatusStore
	ring     *gitops.RingLogger
	metrics  *gitops.Metrics
	notifier *gitops.Notifier

	mu sync.Mutex
	// rec is the gitops loop of the term; nil while there is none.
	rec *gitops.Reconciler
	// specs are the registered bindings of rec, by their name.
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
	base, hc, err := gitops.AgentEndpoint(cfg.AgentAddr)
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
		debounce:          cfg.Debounce,
		client:            &gitops.HTTPClient{BaseURL: base, Token: cfg.AgentToken, HTTP: hc},
		ring:              ring,
		metrics:           metrics,
		// The notifier of the runs: each run's notifications go to the
		// targets its preparer read, and a term waits for them.
		notifier: gitops.NewNotifier(nil, ring, metrics),
		specs:    map[string]registration{},
	}
	c.preparer = &Preparer{Secrets: cfg.Secrets, AgentAddr: cfg.AgentAddr, HTTP: hc, Specs: c.spec, Self: cfg.Self, Deployer: cfg.Version}

	c.ctrl, err = controller.New(cfg.Backend, c, controller.Options{
		Name:           controllerName,
		Kind:           Kind,
		Storage:        controller.StorageNative,
		Namespace:      cfg.Namespace,
		Workers:        cfg.Workers,
		ResyncPeriod:   cfg.Resync,
		Sources:        []controller.Source{&loopSource{c: c}},
		LeaderElection: cfg.LeaderElection,
		Metrics:        cfg.Metrics,
		Logger:         logger,
	})
	if err != nil {
		return nil, err
	}

	c.status = &ObjectStatusStore{Objects: c.ctrl.Objects(), Keys: c.key, Fence: c.ctrl.Leading}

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
		if err := c.ctrl.Leading(ctx); err != nil {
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
// empty one, checks it, and maps it onto the binding of the reconciler.
func (c *bindingController) binding(obj *controller.Object) (*BindingSpec, config.GitOpsBinding, error) {
	var spec BindingSpec
	if err := obj.DecodeSpec(&spec); err != nil {
		return nil, config.GitOpsBinding{}, err
	}

	// The tree of a workbook binding is built for its region: the local one.
	if spec.Region == "" {
		spec.Region = c.region
	}

	if err := spec.Validate(obj.Key.Namespace, obj.Key.Name, c.region, c.workbookNamespace); err != nil {
		return nil, config.GitOpsBinding{}, err
	}

	b, err := spec.GitOpsBinding(obj.Key.Namespace, obj.Key.Name)
	if err != nil {
		return nil, config.GitOpsBinding{}, err
	}

	return &spec, b, nil
}

// keep acts on the requests of the spec of a registered binding and records
// what it served: a new resume request clears the failures, the pause is set
// as the spec says, and a changed spec or a new sync request runs the
// binding.
func (c *bindingController) keep(ctx context.Context, rec *gitops.Reconciler, obj *controller.Object, spec *BindingSpec, name string) error {
	var cur Status
	if obj.DecodeStatus(&cur) != nil {
		// Every request counts as new.
		cur = Status{}
	}

	if spec.ResumeRequest != "" && spec.ResumeRequest != cur.ResumeRequestServed {
		if _, err := rec.SetPaused(ctx, name, false, ""); err != nil {
			return err
		}
	}

	st, err := rec.Status(ctx, name)
	if err != nil {
		return err
	}

	if st.Paused != spec.Paused || (spec.Paused && st.PauseReason != spec.PauseReason) {
		if _, err := rec.SetPaused(ctx, name, spec.Paused, spec.PauseReason); err != nil {
			return err
		}
	}

	hash := specHash(spec)
	if hash != cur.SpecHash || (spec.SyncRequest != "" && spec.SyncRequest != cur.SyncRequestServed) {
		rec.ScheduleTrigger(name, gitops.TriggerManual, nil)
	}

	return c.status.Update(ctx, obj.Key, func(s *Status) {
		s.Observe(obj)
		s.Binding = name
		s.SpecHash, s.SyncRequestServed, s.ResumeRequestServed = hash, spec.SyncRequest, spec.ResumeRequest

		// The error of the invalid spec before this one is gone; the run
		// of this spec says how it goes.
		if s.invalidSpec() {
			s.Phase, s.LastError = "", ""
		}

		s.setConditions(time.Now())
	})
}

// invalid unregisters the binding of a Binding whose spec is invalid and
// makes the Binding Degraded with the error, which an event reports once.
func (c *bindingController) invalid(ctx context.Context, rec *gitops.Reconciler, obj *controller.Object, cause error) error {
	name := BindingName(obj.Key.Namespace, obj.Key.Name)
	if err := c.unregister(ctx, rec, name); err != nil {
		return err
	}

	if err := c.ctrl.Leading(ctx); err != nil {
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
	if err := c.ctrl.Leading(ctx); err != nil {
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
	if err := c.ctrl.Leading(ctx); err != nil {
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
// reconciler with the valid Bindings of the cache, their polls and drift
// checks, and a poll of every binding at once, as the instance that led
// before may have stopped polling a while ago. The runs under way when the
// term ends are cancelled and waited for.
func (c *bindingController) runLoop(ctx context.Context, objects []*controller.Object) {
	rec := gitops.NewReconciler(c.ring, c.client, c.debounce)
	rec.SetStore(c.status)
	rec.SetPreparer(c.prepare)
	rec.SetMetrics(c.metrics)
	rec.SetNotifier(c.notifier)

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

		c.specs[b.Name] = registration{key: obj.Key, spec: spec}
		rec.RegisterBinding(b)
	}

	rec.StartPolling()
	c.rec = rec
	n := len(c.specs)
	c.mu.Unlock()

	c.logger.Info("the gitops loop runs", "bindings", n)
	defer c.stopLoop(rec)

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

// specHash is the hash of the spec without paused, pause_reason and the
// requests, which the operator acts on by themselves.
func specHash(s *BindingSpec) string {
	settings := *s
	settings.Paused, settings.PauseReason, settings.SyncRequest, settings.ResumeRequest = false, "", "", ""

	data, err := json.Marshal(&settings)
	if err != nil {
		// A spec decoded from JSON encodes again; an empty hash runs it.
		return ""
	}

	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:16])
}
