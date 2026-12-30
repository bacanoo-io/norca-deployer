// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// RunSetup is what a run uses when a binding's secrets are read per run.
type RunSetup struct {
	Binding config.GitOpsBinding // secrets resolved (auth, webhook key, verify keys, values)
	Client  APIClient            // the client of the binding's stacks; nil: the reconciler's
	Tree    TreeApplier          // nil: the reconciler's
	// Notifications are the targets of this binding's events, URLs resolved
	// (the operator's url_secret, checked against allowed_urls); nil: the
	// reconciler's Notifier targets. The run's events go to these only.
	Notifications []config.GitOpsNotification
}

// StackClients is a tree applier whose stacks go each with a token of its
// own (tree.BindingApplier with TokenRequired, norca-gitops). What a run does
// outside the tree applier for a stack (the rollback of a heal, the cancel of
// its operations, the reads that settle the image updates) goes with the
// client it gives for that stack, never with the client of the run.
type StackClients interface {
	// StackTokens reports whether the stacks go with tokens of their own;
	// false: every stack goes with the client of the run, and the methods
	// below are not asked.
	StackTokens() bool
	// StackClient is the client of the stack of b, made from base; an error
	// ("no token for stack <s>") when no token is the stack's: the stack is
	// then left alone.
	StackClient(b *config.GitOpsBinding, base APIClient, stack string) (APIClient, error)
	// BindingClient is the client of what is the binding's and no stack's
	// (the marker of its image updates); an error when the binding has no
	// token of its own.
	BindingClient(b *config.GitOpsBinding, base APIClient) (APIClient, error)
}

// ownTokens is the tree applier of the run's binding b when its stacks go
// with tokens of their own (StackClients); nil when they go with the run's
// client.
func (env *runEnv) ownTokens(b *config.GitOpsBinding) StackClients {
	if sc, ok := env.tree.(StackClients); ok && b.IsTree() && sc.StackTokens() {
		return sc
	}

	return nil
}

// stackClient is the client of a stack of the run's binding b: the one its
// tree applier gives (StackClients), else the run's.
func (env *runEnv) stackClient(b *config.GitOpsBinding, stack string) (APIClient, error) {
	if sc := env.ownTokens(b); sc != nil {
		return sc.StackClient(b, env.client, stack)
	}

	return env.client, nil
}

// bindingClient is the client of what is the run's binding's and no stack's:
// the one its tree applier gives (StackClients), else the run's.
func (env *runEnv) bindingClient(b *config.GitOpsBinding) (APIClient, error) {
	if sc := env.ownTokens(b); sc != nil {
		return sc.BindingClient(b, env.client)
	}

	return env.client, nil
}

// stackClients is the choice of the client of each stack of b
// (runEnv.stackClient); nil when every stack goes with the run's client.
func (env *runEnv) stackClients(b *config.GitOpsBinding) func(stack string) (APIClient, error) {
	if env.ownTokens(b) == nil {
		return nil
	}

	return func(stack string) (APIClient, error) { return env.stackClient(b, stack) }
}

// RunPreparer reads the secrets of a binding for one run. The daemon and the
// workbook watcher set none: their bindings are resolved at load.
type RunPreparer func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error)

var errNoSetup = errors.New("the preparer returned no setup")

// SetPreparer sets the preparer of the runs, polls and heals. Call it before
// the first run.
func (r *Reconciler) SetPreparer(p RunPreparer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.preparer = p
}

// runEnv is what one run of a binding works with: the binding as the run
// sees it, the client of its stacks, its tree applier and the notifier of its
// events. err is the error of the preparer; the run fails with it.
type runEnv struct {
	binding  config.GitOpsBinding
	client   APIClient
	tree     TreeApplier
	notifier *Notifier
	err      error
}

// prepare builds the environment of a run of b: the reconciler's own, or what
// the preparer returns, with the reconciler's for what it leaves nil.
func (r *Reconciler) prepare(ctx context.Context, b config.GitOpsBinding) *runEnv {
	r.mu.Lock()
	preparer, client, tree, notifier, metrics := r.preparer, r.client, r.tree, r.notifier, r.metrics
	r.mu.Unlock()

	env := &runEnv{binding: b, client: client, tree: tree, notifier: notifier}
	if preparer == nil {
		return env
	}

	setup, err := preparer(ctx, b)
	switch {
	case err != nil:
		env.err = err
		return env
	case setup == nil:
		env.err = errNoSetup
		return env
	}

	env.binding = setup.Binding
	if setup.Client != nil {
		env.client = setup.Client
	}
	if setup.Tree != nil {
		env.tree = setup.Tree
	}
	if setup.Notifications != nil {
		// A notifier of its own: the shared one keeps its targets, and the runs
		// of other bindings go on at the same time.
		env.notifier = notifier.forTargets(slices.Clone(setup.Notifications), r.logger, metrics)
	}
	return env
}

// errUnregistered is the cause of the cancellation of the work of a binding
// that is unregistered: such work writes no status and sends no
// notification, the binding is gone.
var errUnregistered = errors.New("the binding is unregistered")

// ErrNotLeader is wrapped by the error of the fence of an instance that no
// longer leads (norca-gitops: its preparer, its clients and its status
// store refuse with it after a failover). A run or heal refused with it is
// no failure of the binding: it writes no status and sends no notification,
// and the new leader runs the binding.
var ErrNotLeader = errors.New("the instance no longer leads")

// errClosed is the cause of the cancellation of the work under way when the
// reconciler closes (the daemon or the watcher stops, a term of norca-gitops
// ends): that work writes no status and sends no notification either.
var errClosed = errors.New("the reconciler is closed")

// stopped reports whether a run or heal that ended with err was stopped
// rather than failed: refused by the fence of an instance that no longer
// leads, or cancelled because the reconciler closed.
func stopped(ctx context.Context, err error) bool {
	return errors.Is(err, ErrNotLeader) || errors.Is(context.Cause(ctx), errClosed)
}

// errReplaced is the cause of the cancellation of loops that other loops
// of the same binding replace: they too write and say nothing more.
var errReplaced = errors.New("the loops of the binding are replaced")

// unregistered reports whether ctx was cancelled by UnregisterBinding, or
// (for loops) by a registration that replaces them.
func unregistered(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, errUnregistered) || errors.Is(cause, errReplaced)
}

// loopSet is the poll and drift loops of a binding, with the intervals they
// run at.
type loopSet struct {
	cancel      context.CancelCauseFunc
	poll, drift time.Duration
	// wg counts the loops of this set and of the sets it replaced:
	// UnregisterBinding waits for all of them.
	wg *sync.WaitGroup
}

// startLoops starts the poll and drift loops of a binding at StartPolling,
// or after it (SetLoopsOnRegister) in place of those it had when their
// intervals changed; r.mu is held.
func (r *Reconciler) startLoops(name string, b *config.GitOpsBinding) {
	poll, drift := b.PollInterval(), b.DriftInterval()
	if r.noPoll {
		poll = 0
	}
	old, had := r.loops[name]
	if had && old.poll == poll && old.drift == drift {
		return
	}
	wg := &sync.WaitGroup{}
	if had {
		old.cancel(errReplaced)
		wg = old.wg
	}

	// The set stays when it has no loop: it keeps the wait of the sets it
	// replaced.
	ctx, cancel := context.WithCancelCause(r.ctx)
	ls := &loopSet{cancel: cancel, poll: poll, drift: drift, wg: wg}
	r.loops[name] = ls
	if poll > 0 {
		ls.wg.Add(1)
		r.wg.Go(func() {
			defer ls.wg.Done()
			r.pollLoop(ctx, name, poll)
		})
	}
	// The drift of a plan-only binding is reported too.
	if drift > 0 {
		ls.wg.Add(1)
		r.wg.Go(func() {
			defer ls.wg.Done()
			r.driftLoop(ctx, name, drift)
		})
	}
}

// UnregisterBinding removes a binding: its pending event, change window
// timer, poll and drift loops stop, and a running run is cancelled. A name
// that is not registered is ignored. The status the binding left stays in its
// store. The work that is cancelled writes no status and sends no
// notification. The channel it returns is closed when the run and the loops
// of the binding have ended: a caller that removes what the binding holds
// (its finalizer) or registers the name again waits for it.
func (r *Reconciler) UnregisterBinding(name string) <-chan struct{} {
	r.mu.Lock()
	delete(r.bindings, name)
	delete(r.chosen, name)
	delete(r.owed, name)
	var run <-chan struct{}
	if d, ok := r.debouncers[name]; ok {
		if d.timer != nil {
			d.timer.Stop()
		}
		d.waiting, d.pending, d.next = false, nil, nil
		if d.cancel != nil {
			d.cancel(errUnregistered)
		}
		run = d.done
		delete(r.debouncers, name)
	}
	if t, ok := r.windowTimers[name]; ok {
		t.Stop()
		delete(r.windowTimers, name)
	}
	loops, hadLoops := r.loops[name]
	if hadLoops {
		loops.cancel(errUnregistered)
		delete(r.loops, name)
	}
	rec, records := r.recorders[name]
	if records {
		rec.cancel(errUnregistered)
		delete(r.recorders, name)
	}
	r.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		if records {
			rec.wg.Wait()
		}
		if hadLoops {
			loops.wg.Wait()
		}
		if run != nil {
			<-run
		}
	}()
	return done
}

// PollAll looks at the head of every registered binding once (PollOnce), one
// after the other; the runs it finds are scheduled.
func (r *Reconciler) PollAll(ctx context.Context) {
	r.mu.Lock()
	names := make([]string, 0, len(r.bindings))
	for name := range r.bindings {
		names = append(names, name)
	}
	r.mu.Unlock()

	slices.Sort(names)
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		r.PollOnce(ctx, name)
	}
}
