// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A binding follows one tag or branch at a time. The plan names it, and
// webhook.filter_tags and webhook.filter_branches let a push choose another
// one: the binding follows that until the next push that they let in, or
// until gitops sync, which goes back to the branch of the plan. What it
// follows is a part of its status (BindingStatus.FollowedRef), whatever
// became of the runs of it, so the poll, the retry of a failed run, the run
// at the opening of the change window and gitops rollback all look at the
// same tag or branch.

// filtersChoose tells whether a push may choose another tag or branch for a
// binding than the one it names.
func filtersChoose(b *config.GitOpsBinding) bool {
	if b.IsSource() || b.EffectiveRepo().Ref != "" || b.Webhook == nil {
		return false
	}
	return len(b.Webhook.FilterTags) > 0 || len(b.Webhook.FilterBranches) > 0
}

// follow records the tag or branch that the binding follows from now on
// (refs/tags/<name>, refs/heads/<name>; "" is the one that the plan names),
// and reports whether it is another one than before.
func (st *BindingStatus) follow(ref string) bool {
	if st.followed() == ref {
		return false
	}
	st.FollowedRef, st.LastGoodRef = ref, ""
	return true
}

// followed is the tag or branch that the status names. A status of an earlier
// version has only the one that its good commit came from.
func (st *BindingStatus) followed() string { return cmp.Or(st.FollowedRef, st.LastGoodRef) }

// followedRef is the tag or branch that a binding follows, "" for the one
// that its plan names.
func followedRef(b *config.GitOpsBinding, st *BindingStatus) string {
	if !filtersChoose(b) || st.followed() == planRef(b) {
		return ""
	}
	return st.followed()
}

// planRef is the full name of the branch that the plan of a binding names.
func planRef(b *config.GitOpsBinding) string {
	return "refs/heads/" + cmp.Or(b.EffectiveRepo().Branch, defaultBranch)
}

// chosenRef is the tag or branch that an event chooses for a binding ("" is
// the one that the plan names), and whether it chooses one: the filters let
// a push choose, and an event that names neither chooses nothing.
func chosenRef(b *config.GitOpsBinding, event *WebhookEvent) (string, bool) {
	switch {
	case event == nil || !filtersChoose(b):
		return "", false
	case event.Tag != "":
		return "refs/tags/" + event.Tag, true
	case event.Branch == "":
		return "", false
	}
	if ref := "refs/heads/" + event.Branch; ref != planRef(b) {
		return ref, true
	}
	return "", true
}

// pointAt points the options of a fetch at a tag or branch (followedRef); ""
// leaves them at the one that the plan names.
func pointAt(opts *FetchOptions, ref string) {
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		opts.Tag, opts.Branch = tag, ""
	} else if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		opts.Branch, opts.Tag = branch, ""
	}
}

// followedEvent is the event of a run that nobody named a tag or branch for:
// it takes the head of the one that the binding follows.
func followedEvent(b *config.GitOpsBinding, st *BindingStatus) *WebhookEvent {
	event := &WebhookEvent{Provider: b.EffectiveProvider(), Event: eventFollowed}
	if tag, ok := strings.CutPrefix(followedRef(b, st), "refs/tags/"); ok {
		event.Tag = tag
	} else if branch, ok := strings.CutPrefix(followedRef(b, st), "refs/heads/"); ok {
		event.Branch = branch
	}
	return event
}

// eventFollowed is the kind of an event that asks for the tag or branch that
// the binding follows when the run starts.
const eventFollowed = "followed"

// ScheduleFollowed runs a binding by hand (TriggerManual) at the tag or
// branch that it follows: a changed Binding runs the version that it has. It
// is not gitops sync, which goes back to the branch of the plan.
func (r *Reconciler) ScheduleFollowed(name string) {
	r.ScheduleTrigger(name, TriggerManual, &WebhookEvent{Event: eventFollowed})
}

// RollbackHead is the commit at which a rollback holds a binding until
// another one arrives: the head of the tag or branch that the binding
// follows. When that was deleted on the Git host, it is the last commit that
// the binding saw of it, so that a rollback also works after somebody
// removed the bad release.
func RollbackHead(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) (string, error) {
	opts := FetchOptionsFor(b)
	ref := followedRef(b, st)
	pointAt(opts, ref)

	head, err := HeadCommit(ctx, opts)
	if ref != "" && errors.Is(err, ErrNoHead) {
		if seen := cmp.Or(st.LastSeenCommit, st.LastAppliedCommit); seen != "" {
			return seen, nil
		}
	}

	return head, err
}

// choose keeps the tag or branch that a push, or gitops sync, chose for a
// binding, until the status has it (updateStatus): a push that comes while
// the servers do not answer, or in whose place another run starts, is not
// lost. r.mu is held.
func (r *Reconciler) choose(name, ref string) { r.chosen[name] = ref }

// chooseForRun is choose for a run that starts. A push that arrived after the
// event of the run is newer than it and keeps its choice.
func (r *Reconciler) chooseForRun(b *config.GitOpsBinding, ref string) {
	if !filtersChoose(b) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.debouncers[b.Name]; ok && d.pushed {
		return
	}
	r.choose(b.Name, ref)
}

// chosenFor is the choice that the status of a binding does not have yet.
func (r *Reconciler) chosenFor(name string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ref, ok := r.chosen[name]
	return ref, ok
}

// recorded drops the choice ref, which the status has now; a newer one stays.
func (r *Reconciler) recorded(name, ref string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.chosen[name] == ref {
		delete(r.chosen, name)
	}
}

// recordTimeout bounds the writes of recordChosen together: a daemon that
// stops does not wait long for servers that do not answer.
const recordTimeout = 10 * time.Second

// recordChosen writes the choices that no status has yet, at the end of the
// reconciler: Git hosts do not send a push again, so the next process would
// never know of it.
func (r *Reconciler) recordChosen() {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()

	r.mu.Lock()
	chosen := maps.Clone(r.chosen)
	r.mu.Unlock()
	for name := range chosen {
		b, ok := r.binding(name)
		if !ok {
			continue
		}
		if _, err := r.updateStatus(ctx, &b, func(*BindingStatus) {}); err != nil {
			r.logger.Log(LogEntry{BindingName: name, Provider: b.EffectiveProvider(), Trigger: "shutdown", Phase: "WARN",
				Details: "The tag or branch of the last push was not written into the status: the next start does not run it unless its webhook is sent again", Error: err.Error()})
		}
	}
}
