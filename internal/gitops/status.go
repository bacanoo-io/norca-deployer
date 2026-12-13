// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The phases of a binding (gitops-rigger-design.md 5.6).
const (
	PhaseInSync    = "InSync"
	PhaseOutOfSync = "OutOfSync"
	PhaseApplying  = "Applying"
	PhaseFailed    = "Failed"
	PhaseDegraded  = "Degraded"
	PhasePaused    = "Paused"
	// PhaseAwaitingApproval: the last apply ended at an approval gate; the
	// deployments of its releases wait for an operator. It is neither out of
	// sync nor a failure, and it is not retried: the binding is InSync when
	// they succeed, OutOfSync when one is rejected.
	PhaseAwaitingApproval = "AwaitingApproval"
)

// BindingStatus is what the controller knows of a binding between its runs:
// the last commit it saw, the last it applied, the last good one, and how
// its last runs failed. It is kept in the cluster, so a restarted daemon,
// or another machine, goes on from it; never on a local disk.
type BindingStatus struct {
	Binding string `json:"binding"`
	Phase   string `json:"phase"`

	LastSeenCommit    string `json:"lastSeenCommit,omitempty"`
	LastAppliedCommit string `json:"lastAppliedCommit,omitempty"`
	// LastAppliedDigest is the whole digest of the package a federation
	// binding applied last, as LastAppliedCommit names it; its revision keeps
	// only 12 hex digits of it. Empty for other bindings.
	LastAppliedDigest string `json:"lastAppliedDigest,omitempty"`
	// LastAppliedObject is the object of that package,
	// "<epoch>.<version>-<digest>": the pair it was published and signed as,
	// which a promotion does not change, and its digest. A federation run
	// compares the object of the pointer with it: a package published below
	// it is not applied by itself (Older).
	LastAppliedObject string `json:"lastAppliedObject,omitempty"`
	// LastAppliedLineage is the lineage of the config of the federation
	// that package was published in: the id the servers of the region
	// report of their config, which the statement of the package names. The
	// pairs start again in a config made fresh, so a federation run applies
	// no package of another lineage by itself (Older). It is the lineage of
	// a package a run applied or found applied (Result.AsApplied), never of
	// one a run only planned. Empty in a status written before it was kept:
	// such a status can't tell whether the config was made again since, so
	// a run applies no other package than the applied one by itself until
	// the sync of a person recorded a lineage (otherFederationLineage).
	LastAppliedLineage string `json:"lastAppliedLineage,omitempty"`
	// LastApplied is when a commit was last applied, or found applied by a
	// federation run that had nothing to do (Result.AsApplied).
	LastApplied time.Time `json:"lastApplied,omitzero"`
	// PreviousAppliedCommit is the commit applied before the last one:
	// where gitops rollback goes back to.
	PreviousAppliedCommit string `json:"previousAppliedCommit,omitempty"`
	// LastGoodCommit is the last commit whose run succeeded: applied, in
	// sync, or planned.
	LastGoodCommit string `json:"lastGoodCommit,omitempty"`
	// LastGoodRef is the tag or branch (refs/tags/<name>, refs/heads/<name>)
	// the good commit was fetched from, when the webhook filters of the
	// binding chose it: the poll follows it (followedRef).
	LastGoodRef      string    `json:"lastGoodRef,omitempty"`
	LastOperation    string    `json:"lastOperation,omitempty"`
	LastRun          time.Time `json:"lastRun,omitzero"`
	LastPoll         time.Time `json:"lastPoll,omitzero"`
	LastPollError    string    `json:"lastPollError,omitempty"`
	LastFailedCommit string    `json:"lastFailedCommit,omitempty"`
	LastError        string    `json:"lastError,omitempty"`
	// Retryable says that the last failure was transient: the same commit
	// is tried again from NextRetry on. A rejected or invalid stack is not
	// retried until a new commit.
	Retryable           bool      `json:"retryable,omitempty"`
	NextRetry           time.Time `json:"nextRetry,omitzero"`
	ConsecutiveFailures int       `json:"consecutiveFailures,omitempty"`
	// Waits counts the runs of one commit in a row that failed because
	// something the servers get by themselves was not there yet (ErrAwaited:
	// the package of a federation pointer, or the lineage of the config it
	// is checked for; LastError says which). They are retried with the
	// backoff and are no failures of the count above: a wait never makes
	// the binding Degraded.
	Waits int `json:"waits,omitempty"`
	// WaitSince is when the first of those runs failed.
	WaitSince time.Time `json:"waitSince,omitzero"`

	// Stacks are the outcomes of the stacks of the last run of a tree
	// binding; Stack is the stack of a stack binding.
	Stacks []StackOutcome `json:"stacks,omitempty"`
	Stack  string         `json:"stack,omitempty"`

	// Drifted are the releases of the binding's stacks that differ from
	// what they applied, as the last drift check found them.
	Drifted []DriftedRelease `json:"drifted,omitempty"`
	// Outputs are the outputs of the stack the last apply left, the
	// sensitive ones left out (5.10).
	Outputs        map[string]json.RawMessage `json:"outputs,omitempty"`
	LastDriftCheck time.Time                  `json:"lastDriftCheck,omitzero"`
	LastHeal       time.Time                  `json:"lastHeal,omitzero"`

	// Frozen is the reason of the freeze file of the last run's commit:
	// the binding only plans and heals nothing until a commit removes it.
	Frozen string `json:"frozen,omitempty"`
	// WindowWait is when the change window opens, after a run outside it
	// only planned: a run then applies.
	WindowWait time.Time `json:"windowWait,omitzero"`
	// HealPending says that a drift was not healed (outside the change
	// window, or frozen): the next drift check heals it when it may.
	HealPending bool `json:"healPending,omitempty"`

	// AwaitingApproval are the releases whose deployments wait for an
	// approval, and ApprovalCommit the commit whose apply ended at them: it
	// becomes the last good commit when they succeed.
	AwaitingApproval []GatedRelease `json:"awaitingApproval,omitempty"`
	ApprovalCommit   string         `json:"approvalCommit,omitempty"`
	// RejectedCommit is a commit a deployment of which was rejected, or
	// replaced by a newer version (RejectedReason Rejected or Superseded):
	// it is not run again by itself, as that would submit it for approval
	// again; a new commit or gitops sync does.
	RejectedCommit string `json:"rejectedCommit,omitempty"`
	RejectedReason string `json:"rejectedReason,omitempty"`
	// FailedApprovalCommit is a commit whose deployment failed after its
	// approval: while it is the last failed commit no drift is healed, as
	// the heal would submit the failed version for approval again.
	FailedApprovalCommit string `json:"failedApprovalCommit,omitempty"`

	// Held are the resources a federation binding holds after its last run
	// that planned or applied: their deletion or change stops work, so the
	// run left them as they are, "<kind>/<namespace>/<name>: <reason>"
	// ("<kind>/<name>: <reason>" for a kind of the whole cluster). They need
	// a person: gitops sync --prune-guarded makes the changes. A binding whose
	// plan holds them and has nothing else to do is InSync. After a run that
	// applied they are what the servers held when they applied (the outcomes
	// of the operation), which decide a hold when they delete; after a run
	// that only planned, what the apply of the plan would hold.
	Held []string `json:"held,omitempty"`
	// PlannedObject is the package Held and TakesOver are of: the object,
	// "<epoch>.<version>-<digest>", of the package the last run of a
	// federation binding that planned was for. It is written with them
	// (Succeeded) and stays with them, so it never names another package
	// than the one they describe. Empty for other bindings, and in a status
	// written before it was kept: nothing then says whose plan is shown.
	PlannedObject string `json:"plannedObject,omitempty"`
	// TakesOver is what the last plan, which was not applied, takes over:
	// each release and what it takes over, "; " between them. A federation
	// binding plans its first package without applying it, so that a person
	// sees it before an apply with adopt takes it over.
	TakesOver string `json:"takesOver,omitempty"`
	// Older says, after a run of a federation binding that only planned for
	// this reason, that the package of the pointer was published as a pair
	// that is not above the one of the applied package, or that it is of a
	// config of another lineage than the applied package (the config of the
	// federation was made again): it names both, and the binding never
	// applies such a package by itself. OlderCommit is its revision: a sync
	// a person asks for after the status showed it applies that revision,
	// and with it the lineage of that package becomes the applied one.
	Older       string `json:"older,omitempty"`
	OlderCommit string `json:"olderCommit,omitempty"`
	// SyncRequestPending and PruneGuardedRequestPending are what a person
	// asked of the binding (RunRequest: the sync_request and the
	// prune_guarded_request of a Binding object) and no run has ended yet:
	// every run of the binding carries them, the retries of a failed run and
	// the run of another instance too. SyncRequestServed and
	// PruneGuardedRequestServed are the last ones a run ended: it succeeded,
	// it failed and is not retried, or the binding was paused. A request is
	// never both.
	SyncRequestPending         string `json:"syncRequestPending,omitempty"`
	SyncRequestServed          string `json:"syncRequestServed,omitempty"`
	PruneGuardedRequestPending string `json:"pruneGuardedRequestPending,omitempty"`
	PruneGuardedRequestServed  string `json:"pruneGuardedRequestServed,omitempty"`
	// SyncRequestCommit is the revision the pending sync of a federation
	// binding was asked for: the pointer the status showed (LastSeenCommit)
	// when the request was taken, or, when it showed none yet, the first
	// pointer a poll or a run read (sees). The sync counts for the package
	// of that revision only: a run of another revision ends it and does not
	// apply for it (RequestEnded). SyncRequestOlderCommit is the OlderCommit
	// the status showed when the sync was taken: a sync applies a package
	// older than the applied one only when it was asked after the status
	// showed it.
	SyncRequestCommit string `json:"syncRequestCommit,omitempty"`
	// PruneGuardedRequestObject is the package the pending prune-guarded
	// request of a federation binding is for: PlannedObject when it was
	// taken, the package whose plan and held resources the status showed
	// the person, which was also the package of the pointer shown. A run
	// prunes what is held only when the package it applies is that object;
	// a pointer of a higher epoch over the same object (a promotion) is the
	// same package. A request taken while the status shows no plan of the
	// package of the pointer is not pending at all: it ends at once
	// (RequestEnded), and so does a pending one without this field.
	PruneGuardedRequestObject string `json:"pruneGuardedRequestObject,omitempty"`
	SyncRequestOlderCommit    string `json:"syncRequestOlderCommit,omitempty"`
	// RequestEnded says why the last request of a person ended without
	// what it asked for (the pointer named another package by then, or the
	// status showed no plan of the package to prune for); a new request
	// clears it, and so does a run without a request that ends InSync.
	RequestEnded string `json:"requestEnded,omitempty"`

	Paused      bool   `json:"paused,omitempty"`
	PauseReason string `json:"pauseReason,omitempty"`
	// PausedHead, when set, ends the pause with a commit other than it: a
	// rollback pauses the binding until a new commit (5.10).
	PausedHead string    `json:"pausedHead,omitempty"`
	Updated    time.Time `json:"updated,omitzero"`
}

// StatusStore keeps the status of the bindings.
type StatusStore interface {
	Load(ctx context.Context, b *config.GitOpsBinding) (*BindingStatus, error)
	Save(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) error
}

// The backoff of a failed run that may be retried (5.4): 1 minute,
// doubling, at most 30.
const (
	backoffFirst = time.Minute
	backoffMax   = 30 * time.Minute
)

// backoff is the wait after failures failed runs in a row.
func backoff(failures int) time.Duration {
	d := backoffFirst
	for i := 1; i < failures && d < backoffMax; i++ {
		d *= 2
	}

	return min(d, backoffMax)
}

// ShouldRun says whether a run of commit may start now, and if not why.
// commit is "" when it is not known before the fetch (a manual run).
func (st *BindingStatus) ShouldRun(commit string, maxFailures int, now time.Time) (bool, string) {
	switch {
	case st.Paused && (st.PausedHead == "" || commit == "" || commit == st.PausedHead):
		return false, "the binding is paused" + reason(st.PauseReason)
	case commit != "" && commit == st.RejectedCommit:
		return false, "a deployment of the commit " + shortCommit(commit) + " was " + st.RejectedText() + ": it is submitted again by a new commit or gitops sync"
	case commit == "" || commit != st.LastFailedCommit:
		// A new commit, or one that is not known yet, always gets a run.
		return true, ""
	case maxFailures > 0 && st.ConsecutiveFailures >= maxFailures:
		return false, fmt.Sprintf("the binding is Degraded after %d failed runs: it waits for a new commit or gitops resume", st.ConsecutiveFailures)
	case !st.Retryable:
		return false, "the commit " + shortCommit(commit) + " failed and is not retried until a new commit"
	case now.Before(st.NextRetry):
		return false, "the commit " + shortCommit(commit) + " is retried from " + st.NextRetry.UTC().Format(time.RFC3339)
	}

	return true, ""
}

// Waiting says, while the binding waits for something the servers get by
// themselves (Waits), how many runs waited and since when; "" otherwise.
func (st *BindingStatus) Waiting() string {
	if st.Waits == 0 {
		return ""
	}

	since := ""
	if !st.WaitSince.IsZero() {
		since = " since " + st.WaitSince.UTC().Format(time.RFC3339)
	}

	// What is waited for (ErrAwaited) is the package of a federation
	// pointer, or the lineage of the config without which it can't be
	// checked: either way the run waits for a package it can run.
	if st.Waits == 1 {
		return "1 run waited for the package" + since
	}

	return fmt.Sprintf("%d runs waited for the package%s", st.Waits, since)
}

// sees records commit as the last one seen: every write of LastSeenCommit
// but those of Succeeded and Failed. bound is set for a federation binding,
// whose pending sync counts for one revision: one that has none yet gets it
// here (bindRequests), so that no later pointer can take it over.
func (st *BindingStatus) sees(commit string, bound bool) {
	if commit == "" {
		return
	}

	if bound {
		st.bindRequests(commit)
	}

	st.LastSeenCommit = commit
}

// unboundRevision is the revision a pending sync without one counts for:
// the pointer the status shows (a status written before the requests kept
// their revision: the person saw that pointer), else rev, the first pointer
// read since the request was taken; "" when neither is known.
func (st *BindingStatus) unboundRevision(rev string) string {
	if st.LastSeenCommit != "" {
		return st.LastSeenCommit
	}

	return rev
}

// bindRequests gives a pending sync that has no revision yet its own
// (unboundRevision), before the status shows the pointer rev. A
// prune-guarded request is bound when it is taken, or not at all.
func (st *BindingStatus) bindRequests(rev string) {
	if st.SyncRequestPending != "" && st.SyncRequestCommit == "" {
		st.SyncRequestCommit = st.unboundRevision(rev)
	}
}

// objectPair is the pair an object, "<epoch>.<version>-<digest>", was
// published as: "<epoch>.<version>".
func objectPair(object string) string {
	pair, _, _ := strings.Cut(object, "-")

	return pair
}

// revisionOfObject reports whether the revision of a pointer,
// "e<epoch>.v<version>-<12 hex digits of the digest>", may name the package
// of object: its version and the head of its digest are those of the
// object. The epochs are not compared: a promotion raises that of the
// pointer over the same object. It decides what a status shows, never what
// a run prunes: a run compares the whole object of the pointer it read.
func revisionOfObject(rev, object string) bool {
	_, rest, ok := strings.Cut(rev, ".v")
	version, head, ok2 := strings.Cut(rest, "-")
	_, objRest, ok3 := strings.Cut(object, ".")
	objVersion, digest, ok4 := strings.Cut(objRest, "-")

	if !ok || !ok2 || !ok3 || !ok4 || head == "" {
		return false
	}

	_, hex, _ := strings.Cut(digest, ":")

	return version == objVersion && strings.HasPrefix(hex, head)
}

// plannedForPointer is the package a prune-guarded request taken now is
// for: the one whose plan the status shows (PlannedObject), when that is
// also the package of the pointer it shows (LastSeenCommit). Else "", with
// the reason: the person has not seen what a prune of the package of the
// pointer would delete.
func (st *BindingStatus) plannedForPointer() (object, why string) {
	switch {
	case st.PlannedObject == "" && st.LastSeenCommit == "":
		return "", "the status shows no plan of a package yet"
	case st.PlannedObject == "":
		return "", "the status shows no plan of the package of the pointer " + st.LastSeenCommit + " yet"
	case !revisionOfObject(st.LastSeenCommit, st.PlannedObject):
		return "", "the status shows no plan of the package of the pointer " + st.LastSeenCommit +
			" yet (the plan it shows is that of the package " + objectPair(st.PlannedObject) + ")"
	}

	return st.PlannedObject, ""
}

// endedBeforeThePlan is what RequestEnded says of a prune-guarded request
// that ended because of why, a reason of plannedForPointer. A run plans the
// package of a new pointer by itself, but nothing runs a binding that is in
// sync with its pointer, so the plan of the package it already runs comes
// only with a sync: the words name it.
func endedBeforeThePlan(value, why string) string {
	return fmt.Sprintf("prune_guarded_request %q ended without a prune: %s; ask again after the plan, when held in the status is that of the package "+
		"(the package of a new pointer is planned by the run it starts; for the package the binding already runs, %s plans it)",
		value, why, config.FederationSyncCommand)
}

// endWait ends the count of the runs that waited.
func (st *BindingStatus) endWait() {
	st.Waits, st.WaitSince = 0, time.Time{}
}

// boundRequest is the pending requests of a binding with what they were
// asked for.
type boundRequest struct {
	RunRequest

	// SyncCommit is the revision the sync counts for; "" is one taken
	// before any pointer was seen, which counts for the first pointer a run
	// reads. SyncOlderCommit is the older package the status showed when
	// the sync was taken.
	SyncCommit, SyncOlderCommit string
	// PruneGuardedObject is the object of the package the prune-guarded
	// request counts for; "" is a request that counts for none.
	PruneGuardedObject string
}

// forPackage splits the requests for a run that read a pointer of the
// revision rev over the package object: asked are those that count for it,
// dropped those asked for another one, for which the run neither applies
// nor prunes. The sync counts for its revision, the prune-guarded request
// for exactly its object.
func (q *boundRequest) forPackage(rev, object string) (asked, dropped RunRequest) {
	asked = q.RunRequest

	if q.Sync != "" && q.SyncCommit != "" && q.SyncCommit != rev {
		asked.Sync, dropped.Sync = "", q.Sync
	}

	if q.PruneGuarded != "" && (q.PruneGuardedObject == "" || q.PruneGuardedObject != object) {
		asked.PruneGuarded, dropped.PruneGuarded = "", q.PruneGuarded
	}

	return asked, dropped
}

// allowsOlder reports whether the sync is a person's word to apply the
// package of rev though it is older than the applied one: it counts for rev
// and was taken when the status already showed rev as older.
func (q *boundRequest) allowsOlder(rev string) bool {
	counts := q.Sync != "" && (q.SyncCommit == "" || q.SyncCommit == rev)

	return counts && rev != "" && q.SyncOlderCommit == rev
}

// boundRequest is pendingRequest with what the requests were asked for. A
// sync without a revision on a status that shows a pointer counts for that
// pointer; only one taken before any pointer was seen is left for the first
// pointer a run reads.
func (st *BindingStatus) boundRequest() *boundRequest {
	q := &boundRequest{RunRequest: st.pendingRequest(), SyncCommit: st.SyncRequestCommit,
		SyncOlderCommit: st.SyncRequestOlderCommit, PruneGuardedObject: st.PruneGuardedRequestObject}

	if q.Sync != "" && q.SyncCommit == "" {
		q.SyncCommit = st.unboundRevision("")
	}

	return q
}

// settleRequests is what a run of a federation binding that read a pointer
// of the revision rev does with the pending requests, whatever its end: one
// asked for another package ends without what it asked for (it is served,
// and RequestEnded says to ask again), and a sync that has no revision yet
// gets it (bindRequests). object is the object of the pointer when the run
// knows it at its end ("" after a failure: the revision then tells whether
// the prune-guarded request was for this package, which only decides
// whether it stays pending). It returns the requests it ended. A run that
// read no pointer (rev is "") settles nothing. It is called before the end
// of the run writes LastSeenCommit (Succeeded, Failed).
func (st *BindingStatus) settleRequests(rev, object string) (dropped RunRequest) {
	if rev == "" {
		return dropped
	}

	st.bindRequests(rev)

	var why []string

	if q := st.boundRequest(); q.Sync != "" && q.SyncCommit != rev {
		dropped.Sync = q.Sync
		why = append(why, fmt.Sprintf("sync_request %q was asked for %s, and the pointer names %s now: the request ended because the package changed, and the run of %s went on as the policy says; look at the status of this package and ask again",
			q.Sync, q.SyncCommit, rev, rev))
	}

	bound := st.PruneGuardedRequestObject

	switch value := st.PruneGuardedRequestPending; {
	case value == "":
	case bound == "":
		// A status of a program that did not bind the request to a package.
		dropped.PruneGuarded = value
		why = append(why, endedBeforeThePlan(value, "nothing says which package it was asked for"))
	case (object != "" && object != bound) || (object == "" && !revisionOfObject(rev, bound)):
		dropped.PruneGuarded = value
		why = append(why, fmt.Sprintf("prune_guarded_request %q was asked for the package %s, and the pointer names %s now: the request ended because the package changed, and the run of %s went on as the policy says, without a prune of what is held; ask again after its plan",
			value, objectPair(bound), rev, rev))
	}

	if dropped.asks() {
		st.endRequest(dropped)
		st.RequestEnded = strings.Join(why, "; ")
	}

	return dropped
}

// withdrawRequest drops the pending requests that req, all a person asks of
// the binding now, no longer names: the person took them back. They are not
// served, and no run carries them any more. It reports whether it dropped
// one.
func (st *BindingStatus) withdrawRequest(req RunRequest) bool {
	sync, pruneGuarded := st.withdrawn(req)

	if sync {
		st.SyncRequestPending, st.SyncRequestCommit, st.SyncRequestOlderCommit = "", "", ""
	}

	if pruneGuarded {
		st.PruneGuardedRequestPending, st.PruneGuardedRequestObject = "", ""
	}

	return sync || pruneGuarded
}

// withdrawn reports which pending requests req no longer names.
func (st *BindingStatus) withdrawn(req RunRequest) (sync, pruneGuarded bool) {
	return st.SyncRequestPending != "" && st.SyncRequestPending != req.Sync,
		st.PruneGuardedRequestPending != "" && st.PruneGuardedRequestPending != req.PruneGuarded
}

// withdraws reports whether req takes a pending request back.
func (st *BindingStatus) withdraws(req RunRequest) bool {
	sync, pruneGuarded := st.withdrawn(req)

	return sync || pruneGuarded
}

// pendingRequest is what a person asked of the binding and no run has ended
// yet.
func (st *BindingStatus) pendingRequest() RunRequest {
	return RunRequest{Sync: st.SyncRequestPending, PruneGuarded: st.PruneGuardedRequestPending}
}

// unserved returns what of req a run has yet to end (a request the status
// names served is left out), and whether some of it is not pending yet.
func (st *BindingStatus) unserved(req RunRequest) (left RunRequest, fresh bool) {
	if req.Sync == st.SyncRequestServed {
		req.Sync = ""
	}

	if req.PruneGuarded == st.PruneGuardedRequestServed {
		req.PruneGuarded = ""
	}

	fresh = (req.Sync != "" && req.Sync != st.SyncRequestPending) ||
		(req.PruneGuarded != "" && req.PruneGuarded != st.PruneGuardedRequestPending)

	return req, fresh
}

// takeRequest records the requests of req that no run has ended as pending,
// and returns them. A newer request replaces a pending one of its kind,
// which no run ends any more. bound is set for a federation binding. Its
// sync newly taken is for the revision the status shows (LastSeenCommit;
// none yet leaves it to the first poll or run that reads a pointer), and
// notes the older package the status shows (OlderCommit), which only such a
// sync applies. Its prune-guarded request newly taken is for the package
// whose plan the status shows, when that is the package of the pointer shown
// (plannedForPointer); else it ends here, served and not returned, and
// RequestEnded says to ask again after the plan: no run prunes for it.
func (st *BindingStatus) takeRequest(req RunRequest, bound bool) RunRequest {
	left, _ := st.unserved(req)

	if left.Sync != "" && left.Sync != st.SyncRequestPending {
		st.SyncRequestPending, st.SyncRequestCommit, st.SyncRequestOlderCommit = left.Sync, "", ""
		if bound {
			st.SyncRequestCommit, st.SyncRequestOlderCommit = st.LastSeenCommit, st.OlderCommit
		}

		st.RequestEnded = ""
	}

	if left.PruneGuarded != "" && left.PruneGuarded != st.PruneGuardedRequestPending {
		st.PruneGuardedRequestPending, st.PruneGuardedRequestObject = left.PruneGuarded, ""
		st.RequestEnded = ""

		if bound {
			object, why := st.plannedForPointer()
			if object == "" {
				st.endRequest(RunRequest{PruneGuarded: left.PruneGuarded})
				st.RequestEnded = endedBeforeThePlan(left.PruneGuarded, why)
				left.PruneGuarded = ""
			}

			st.PruneGuardedRequestObject = object
		}
	}

	return left
}

// endRequest records the requests a run carried as served. One that is no
// longer the pending one (a newer request replaced it) is left alone.
func (st *BindingStatus) endRequest(req RunRequest) {
	if req.Sync != "" && req.Sync == st.SyncRequestPending {
		st.SyncRequestServed, st.SyncRequestPending = req.Sync, ""
		st.SyncRequestCommit, st.SyncRequestOlderCommit = "", ""
	}

	if req.PruneGuarded != "" && req.PruneGuarded == st.PruneGuardedRequestPending {
		st.PruneGuardedRequestServed, st.PruneGuardedRequestPending = req.PruneGuarded, ""
		st.PruneGuardedRequestObject = ""
	}
}

// retried reports whether the failed run the status records is tried again
// by itself: its failure may pass, and the binding is not Degraded.
func (st *BindingStatus) retried() bool {
	return st.Phase == PhaseFailed && st.Retryable
}

// RollbackCommit is the commit gitops rollback applies by default: the
// last applied one when a later commit failed (a failed apply or test), else
// the one applied before the last.
func (st *BindingStatus) RollbackCommit() string {
	if st.LastFailedCommit != "" && st.LastFailedCommit != st.LastAppliedCommit && st.LastAppliedCommit != "" {
		return st.LastAppliedCommit
	}

	return st.PreviousAppliedCommit
}

// Pause stops the runs of the binding (gitops pause, tree pause); it is
// still watched. The requests of a person that are pending end with it, as
// those that come while it is paused do: no run after the pause carries what
// was asked before it.
func (st *BindingStatus) Pause(why string) {
	st.Paused, st.PauseReason = true, why
	st.endRequest(st.pendingRequest())
}

// Resume lets a paused or Degraded binding run again: it also clears the
// failures, so the failed commit runs at the next poll or push.
func (st *BindingStatus) Resume() {
	st.Paused, st.PauseReason, st.PausedHead = false, "", ""
	st.ConsecutiveFailures, st.LastFailedCommit, st.Retryable, st.NextRetry = 0, "", false, time.Time{}
	st.endWait()
	if st.Phase == PhaseDegraded || st.Phase == PhaseFailed {
		st.Phase = PhaseOutOfSync
	}
}

// Destroyed is the status after gitops destroy uninstalled the stacks of
// the binding: it is paused until gitops resume, and no commit is good any
// more, so that the run after the resume installs the last one again (the
// commit was the good one: NeedsRun would skip it). The last applied
// commit stays, for gitops rollback and the status.
func (st *BindingStatus) Destroyed() {
	st.Paused, st.PauseReason, st.PausedHead = true, "destroyed by gitops destroy: gitops resume lets it install again", ""
	st.LastGoodCommit, st.LastGoodRef = "", ""
	st.Phase = PhaseOutOfSync
}

// Unpause ends a pause and keeps the failures, unlike Resume.
func (st *BindingStatus) Unpause() {
	st.Paused, st.PauseReason, st.PausedHead = false, "", ""
}

// endPause ends a pause until a new commit when a run of another commit
// ran.
func (st *BindingStatus) endPause(commit string) {
	if st.Paused && st.PausedHead != "" && commit != "" && commit != st.PausedHead {
		st.Paused, st.PauseReason, st.PausedHead = false, "", ""
	}
}

// restingPhase is the phase of the binding apart from a run under way: its
// phase, but in place of an Applying, which a run or heal that was stopped
// leaves (it writes nothing more), InSync when the last commit seen is the
// good one and OutOfSync otherwise. A heal keeps it.
func (st *BindingStatus) restingPhase() string {
	switch {
	case st.Phase != PhaseApplying:
		return st.Phase
	case st.LastSeenCommit != "" && st.LastSeenCommit == st.LastGoodCommit:
		return PhaseInSync
	case len(st.AwaitingApproval) > 0 && st.LastSeenCommit == st.ApprovalCommit:
		return PhaseAwaitingApproval
	}

	return PhaseOutOfSync
}

// maxStatusOutputs is what the outputs of a stack may take of the status
// Variable, which Norca limits to 64 KiB with everything else in it.
const maxStatusOutputs = 16 << 10

// keptOutputs are the outputs the status keeps: in the order of their
// names while they fit in maxStatusOutputs; one that does not is noted
// with its size in its place.
func keptOutputs(outputs map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(outputs))
	left := maxStatusOutputs
	for _, name := range slices.Sorted(maps.Keys(outputs)) {
		v := outputs[name]
		if len(name)+len(v) <= left {
			out[name] = v
			left -= len(name) + len(v)
			continue
		}
		note, _ := json.Marshal(fmt.Sprintf("(%d bytes, not kept in the status)", len(v)))
		out[name] = note
		left -= min(left, len(name)+len(note))
	}
	return out
}

// NeedsRun says whether a poll that found head should start a run: not
// for the good commit while the last run was good. After a failed run of
// another commit the good one runs again (a branch reset to it), as the
// cluster may be left in between. A commit only planned outside the change
// window runs once the window has opened, when the run at its opening did
// not happen (WindowWait is still set): its plan made it the good one.
func (st *BindingStatus) NeedsRun(head string, maxFailures int, now time.Time) bool {
	windowMissed := !st.WindowWait.IsZero() && !now.Before(st.WindowWait)
	if head == st.LastGoodCommit && st.LastFailedCommit == "" && !windowMissed {
		return false
	}

	// The commit's deployments wait for approval: a run would submit it
	// again.
	if st.Phase == PhaseAwaitingApproval && head == st.ApprovalCommit {
		return false
	}

	ok, _ := st.ShouldRun(head, maxFailures, now)

	return ok
}

func reason(r string) string {
	if r == "" {
		return ""
	}

	return ": " + r
}

// Succeeded records a run that ended without an error. A run whose applied
// releases wait for approval (res.Gated) leaves the binding
// AwaitingApproval: its commit is applied but not yet the last good one.
func (st *BindingStatus) Succeeded(res *Result, now time.Time) {
	st.LastRun, st.Updated = now, now
	st.endPause(res.Commit)
	st.ConsecutiveFailures, st.LastError, st.LastFailedCommit, st.Retryable, st.NextRetry = 0, "", "", false, time.Time{}
	st.endWait()
	st.RejectedCommit, st.RejectedReason, st.FailedApprovalCommit = "", "", ""

	waits := len(res.Gated) > 0 && (res.Outcome == OutcomeApplied || res.Outcome == OutcomeInSync)
	if res.Commit != "" {
		st.LastSeenCommit = res.Commit
		if !waits {
			st.LastGoodCommit = res.Commit
		}
	}

	if res.Operation != "" {
		st.LastOperation = res.Operation
	}
	st.Frozen = res.Frozen
	st.Stacks = res.Stacks
	// A run that only recorded a package planned nothing: what the region
	// holds is as it was.
	if !res.Recorded {
		st.Held, st.TakesOver, st.PlannedObject = res.Held, res.TakesOver, res.Object
	}
	if res.Stacks == nil && res.Stack != "" {
		st.Stack = res.Stack
	}

	// What the run says of an older package replaces what the last one said.
	st.Older, st.OlderCommit = res.Older, ""
	if res.Older != "" {
		st.OlderCommit = res.Commit
	}

	// Whatever the run found, the wait for the change window is over; a run
	// outside it sets the wait again after this.
	st.WindowWait = time.Time{}

	switch res.Outcome {
	case OutcomeApplied:
		if st.LastAppliedCommit != "" && st.LastAppliedCommit != res.Commit {
			st.PreviousAppliedCommit = st.LastAppliedCommit
		}
		st.LastAppliedCommit, st.LastApplied = res.Commit, now
		st.LastAppliedDigest, st.LastAppliedObject, st.LastAppliedLineage = res.Digest, res.Object, res.Lineage
		st.Phase = PhaseInSync
		if res.Outputs != nil {
			st.Outputs = keptOutputs(res.Outputs)
		}
	case OutcomeInSync:
		st.Phase = PhaseInSync
		if (res.Recorded || res.AsApplied) && res.Commit != "" {
			// A package the region runs as it is, found by a run that would
			// have applied, is applied from now on.
			if res.AsApplied && st.LastAppliedCommit != res.Commit {
				if st.LastAppliedCommit != "" {
					st.PreviousAppliedCommit = st.LastAppliedCommit
				}
				st.LastApplied = now
			}
			// Else the applied package: under the new pair of a promotion,
			// or as it was.
			st.LastAppliedCommit, st.LastAppliedDigest, st.LastAppliedObject = res.Commit, res.Digest, res.Object
			// A run that only recorded the package read no lineage: the
			// package is the applied one, of the lineage the status has.
			// This and an apply are all that give the status a lineage: a
			// plan never does, so the lineage of a package that was only
			// planned is not what later packages are compared with.
			if res.AsApplied {
				st.LastAppliedLineage = res.Lineage
			}
		}
	case OutcomePlanned:
		st.Phase = PhaseOutOfSync
	}

	// A run that only planned keeps the releases that wait: the approval
	// check goes on looking at them.
	switch {
	case waits:
		st.Phase = PhaseAwaitingApproval
		st.AwaitingApproval, st.ApprovalCommit = res.Gated, res.Commit
	case res.Outcome != OutcomePlanned:
		st.AwaitingApproval, st.ApprovalCommit = nil, ""
	}

	// A tree with stacks left for a person is not in sync.
	for _, s := range res.Stacks {
		if s.Outcome == OutcomeHeld || s.Outcome == OutcomePlanned {
			st.Phase = PhaseOutOfSync
		}
	}
}

// Approved records that the deployments that waited for approval
// succeeded: a binding AwaitingApproval is InSync, and the commit of the
// apply is its last good one.
func (st *BindingStatus) Approved() {
	if st.Phase == PhaseAwaitingApproval {
		st.Phase = PhaseInSync
		if st.ApprovalCommit != "" {
			st.LastGoodCommit = st.ApprovalCommit
		}
	}
	st.AwaitingApproval, st.ApprovalCommit = nil, ""
}

// Rejected records that a deployment that waited for approval was rejected
// by an operator, or replaced by a newer version of its job (reason, the
// Ready reason: Rejected or Superseded). A binding AwaitingApproval is
// OutOfSync, and its commit is not run again by itself (ShouldRun), as that
// would submit it for approval again.
func (st *BindingStatus) Rejected(reason string) {
	if st.Phase == PhaseAwaitingApproval {
		st.Phase = PhaseOutOfSync
	}
	st.RejectedCommit, st.RejectedReason = st.ApprovalCommit, reason
	st.AwaitingApproval, st.ApprovalCommit = nil, ""
}

// Replaced reports whether the deployment of the rejected commit was
// replaced by a newer version rather than rejected.
func (st *BindingStatus) Replaced() bool {
	return st.RejectedReason == reasonSuperseded
}

// RejectedText is what happened to the deployment of the rejected commit:
// "rejected" or "replaced by a newer version".
func (st *BindingStatus) RejectedText() string {
	if st.Replaced() {
		return "replaced by a newer version"
	}

	return "rejected"
}

// Failed records a run that failed for commit ("" when the fetch did not
// get as far as a commit). A run that waits for something the servers get
// by themselves (ErrAwaited) is retried with the backoff of its waits, and is
// no failure of the count that makes a binding Degraded.
func (st *BindingStatus) Failed(commit string, err error, maxFailures int, now time.Time) {
	st.LastRun, st.Updated = now, now
	st.endPause(commit)

	if commit != "" && commit != st.LastFailedCommit {
		// The counts are of the failures of one commit in a row.
		st.ConsecutiveFailures = 0
		st.endWait()
	}

	if commit != "" {
		st.LastSeenCommit, st.LastFailedCommit = commit, commit
	}

	// What was said of an older package holds for that package only; a run
	// that failed before it read the pointer (commit is "") says nothing of
	// another one.
	if commit != "" && commit != st.OlderCommit {
		st.Older, st.OlderCommit = "", ""
	}

	if errors.Is(err, ErrAwaited) {
		if st.Waits == 0 {
			st.WaitSince = now
		}

		st.Waits++
		st.LastError = safeError(err)
		st.Retryable, st.NextRetry = true, now.Add(backoff(st.Waits))
		st.Phase = PhaseFailed

		return
	}

	st.endWait()
	st.ConsecutiveFailures++
	st.LastError = safeError(err)
	st.Retryable = IsTransient(err)
	st.NextRetry = time.Time{}

	if st.Retryable {
		st.NextRetry = now.Add(backoff(st.ConsecutiveFailures))
	}

	st.Phase = PhaseFailed
	if (maxFailures > 0 && st.ConsecutiveFailures >= maxFailures) || errors.Is(err, ErrDegraded) {
		st.Phase = PhaseDegraded
	}
}

// ErrDegraded marks the failure of a run that neither a retry nor a new
// commit ends, only a change of the binding: the binding is Degraded at the
// first such failure (norca-gitops: a stack binding without a token).
// Degraded marks an error with it.
var ErrDegraded = errors.New("the binding can't run until it is changed")

// Degraded marks err as a failure that makes the binding Degraded at once
// (ErrDegraded); its text stays that of err. Degraded(nil) is nil.
func Degraded(err error) error {
	if err == nil {
		return nil
	}

	return degradedError{err}
}

// degradedError is an error marked with ErrDegraded.
type degradedError struct{ error }

func (e degradedError) Unwrap() error { return e.error }

func (degradedError) Is(target error) bool { return target == ErrDegraded }

// IsTransient reports whether a failed run may pass by itself, so the same
// commit is tried again after a backoff: the servers answered 5xx or 429,
// the servers or the Git host could not be reached, the run timed out or
// was stopped, an operation was interrupted again and again. A stack the
// servers refused, a failed operation, a signature that does not verify
// are not: they wait for a new commit.
func IsTransient(err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ErrDegraded):
		// Only a change of the binding ends it, whatever its text says.
		return false
	case errors.Is(err, ErrTestFailed):
		// A test that failed fails again on the same commit, whatever its
		// hook printed.
		return false
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrRetryLater),
		errors.Is(err, ErrAwaited):
		return true
	}

	if e, ok := errors.AsType[*apiError](err); ok {
		return e.Status >= http.StatusInternalServerError || e.Status == http.StatusTooManyRequests
	}

	if _, ok := errors.AsType[*answerError](err); ok {
		return false
	}

	if _, ok := errors.AsType[*operationEnded](err); ok {
		return false
	}

	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}

	text := strings.ToLower(err.Error())
	for _, s := range []string{"connection refused", "connection reset", "no such host", "i/o timeout", "tls handshake timeout", "unexpected eof", "interrupted"} {
		if strings.Contains(text, s) {
			return true
		}
	}

	return false
}

// statusPath is the path of the Variable of a binding's status, in the
// namespace of the binding: the step of a workflow, not desired state,
// until the binding is a custom object (step G6).
func statusPath(binding string) string { return "gitops/" + binding + "/status" }

// statusItem is the item of the Variable that holds the status as JSON.
const statusItem = "status"

// VariableStore keeps the status of each binding in a Norca Variable
// gitops/<binding>/status of the binding's namespace. Its token needs
// variables read and write on that path.
type VariableStore struct {
	Client APIClient
}

// namespaceOf is the namespace of a binding.
func namespaceOf(b *config.GitOpsBinding) string {
	if b.Namespace == "" {
		return "default"
	}

	return b.Namespace
}

// query is the namespace and region of a binding.
func storeQuery(b *config.GitOpsBinding) string {
	q := url.Values{"namespace": {namespaceOf(b)}}
	if b.Region != "" {
		q.Set("region", b.Region)
	}

	return q.Encode()
}

// Load reads the status of a binding; a binding that has none starts with
// an empty one.
func (v *VariableStore) Load(ctx context.Context, b *config.GitOpsBinding) (*BindingStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, body, err := v.Client.API(ctx, http.MethodGet, "/v1/var/"+statusPath(b.Name)+"?"+storeQuery(b), nil)
	if err != nil {
		return nil, fmt.Errorf("reading the status of the binding %s: %w", b.Name, err)
	}

	if status == http.StatusNotFound {
		return &BindingStatus{Binding: b.Name}, nil
	}

	if status != http.StatusOK {
		return nil, fmt.Errorf("reading the status of the binding %s: %w", b.Name, &apiError{Status: status, Body: body})
	}

	var variable struct{ Items map[string]string }
	if err := json.Unmarshal([]byte(body), &variable); err != nil {
		return nil, fmt.Errorf("reading the status of the binding %s: %w", b.Name, err)
	}

	st := &BindingStatus{Binding: b.Name}
	if raw := variable.Items[statusItem]; raw != "" {
		if err := json.Unmarshal([]byte(raw), st); err != nil {
			return nil, fmt.Errorf("the status of the binding %s is not readable: %w", b.Name, err)
		}
	}

	return st, nil
}

// Save writes the status of a binding.
func (v *VariableStore) Save(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}

	body, err := json.Marshal(map[string]any{
		"Namespace": namespaceOf(b), "Path": statusPath(b.Name), "Items": map[string]string{statusItem: string(raw)},
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, answer, err := v.Client.API(ctx, http.MethodPut, "/v1/var/"+statusPath(b.Name)+"?"+storeQuery(b), body)
	if err != nil {
		return fmt.Errorf("writing the status of the binding %s: %w", b.Name, err)
	}

	if status != http.StatusOK {
		return fmt.Errorf("writing the status of the binding %s: %w", b.Name, &apiError{Status: status, Body: answer})
	}

	return nil
}

// MemoryStore keeps the status in memory: for tests, and for a daemon
// whose token may not write it (it then starts afresh after a restart).
type MemoryStore struct {
	mu sync.Mutex
	m  map[string]BindingStatus
}

// Load returns the status of a binding.
func (m *MemoryStore) Load(_ context.Context, b *config.GitOpsBinding) (*BindingStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if st, ok := m.m[b.Name]; ok {
		return &st, nil
	}

	return &BindingStatus{Binding: b.Name}, nil
}

// Save keeps the status of a binding.
func (m *MemoryStore) Save(_ context.Context, b *config.GitOpsBinding, st *BindingStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.m == nil {
		m.m = map[string]BindingStatus{}
	}

	m.m[b.Name] = *st

	return nil
}

// UpdateStatus reads the status of a binding again and writes it with
// change made, stamped now: a command that ran for a while (a rollback, a
// destroy) keeps what the daemon wrote meanwhile, instead of writing back
// the status it read at its start.
func UpdateStatus(ctx context.Context, store StatusStore, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	st, err := store.Load(ctx, b)
	if err != nil {
		return nil, err
	}
	change(st)
	st.Updated = time.Now()
	return st, store.Save(ctx, b, st)
}
