// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// triggerApproval names the log entries of the approval check that a poll
// or a drift check makes.
const triggerApproval = "approval"

// CheckApproval looks once at the releases of a binding whose deployments
// wait for approval, as the poll and the drift check do: InSync when they
// all succeeded, OutOfSync without a retry when one was rejected or
// replaced by a newer version, Failed when one failed after the approval. A binding with none, or whose run is
// under way or scheduled (the run looks itself), is left alone.
func (r *Reconciler) CheckApproval(ctx context.Context, name string) {
	b, ok := r.binding(name)
	if !ok {
		return
	}

	st, err := r.updateStatus(ctx, &b, nil)
	if err != nil || len(st.AwaitingApproval) == 0 || r.active(name) {
		return
	}

	env := r.prepare(ctx, b)
	if unregistered(ctx) {
		return
	}

	if env.err != nil {
		r.logger.Log(LogEntry{BindingName: b.Name, Provider: b.EffectiveProvider(), Trigger: triggerApproval, Phase: "WARN",
			Details: "The deployments that wait for approval were not looked at: the binding was not prepared", Error: env.err.Error()})

		return
	}

	r.checkApproval(ctx, env, st, triggerApproval)
}

// approvalLook is what one approval check found of the releases that wait:
// those that still wait, and the names of those that succeeded (or are
// gone), were rejected, were replaced by a newer version or failed.
type approvalLook struct {
	waiting                            []GatedRelease
	done, rejected, superseded, failed []string
}

// changed reports whether the check found a release that no longer waits.
func (l *approvalLook) changed(before int) bool {
	return len(l.waiting) != before || l.notApplied() || len(l.failed) > 0
}

// notApplied reports whether a deployment was rejected or replaced: the
// commit is not applied again by itself.
func (l *approvalLook) notApplied() bool {
	return len(l.rejected) > 0 || len(l.superseded) > 0
}

// notAppliedReason is the Ready reason the status records: Rejected when
// one was rejected, else Superseded.
func (l *approvalLook) notAppliedReason() string {
	if len(l.rejected) > 0 {
		return reasonRejected
	}

	return reasonSuperseded
}

// notAppliedText says which deployments were rejected and which a newer
// version replaced.
func (l *approvalLook) notAppliedText() string {
	var parts []string
	if len(l.rejected) > 0 {
		parts = append(parts, "the deployment of "+strings.Join(l.rejected, ", ")+" was not approved")
	}
	if len(l.superseded) > 0 {
		parts = append(parts, "the deployment of "+strings.Join(l.superseded, ", ")+" was replaced by a newer version")
	}

	return strings.Join(parts, "; ")
}

// lookAtGates reads the Ready condition of each release of st that waits
// for approval, each with the client of its stack. With an error, which names each
// release that was not read, the look has the others.
func lookAtGates(ctx context.Context, env *runEnv, st *BindingStatus) (*approvalLook, error) {
	b := &env.binding
	look := &approvalLook{}
	var unread error
	missed := func(err error) {
		if unread != nil {
			err = fmt.Errorf("%w; %w", unread, err)
		}
		unread = err
	}

	for _, g := range st.AwaitingApproval {
		name := g.Namespace + "/" + g.Release

		client, err := env.stackClient(b, g.Stack)
		if err != nil {
			missed(err)
			continue
		}

		rr, err := readReadiness(ctx, client, ReleaseRef{Namespace: g.Namespace, Name: g.Release}, b.Region)
		switch {
		case errors.Is(err, errReleaseGone):
			// Uninstalled meanwhile: nothing of it waits.
			look.done = append(look.done, name+" (uninstalled)")

			continue
		case err != nil:
			missed(err)
			continue
		}

		switch state, why := rr.state(); state {
		case gateReady:
			look.done = append(look.done, name)
		case gateRejected:
			look.rejected = append(look.rejected, name+" ("+why+")")
		case gateSuperseded:
			look.superseded = append(look.superseded, name+" ("+why+")")
		case gateFailed:
			look.failed = append(look.failed, name+" ("+why+")")
		default:
			look.waiting = append(look.waiting, g)
		}
	}

	return look, unread
}

// checkApproval is the approval check of a binding whose status st has
// releases that wait (CheckApproval; a run looks before it starts, with the
// trigger of the run). It changes the status only when a release no longer
// waits, and notifies the change: applied when all succeeded, rejected
// (also for a deployment a newer version replaced; the text says which), or
// failed (and degraded) as a failed run does. The pending image updates are
// settled then, not while the deployments wait.
func (r *Reconciler) checkApproval(ctx context.Context, env *runEnv, st *BindingStatus, trigger string) {
	b := &env.binding
	commit := st.ApprovalCommit
	log := func(phase, details string, err error) {
		e := LogEntry{BindingName: b.Name, Provider: b.EffectiveProvider(), Trigger: trigger, Phase: phase, Details: details, CommitSHA: commit}
		if err != nil {
			e.Error = err.Error()
		}
		r.logger.Log(e)
	}

	look, err := lookAtGates(ctx, env, st)
	switch {
	case unregistered(ctx):
		return
	case err != nil:
		// Nothing is decided on a part of them.
		log("WARN", "The deployments that wait for approval were not looked at", err)

		return
	case !look.changed(len(st.AwaitingApproval)):
		return
	}

	var (
		decided           error
		applied, degraded bool
		stale             bool
	)

	switch {
	case look.notApplied():
		decided = errors.New(look.notAppliedText())
	case len(look.failed) > 0:
		decided = fmt.Errorf("the deployment of %s failed after the approval", strings.Join(look.failed, ", "))
	}

	r.saveStatus(ctx, b, log, func(cur *BindingStatus) {
		applied, degraded, stale = false, false, false
		if cur.ApprovalCommit != commit || len(cur.AwaitingApproval) == 0 {
			// A run changed them meanwhile: it decided.
			stale = true

			return
		}

		switch {
		case look.notApplied():
			cur.Rejected(look.notAppliedReason())
		case len(look.failed) > 0:
			if cur.Phase == PhaseAwaitingApproval {
				// A failed apply: not retried by itself.
				cur.Failed(commit, decided, b.MaxFailures(), r.now())
				cur.FailedApprovalCommit, cur.FailedSpec = commit, cur.ApprovalSpec
				degraded = cur.Phase == PhaseDegraded
			}
			cur.AwaitingApproval, cur.ApprovalCommit, cur.ApprovalSpec = nil, "", ""
		case len(look.waiting) == 0:
			applied = cur.Phase == PhaseAwaitingApproval
			cur.Approved()
		default:
			cur.AwaitingApproval = look.waiting
		}
	})

	if stale || unregistered(ctx) {
		return
	}

	notifier := env.notifier
	switch {
	case look.notApplied():
		log("APPROVAL", "Not applied: "+decided.Error()+"; the binding is OutOfSync and waits for "+UntilSync, nil)
		notifier.Notify(Notification{Event: config.NotifyRejected, Binding: b.Name, Commit: commit,
			Summary: safeError(decided) + ": the binding waits for " + UntilSync})
		r.settleImages(ctx, env, b, commit, decided, log)
	case decided != nil:
		log("FAILED", "The approved deployments failed", decided)
		note := Notification{Event: config.NotifyFailed, Binding: b.Name, Commit: commit, Summary: "the approved deployment failed", Error: safeError(decided)}
		notifier.Notify(note)
		if degraded {
			note.Event = config.NotifyDegraded
			note.Summary = degradedText(b, decided)
			notifier.Notify(note)
		}
		r.settleImages(ctx, env, b, commit, decided, log)
	case len(look.waiting) == 0:
		summary := "the approved deployments succeeded: " + strings.Join(look.done, ", ")
		log("APPROVAL", summary, nil)
		if applied {
			notifier.Notify(Notification{Event: config.NotifyApplied, Binding: b.Name, Commit: commit, Summary: summary})
		}
		r.settleImages(ctx, env, b, commit, nil, log)
	default:
		log("APPROVAL", "Done: "+strings.Join(look.done, ", ")+"; still waiting for approval: "+gatedText(look.waiting), nil)
	}
}
