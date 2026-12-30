// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// apply and gitops run run a binding by hand, and the daemon may run the same
// binding. So they ask its status what the daemon asks: whether the binding is
// paused or outside its change window, whether the version was rejected, and which
// tag or branch the binding follows. They write nothing into the status.

// LoadStatus reads the status of a binding of the plan for a run by hand.
func (r *Runner) LoadStatus(ctx context.Context, b *config.GitOpsBinding) (*BindingStatus, error) {
	st, err := (&VariableStore{Client: r.Client}).Load(ctx, b)
	if err != nil {
		// Servers of another region do not have the status. The run says that
		// they are of another region, and not that a Variable was not read.
		if region := r.checkRegion(ctx, b); region != nil {
			return nil, region
		}
		return nil, err
	}

	return st, nil
}

// AsDecided is the status of a binding with what the servers say now of the deployments
// that wait for approval, as the daemon looks at them (lookAtGates): a rejection counts
// from the moment that the servers have it, and the daemon writes it down only at its
// next look. It counts also when another release is not read. With an error the servers
// did not say it, and the status is the given one. Nothing is written.
func (r *Runner) AsDecided(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) (*BindingStatus, error) {
	if len(st.AwaitingApproval) == 0 {
		return st, nil
	}
	look, err := lookAtGates(ctx, &runEnv{binding: *b, client: r.Client, tree: r.Tree}, st)
	switch {
	case err != nil && len(look.rejected) == 0:
		return st, fmt.Errorf("the deployments that wait for approval were not looked at: %w", err)
	case !look.notApplied():
		return st, nil
	}
	now := *st
	now.Rejected(look.notAppliedReason())
	return &now, nil
}

// StatusRight is the right that a token needs to read the status of a binding.
func StatusRight(b *config.GitOpsBinding) string {
	return "to read the Variable " + statusPath(b.Name) + " in the namespace " + namespaceOf(b)
}

// Held says why a run of the binding by hand does not start now, and what ends
// that; "" when it may start. It names each reason, so that a person who runs the
// binding anyway knows them all. It is the decision of the daemon, but for a failed
// commit and one that a newer version replaced: a person may run them again. head
// gives the commit that the run is about to apply. It is asked only for a pause
// that a new commit ends and for a rejected version, because it needs the Git host
// and the secrets of the binding. If the binding is held without it, its error does
// not count, and both are named. named says that a person named the version: what
// the binding follows does not matter then.
func (st *BindingStatus) Held(b *config.GitOpsBinding, now time.Time, named bool, head func() (string, error)) (string, error) {
	held, _, err := st.held(b, now, named, head)
	return held, err
}

// LeftOut says why an apply leaves the binding out, as Held does. For a rejected
// version it also names the commands that run it again.
func (st *BindingStatus) LeftOut(b *config.GitOpsBinding, now time.Time, head func() (string, error)) (string, error) {
	held, rejected, err := st.held(b, now, false, head)
	if rejected {
		held += ", and " + RunsAgain(b, st)
	}

	return held, err
}

// RunsAgain names the commands that run a rejected version again. gitops sync
// does it only when the binding follows what its plan names.
func RunsAgain(b *config.GitOpsBinding, st *BindingStatus) string {
	commands := "gitops run --force"
	if Following(b, st) == "" {
		commands = "gitops sync or " + commands
	}

	return commands + " runs this one again"
}

// Refused says that a person rejected the last version of a binding, or that a newer one
// replaced it, so that the binding does not run it by itself; "" when that does not count
// for what the binding deploys now.
func Refused(b *config.GitOpsBinding, st *BindingStatus) string {
	st = st.countsFor(b)
	if st.RejectedCommit == "" {
		return ""
	}
	what := "commit"
	if b.IsSource() {
		what = "version"
	}

	return "a deployment of the " + what + " " + shortCommit(st.RejectedCommit) + " was " + st.RejectedText()
}

// held is Held, and reports whether a rejected version is the only reason.
func (st *BindingStatus) held(b *config.GitOpsBinding, now time.Time, named bool, head func() (string, error)) (why string, rejected bool, err error) {
	st = st.countsFor(b)
	var reasons []string
	paused := "it is paused" + reason(st.PauseReason)
	if st.hardPaused() {
		reasons = append(reasons, paused+"; gitops resume ends the pause")
	}
	if at, closed := windowOpens(b, now); closed {
		reasons = append(reasons, "it is outside its change window "+b.WindowText(now)+", which opens at "+at.UTC().Format(time.RFC3339))
	}
	if waits := followsOf(b, st).waits; waits != "" && !named {
		reasons = append(reasons, waits)
	}
	untilCommit := st.Paused && !st.hardPaused()
	refused := st.RejectedCommit != "" && !st.Replaced()
	if !untilCommit && !refused {
		return strings.Join(reasons, "; and "), false, nil
	}

	commit, err := head()
	unknown := err != nil && len(reasons) > 0
	if untilCommit && errors.Is(err, ErrNoHead) {
		// Somebody removed the tag or branch: there is no new commit.
		err = nil
	}
	if err != nil && !unknown {
		return "", false, err
	}
	// whole is the commit, or id when the commit is the start of it: a person may
	// name a commit so.
	whole := func(id string) string {
		if commit != "" && !b.IsSource() && strings.HasPrefix(id, strings.ToLower(commit)) {
			return id
		}
		return commit
	}

	if untilCommit && (unknown || st.pauseHolds(whole(st.PausedHead))) {
		reasons = append(reasons, paused+"; "+UntilResume+" ends the pause")
	}
	if refused && (unknown || st.rejects(whole(st.RejectedCommit))) {
		reasons = append(reasons, "a deployment of the commit "+shortCommit(st.RejectedCommit)+" was rejected; a new commit runs")
		rejected = len(reasons) == 1
	}

	return strings.Join(reasons, "; and "), rejected, nil
}

// windowOpens reports whether a run of the binding waits for its change
// window, and when that opens. A run that only plans does not wait.
func windowOpens(b *config.GitOpsBinding, now time.Time) (time.Time, bool) {
	w := b.ChangeWindow()
	if b.PlanOnly() || w.Open(now) {
		return time.Time{}, false
	}

	return w.Next(now), true
}

// Head is the commit that a run with these options applies now, or the version
// of a published stack, as the poll looks for it.
func (r *Runner) Head(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions) (string, error) {
	if b.IsSource() {
		return sourceHead(ctx, r.Client, b, opts.CommitSHA)
	}

	return HeadCommit(ctx, opts)
}

// MayFollow reports whether the status of a binding can name another tag or
// branch than its plan does.
func MayFollow(b *config.GitOpsBinding) bool { return filtersChoose(b) }

// FollowOptions are the fetch options of a binding, whose secrets are resolved,
// at the tag or branch that it follows.
func FollowOptions(b *config.GitOpsBinding, st *BindingStatus) *FetchOptions {
	opts := FetchOptionsFor(b)
	pointAt(opts, followedRef(b, st))

	return opts
}

// Following names the tag or branch that a push chose for the binding, as "tag
// v2"; "" when the binding follows the one that its plan names.
func Following(b *config.GitOpsBinding, st *BindingStatus) string {
	return refText(followedRef(b, st))
}

// Waits says why a binding runs nothing by itself although a push chose a tag for it,
// and what ends that; "" when it does not wait.
func Waits(b *config.GitOpsBinding, st *BindingStatus) string { return followsOf(b, st).waits }

// Followed is Following by the status alone, for a reader without the plan of the
// binding.
func (st *BindingStatus) Followed() string { return refText(st.followed()) }

func refText(ref string) string {
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return "tag " + tag
	}
	if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return "branch " + branch
	}

	return ""
}

// ExplainGone adds to the error of a run by hand, or of its look at the head, that
// the tag or branch of the last push is not in the repository any more, and what ends
// that. opts are the options of the run.
func ExplainGone(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus, opts *FetchOptions, err error) error {
	ref := Following(b, st)
	if err == nil || ref == "" {
		return err
	}
	if !errors.Is(err, ErrNoHead) {
		// A fetch does not say it in one way for each Git host.
		if _, gone := HeadCommit(ctx, opts); !errors.Is(gone, ErrNoHead) {
			return err
		}
	}

	return fmt.Errorf("%w; the %s, which a push chose, is gone from the repository: gitops sync goes back to the branch of the plan", err, ref)
}
