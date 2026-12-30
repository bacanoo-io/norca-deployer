// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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
	// LastApplied is when a commit was last applied.
	LastApplied time.Time `json:"lastApplied,omitzero"`
	// PreviousAppliedCommit is the commit applied before the last one:
	// where gitops rollback goes back to.
	PreviousAppliedCommit string `json:"previousAppliedCommit,omitempty"`
	// LastGoodCommit is the last commit whose run succeeded: applied, in
	// sync, or planned.
	LastGoodCommit string `json:"lastGoodCommit,omitempty"`
	// GoodSpec says what the binding deployed with LastGoodCommit (deployPrint). It is ""
	// from the moment that a version which waits for its approval was applied: that one may
	// have changed other releases, so nobody knows what is deployed.
	GoodSpec string `json:"goodSpec,omitempty"`
	// FollowedRef is the tag or branch (refs/tags/<name>, refs/heads/<name>)
	// that the binding follows, when a push that its webhook filters let in
	// chose another one than its plan names (follow.go), and FollowedRepo the
	// repository of that push, without credentials: a tag of the same name in
	// another repository is another version. FollowedAt is when that push was
	// accepted, or gitops sync asked for the branch of the plan. LastGoodRef is what the status of
	// an earlier version has in place of FollowedRef.
	FollowedRef      string    `json:"followedRef,omitempty"`
	FollowedRepo     string    `json:"followedRepo,omitempty"`
	FollowedAt       time.Time `json:"followedAt,omitzero"`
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
	// FailedEarly says that the last run failed before it knew its commit: it did
	// not run what it was started for, so it is tried again from NextRetry on, at
	// whatever commit is there then, also the good one.
	FailedEarly bool `json:"failedEarly,omitempty"`
	// RunAsked counts the runs that something asked for apart from the commit at
	// the head (ask), and RunTaken is the count that the last run had when it
	// started. While they differ the next poll runs the binding, also at the good
	// commit or at one that failed.
	RunAsked int `json:"runAsked,omitempty"`
	RunTaken int `json:"runTaken,omitempty"`
	// SyncDue says that the run that is due is a gitops sync without a request. The next
	// poll runs it as one, also a rejected version and outside the change window.
	SyncDue bool `json:"syncDue,omitempty"`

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
	// again; it waits for UntilSync.
	RejectedCommit string `json:"rejectedCommit,omitempty"`
	RejectedReason string `json:"rejectedReason,omitempty"`
	// ApprovalSpec, RejectedSpec and FailedSpec say what the binding deployed with
	// ApprovalCommit, RejectedCommit and LastFailedCommit (deployPrint). A rejection
	// or a failure counts only for that (countsFor). "", in the status of an earlier
	// version, counts for each.
	ApprovalSpec string `json:"approvalSpec,omitempty"`
	RejectedSpec string `json:"rejectedSpec,omitempty"`
	FailedSpec   string `json:"failedSpec,omitempty"`
	// FailedApprovalCommit is a commit whose deployment failed after its
	// approval: while it is the last failed commit no drift is healed, as
	// the heal would submit the failed version for approval again.
	FailedApprovalCommit string `json:"failedApprovalCommit,omitempty"`

	// SyncRequestPending is the sync a person asked of the binding
	// (RunRequest: the sync_request of a Binding object) and no run has ended
	// yet. A run that applies the branch or ref of the plan carries it
	// (servesRequest), its retries and the run of another instance too.
	// SyncRequestServed is the last one
	// a run ended: it succeeded, it failed and is not retried, it did not find its
	// branch or ref too often (nothingThere), or the binding was paused. A request is
	// never both.
	SyncRequestPending string `json:"syncRequestPending,omitempty"`
	SyncRequestServed  string `json:"syncRequestServed,omitempty"`
	// SyncRequestedAt is when the pending request was recorded. Its run may come much
	// later, and a push since then is the newer choice (FollowedAt).
	SyncRequestedAt time.Time `json:"syncRequestedAt,omitzero"`

	Paused      bool   `json:"paused,omitempty"`
	PauseReason string `json:"pauseReason,omitempty"`
	// PausedHead, when set, ends the pause with a commit other than it: a
	// rollback pauses the binding until a new commit (5.10).
	PausedHead string    `json:"pausedHead,omitempty"`
	Updated    time.Time `json:"updated,omitzero"`
}

// StatusStore keeps the status of the bindings. The daemon, the operator and the
// commands write it beside each other, so a write is always a change of what is
// there: one that was computed from an older status would take back a pause, or
// the tag that the binding follows.
type StatusStore interface {
	Load(ctx context.Context, b *config.GitOpsBinding) (*BindingStatus, error)
	// Change reads the status, lets change change it, writes it, and returns it.
	// When somebody else wrote it in between, it reads it again and calls change
	// again, some times, and then it fails. With the error of a write it returns
	// the status that was not written.
	Change(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error)
}

// changeAttempts bounds the attempts of a write that other writers come before.
const changeAttempts = 5

// What a binding that does not run by itself waits for, as the texts about it
// say. gitops resume runs a failed commit again, at the tag or branch that the
// binding follows, but not one whose deployment was rejected or replaced.
// gitops sync runs what the binding names: another version when the binding
// follows the tag or branch of a push.
const (
	UntilResume = "a new commit or gitops resume"
	UntilSync   = "a new commit or gitops sync, which runs the branch or ref of the binding"
)

// degradedText is the notification of a binding that err made Degraded.
func degradedText(b *config.GitOpsBinding, err error) string {
	if errors.Is(err, ErrDegraded) {
		return "the binding is Degraded: it does not run until it is changed"
	}

	return fmt.Sprintf("the binding is Degraded (max_failures = %d reached): it waits for %s", b.MaxFailures(), UntilResume)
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
	case st.pauseHolds(commit):
		return false, "the binding is paused" + reason(st.PauseReason)
	case st.rejects(commit):
		return false, "a deployment of the commit " + shortCommit(commit) + " was " + st.RejectedText() + ": the binding waits for " + UntilSync
	case commit == "" || commit != st.LastFailedCommit || st.runDue():
		// A new commit, or one that is not known yet, always gets a run, and
		// so does one for which a run is still due.
		return true, ""
	case maxFailures > 0 && st.ConsecutiveFailures >= maxFailures:
		return false, fmt.Sprintf("the binding is Degraded after %d failed runs: it waits for %s", st.ConsecutiveFailures, UntilResume)
	case !st.Retryable:
		return false, "the commit " + shortCommit(commit) + " failed and is not retried until " + UntilResume
	case now.Before(st.NextRetry):
		return false, "the commit " + shortCommit(commit) + " is retried from " + st.NextRetry.UTC().Format(time.RFC3339)
	}

	return true, ""
}

// withdrawRequest drops the pending sync that req, all a person asks of the
// binding now, no longer names: the person took it back. It is not served,
// and no run carries it any more. It reports whether it dropped it.
func (st *BindingStatus) withdrawRequest(req RunRequest) bool {
	if !st.withdraws(req) {
		return false
	}

	st.SyncRequestPending, st.SyncRequestedAt = "", time.Time{}

	return true
}

// withdraws reports whether req takes the pending sync back.
func (st *BindingStatus) withdraws(req RunRequest) bool {
	return st.SyncRequestPending != "" && st.SyncRequestPending != req.Sync
}

// pendingRequest is what a person asked of the binding and no run has ended
// yet.
func (st *BindingStatus) pendingRequest() RunRequest {
	return RunRequest{Sync: st.SyncRequestPending}
}

// unserved returns what of req a run has yet to end (a request the status
// names served is left out), and whether some of it is not pending yet.
func (st *BindingStatus) unserved(req RunRequest) (left RunRequest, fresh bool) {
	if req.Sync == st.SyncRequestServed {
		req.Sync = ""
	}

	fresh = req.Sync != "" && req.Sync != st.SyncRequestPending

	return req, fresh
}

// takeRequest records the requests of req that no run has ended as pending,
// and returns them. A newer request replaces a pending one, which no run
// ends any more.
func (st *BindingStatus) takeRequest(req RunRequest, now time.Time) RunRequest {
	left, fresh := st.unserved(req)

	if fresh {
		st.SyncRequestPending, st.SyncRequestedAt = left.Sync, now
	}

	return left
}

// endRequest records the requests a run carried as served. One that is no
// longer the pending one (a newer request replaced it) is left alone.
func (st *BindingStatus) endRequest(req RunRequest) {
	if req.Sync != "" && req.Sync == st.SyncRequestPending {
		st.SyncRequestServed, st.SyncRequestPending, st.SyncRequestedAt = req.Sync, "", time.Time{}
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
// was asked before it. The pause lasts until gitops resume, also when a
// rollback had paused the binding until a new commit.
func (st *BindingStatus) Pause(why string) {
	st.Paused, st.PauseReason, st.PausedHead, st.SyncDue = true, why, "", false
	st.endRequest(st.pendingRequest())
}

// Resume lets a paused or Degraded binding run again: it also clears the
// failures, so the failed commit runs at the next poll or push.
func (st *BindingStatus) Resume() {
	st.Paused, st.PauseReason, st.PausedHead = false, "", ""
	if st.ConsecutiveFailures > 0 || st.LastFailedCommit != "" {
		// The failed run may have left the cluster in between, so whatever commit is
		// there runs, the good one too.
		st.ask()
	}
	st.ConsecutiveFailures, st.LastFailedCommit, st.Retryable, st.NextRetry, st.FailedEarly = 0, "", false, time.Time{}, false
	if st.Phase == PhaseDegraded || st.Phase == PhaseFailed {
		st.Phase = PhaseOutOfSync
	}
}

// ask records that a run is due, whatever commit it finds.
func (st *BindingStatus) ask() { st.RunAsked++ }

// owe records n runs that a person asked for while the status was not read.
func (st *BindingStatus) owe(n int) {
	st.RunAsked += n
	if n > 0 && !st.Paused && !st.pendingRequest().asks() && st.followed() == "" {
		st.SyncDue = true
	}
}

// take records that a run ended which started when asked was the count of the
// runs that were asked for. What was asked for during the run stays due.
func (st *BindingStatus) take(asked int) { st.RunTaken = max(st.RunTaken, min(asked, st.RunAsked)) }

// asked reports whether a run is due that nothing has to wait for.
func (st *BindingStatus) asked() bool { return st.RunAsked > st.RunTaken }

// runDue reports whether a run is due apart from the commit at the head.
func (st *BindingStatus) runDue() bool {
	return st.asked() || (st.FailedEarly && st.Phase != PhaseDegraded)
}

// Destroyed is the status after gitops destroy uninstalled the stacks of
// the binding: it is paused until gitops resume, and no commit is good any
// more, so that the run after the resume installs the last one again (the
// commit was the good one: NeedsRun would skip it). The last applied
// commit stays, for gitops rollback and the status, and so does the tag or
// branch that the binding follows, which the resume installs.
func (st *BindingStatus) Destroyed() {
	st.Paused, st.PauseReason, st.PausedHead, st.SyncDue = true, destroyedReason, "", false
	st.LastGoodCommit = ""
	st.Phase = PhaseOutOfSync
}

const destroyedReason = "destroyed by gitops destroy: gitops resume lets it install again"

// RolledBack pauses the binding after gitops rollback applied commit: until a
// commit other than head arrives. A pause that only gitops resume ends stays:
// who paused the binding decides when a new commit may run.
func (st *BindingStatus) RolledBack(commit, head string) {
	st.SyncDue = false
	why := "rolled back to " + commit + " by gitops rollback"
	switch {
	case !st.hardPaused():
		st.Paused, st.PausedHead = true, head
		st.PauseReason = why + ": paused until a commit other than " + head
	case st.PauseReason == destroyedReason:
		// It is installed again.
		st.PauseReason = why + " after gitops destroy: paused until gitops resume"
	}
}

// hardPaused reports whether only gitops resume ends the pause of the binding.
func (st *BindingStatus) hardPaused() bool { return st.Paused && st.PausedHead == "" }

// pauseHolds reports whether the pause of the binding holds a run of commit, ""
// for one that is not known.
func (st *BindingStatus) pauseHolds(commit string) bool {
	return st.Paused && (st.PausedHead == "" || commit == "" || commit == st.PausedHead)
}

// rejects reports whether commit is the one a deployment of which was rejected
// or replaced: it does not run by itself. commit is "" when it is not known.
func (st *BindingStatus) rejects(commit string) bool {
	return commit != "" && commit == st.RejectedCommit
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

// requestDue reports whether a request of a person waits for a run, and not only
// for the time of its retry.
func (st *BindingStatus) requestDue(now time.Time) bool {
	return st.pendingRequest().asks() && st.mayRetry(now)
}

// mayRetry reports whether neither a pause nor the time of a retry holds a sync back.
func (st *BindingStatus) mayRetry(now time.Time) bool {
	return !st.Paused && (!st.retried() || !now.Before(st.NextRetry))
}

// NeedsRun says whether a poll that found head should start a run: not
// for the good commit while the last run was good. After a failed run of
// another commit the good one runs again (a branch reset to it), as the
// cluster may be left in between. A commit only planned outside the change
// window runs once the window has opened, when the run at its opening did
// not happen (WindowWait is still set): its plan made it the good one. A run that
// is due (runDue) takes any commit. After one that failed early the binding waits
// for its retry, unless the head moved since.
func (st *BindingStatus) NeedsRun(head string, maxFailures int, now time.Time) bool {
	windowMissed := !st.WindowWait.IsZero() && !now.Before(st.WindowWait)
	if head == st.LastGoodCommit && st.LastFailedCommit == "" && !windowMissed && !st.runDue() {
		return false
	}
	seen := head == st.LastGoodCommit || head == st.LastSeenCommit || head == st.LastFailedCommit
	if st.FailedEarly && !st.asked() && seen && now.Before(st.NextRetry) {
		return false
	}

	// The commit's deployments wait for approval: a run would submit it
	// again.
	if st.Phase == PhaseAwaitingApproval && head == st.ApprovalCommit && !st.asked() {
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
	st.ConsecutiveFailures, st.LastError, st.LastFailedCommit, st.Retryable, st.NextRetry, st.FailedEarly = 0, "", "", false, time.Time{}, false
	st.RejectedCommit, st.RejectedReason, st.RejectedSpec, st.FailedApprovalCommit, st.FailedSpec, st.SyncDue = "", "", "", "", "", false
	st.LastPollError = "" // without polls nothing else takes it away

	waits := len(res.Gated) > 0 && (res.Outcome == OutcomeApplied || res.Outcome == OutcomeInSync)
	if res.Commit != "" {
		st.LastSeenCommit = res.Commit
		if st.GoodSpec = ""; !waits {
			st.LastGoodCommit, st.GoodSpec = res.Commit, res.spec
		}
	}

	if res.Operation != "" {
		st.LastOperation = res.Operation
	}
	st.Frozen = res.Frozen
	st.Stacks = res.Stacks
	if res.Stacks == nil && res.Stack != "" {
		st.Stack = res.Stack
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
		st.Phase = PhaseInSync
		if res.Outputs != nil {
			st.Outputs = keptOutputs(res.Outputs)
		}
	case OutcomeInSync:
		st.Phase = PhaseInSync
	case OutcomePlanned:
		st.Phase = PhaseOutOfSync
	}

	// A run that only planned keeps the releases that wait: the approval
	// check goes on looking at them.
	switch {
	case waits:
		st.Phase = PhaseAwaitingApproval
		st.AwaitingApproval, st.ApprovalCommit, st.ApprovalSpec = res.Gated, res.Commit, res.spec
	case res.Outcome != OutcomePlanned:
		st.AwaitingApproval, st.ApprovalCommit, st.ApprovalSpec = nil, "", ""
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
			st.LastGoodCommit, st.GoodSpec = st.ApprovalCommit, st.ApprovalSpec
		}
	}
	st.AwaitingApproval, st.ApprovalCommit, st.ApprovalSpec = nil, "", ""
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
	st.RejectedCommit, st.RejectedReason, st.RejectedSpec = st.ApprovalCommit, reason, st.ApprovalSpec
	st.AwaitingApproval, st.ApprovalCommit, st.ApprovalSpec = nil, "", ""
}

// countsFor is the status as it counts for a binding: a rejection, or a failure that
// is not retried, is of a commit with the values and the target of then. When the
// binding deploys something else now, the commit runs again. So does the good commit after
// a version that waits for its approval or was rejected.
func (st *BindingStatus) countsFor(b *config.GitOpsBinding) *BindingStatus {
	spec := deployPrint(b)
	other := func(of string) bool { return of != "" && of != spec }
	cp := *st
	if other(st.RejectedSpec) {
		cp.RejectedCommit, cp.RejectedReason, cp.RejectedSpec = "", "", ""
	}
	if other(st.FailedSpec) {
		// The cluster may be left in between: no commit is the good one.
		cp.LastFailedCommit, cp.FailedSpec, cp.LastGoodCommit = "", "", ""
		cp.ConsecutiveFailures, cp.Retryable, cp.NextRetry = 0, false, time.Time{}
	}
	if (st.ApprovalCommit != "" || st.RejectedCommit != "") && st.GoodSpec != spec {
		// What waits or was rejected came after the good commit, and that one is not
		// what is deployed, or nobody knows it.
		cp.LastGoodCommit = ""
	}
	return &cp
}

// deployPrint is a fingerprint of what a binding deploys besides the commit: from
// where, with which values, and to where. How it is polled, paused, announced or
// verified is not in it, nor is the branch or ref, whose commit says it. The values are
// as they were written: the status has nothing that is made of a secret.
func deployPrint(b *config.GitOpsBinding) string {
	repo := b.EffectiveRepo()
	written := b.WrittenValues
	if written == nil {
		written = b.Values
	}
	if values, ok := written.(map[string]any); ok && len(values) == 0 {
		written = nil // a run has an empty map also when the plan has none
	}
	host, _ := repoHostPath(repo.URL)
	out, err := json.Marshal([]any{
		host, repoPath(repo.URL), strings.Trim(repo.Subpath, "/"), b.Source, b.Registry,
		namespaceOf(b), b.Region, b.IsTree(), written,
		append([]string{}, b.ValuesFiles...), append([]string{}, b.SyncRegistries...),
	})
	if err != nil {
		return "" // it counts for each
	}
	sum := sha256.Sum256(out)
	return hex.EncodeToString(sum[:8])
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

// Failed records a run that failed for commit, "" when it did not get as far as a
// commit. Such a run is tried again whatever the error is, and it does not make the
// binding Degraded: nothing says that the stack is wrong. Only an error that a
// change of the binding ends (ErrDegraded) stops it.
func (st *BindingStatus) Failed(commit string, err error, maxFailures int, now time.Time) {
	st.LastRun, st.Updated = now, now
	st.endPause(commit)

	other := commit != "" && (commit != st.LastFailedCommit || st.FailedEarly)
	if commit == "" && errors.Is(err, ErrNoHead) {
		other = st.LastError != safeError(err)
	}
	if other {
		// The count is of the failures of one commit in a row, or of one that is not
		// there.
		st.ConsecutiveFailures = 0
	}
	st.FailedEarly = commit == ""

	if commit != "" {
		st.LastSeenCommit, st.LastFailedCommit, st.SyncDue = commit, commit, false
	}

	st.ConsecutiveFailures++
	st.LastError = safeError(err)
	st.Retryable = IsTransient(err) || (st.FailedEarly && !errors.Is(err, ErrDegraded))
	st.NextRetry = time.Time{}

	if st.Retryable {
		st.NextRetry = now.Add(backoff(st.ConsecutiveFailures))
	}

	st.Phase = PhaseFailed
	if (maxFailures > 0 && st.ConsecutiveFailures >= maxFailures && !st.FailedEarly) || errors.Is(err, ErrDegraded) {
		st.Phase = PhaseDegraded
	}
}

// nothingThere reports whether the failure that the status records ends a sync: the branch
// or ref was not in the repository as many times in a row as a commit may fail.
func (st *BindingStatus) nothingThere(err error, maxFailures int) bool {
	return st.FailedEarly && errors.Is(err, ErrNoHead) && maxFailures > 0 && st.ConsecutiveFailures >= maxFailures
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
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrRetryLater):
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
	st, _, err := v.read(ctx, b)

	return st, err
}

// read is Load, with the index of the Variable for the check-and-set of a write:
// 0 when there is none yet.
func (v *VariableStore) read(ctx context.Context, b *config.GitOpsBinding) (*BindingStatus, uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, body, err := v.Client.API(ctx, http.MethodGet, "/v1/var/"+statusPath(b.Name)+"?"+storeQuery(b), nil)
	if err != nil {
		return nil, 0, fmt.Errorf("reading the status of the binding %s: %w", b.Name, err)
	}

	if status == http.StatusNotFound {
		return &BindingStatus{Binding: b.Name}, 0, nil
	}

	if status != http.StatusOK {
		return nil, 0, fmt.Errorf("reading the status of the binding %s: %w", b.Name, &apiError{Status: status, Body: body})
	}

	var variable struct {
		ModifyIndex uint64
		Items       map[string]string
	}
	if err := json.Unmarshal([]byte(body), &variable); err != nil {
		return nil, 0, fmt.Errorf("reading the status of the binding %s: %w", b.Name, err)
	}

	st := &BindingStatus{Binding: b.Name}
	if raw := variable.Items[statusItem]; raw != "" {
		if err := json.Unmarshal([]byte(raw), st); err != nil {
			return nil, 0, fmt.Errorf("the status of the binding %s is not readable: %w", b.Name, err)
		}
	}

	return st, variable.ModifyIndex, nil
}

// Change changes the status of a binding with check-and-set.
func (v *VariableStore) Change(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	for range changeAttempts {
		st, index, err := v.read(ctx, b)
		if err != nil {
			return nil, err
		}

		change(st)

		err = v.write(ctx, b, st, index)
		if StatusOf(err) != http.StatusConflict {
			return st, err
		}
	}

	return nil, fmt.Errorf("writing the status of the binding %s: other writers changed it before each of %d attempts: try again", b.Name, changeAttempts)
}

// write writes the status of a binding if the index of its Variable is still index.
func (v *VariableStore) write(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus, index uint64) error {
	return v.put(ctx, b, st, "&cas="+strconv.FormatUint(index, 10))
}

// reset writes the status of a binding, whatever its Variable has.
func (v *VariableStore) reset(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) error {
	return v.put(ctx, b, st, "")
}

func (v *VariableStore) put(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus, cas string) error {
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

	status, answer, err := v.Client.API(ctx, http.MethodPut,
		"/v1/var/"+statusPath(b.Name)+"?"+storeQuery(b)+cas, body)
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

// Change changes the status of a binding. Nobody else writes it, so one attempt
// is enough.
func (m *MemoryStore) Change(_ context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	st, ok := m.m[b.Name]
	if !ok {
		st.Binding = b.Name
	}
	change(&st)
	if m.m == nil {
		m.m = map[string]BindingStatus{}
	}
	m.m[b.Name] = st

	return &st, nil
}

// UpdateStatus changes the status of a binding, stamped now, for a command: one
// that ran for a while (a rollback, a destroy) keeps what the daemon wrote
// meanwhile, instead of writing back the status it read at its start.
func UpdateStatus(ctx context.Context, store StatusStore, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	return store.Change(ctx, b, func(st *BindingStatus) {
		change(st)
		st.Updated = time.Now()
	})
}
