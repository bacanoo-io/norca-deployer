// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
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
// same tag or branch (followsOf).
//
// By itself a binding runs only what its present plan and filters let in, or
// what a person asked for. When nobody can tell which version that is, it runs
// nothing and says so.

// filtersChoose tells whether a push may choose another tag or branch for a
// binding than the one it names.
func filtersChoose(b *config.GitOpsBinding) bool {
	if b.IsSource() || b.EffectiveRepo().Ref != "" || b.Webhook == nil {
		return false
	}
	return len(b.Webhook.FilterTags) > 0 || len(b.Webhook.FilterBranches) > 0
}

// choice is a tag or branch (refs/tags/<name>, refs/heads/<name>) that a push
// chose for a binding, and the repository of the push. Without a ref it is the
// branch that the plan names, which gitops sync goes back to. at is when the push
// was accepted, or the sync was asked for.
type choice struct {
	ref, repo string
	at        time.Time
}

// chosenAt is the choice of a ref in the repository that the binding names now.
func chosenAt(b *config.GitOpsBinding, ref string, at time.Time) choice {
	c := choice{ref: ref, at: at.UTC().Round(0)} // as the status gives it back
	if ref != "" {
		c.repo = SanitizeURL(b.EffectiveRepo().URL)
	}
	return c
}

// follow records what the binding follows from now on, and reports whether the
// status changed. Another process may have recorded a choice that was made later
// than c: that one stays, however late c is written. A time after now is of another
// clock, or of this one before it was set back, and holds no choice up.
func (st *BindingStatus) follow(c choice, now time.Time) bool {
	if c.at.Before(st.FollowedAt) && !st.FollowedAt.After(now) {
		return false
	}
	if st.followed() == c.ref && st.FollowedRepo == c.repo && c.at.Equal(st.FollowedAt) {
		return false
	}
	st.FollowedRef, st.FollowedRepo, st.FollowedAt, st.LastGoodRef = c.ref, c.repo, c.at, ""
	st.SyncDue = st.SyncDue && c.ref == "" // a later push takes the place of the sync
	return true
}

// followed is the tag or branch that the status names. A status of an earlier
// version has only the one that its good commit came from.
func (st *BindingStatus) followed() string { return cmp.Or(st.FollowedRef, st.LastGoodRef) }

// follows is what a binding follows now.
type follows struct {
	// ref is the tag or branch, "" for the one that the plan names.
	ref string
	// waits says why nothing runs by itself, and what ends that.
	waits string
	// past says that the status names a tag or branch that no longer counts.
	past bool
}

// followsOf says what a binding follows, by its status and its present plan. A
// tag or branch that a push chose counts while the filters let it in, and only
// in the repository of the push. A branch that no longer counts gives way to
// the one of the plan, which moves on by itself too. So does each one when
// the filters choose nothing of its kind any more. But the head of a branch does
// not take the place of a tag while tags are what the filters let in: nobody
// released it.
func followsOf(b *config.GitOpsBinding, st *BindingStatus) follows {
	ref := st.followed()
	if ref == "" {
		return follows{}
	}
	if !filtersChoose(b) || ref == planRef(b) {
		return follows{past: true}
	}

	here := st.FollowedRepo == "" || sameRepo(st.FollowedRepo, b.EffectiveRepo().URL)
	if here && letsIn(b, ref) {
		return follows{ref: ref}
	}

	tag, isTag := strings.CutPrefix(ref, "refs/tags/")
	if !isTag || len(b.Webhook.FilterTags) == 0 {
		return follows{past: true}
	}
	why := "it follows the tag " + tag + ", which its webhook filters no longer let in"
	if !here {
		why = "it follows the tag " + tag + " of another repository than the one it names now"
	}

	return follows{ref: ref, waits: why + "; a push that its webhook filters let in, or gitops sync, ends that"}
}

// letsIn tells whether the filters of a binding let a push choose the tag or
// branch, "" for the one that the plan names.
func letsIn(b *config.GitOpsBinding, ref string) bool {
	if ref == "" || ref == planRef(b) {
		return true
	}
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return matchAny(b.Webhook.FilterTags, tag)
	}
	return matchAny(b.Webhook.FilterBranches, strings.TrimPrefix(ref, "refs/heads/"))
}

// sameRepo tells whether two URLs name the same repository, whatever their
// protocol and credentials are.
func sameRepo(a, b string) bool {
	hostA, _ := repoHostPath(a)
	hostB, _ := repoHostPath(b)
	if path := repoPath(a); path != "" {
		return hostA == hostB && path == repoPath(b)
	}
	return SanitizeURL(a) == SanitizeURL(b)
}

// keepFollowed takes a tag or branch out of the status that no longer counts, so
// that it does not come back with a later plan. The status of an earlier version
// names no repository: it is the one of now. The error of a binding that waited
// goes with the wait.
func (st *BindingStatus) keepFollowed(b *config.GitOpsBinding) {
	f := followsOf(b, st)
	if f.waits == "" && strings.HasPrefix(st.LastPollError, waitsPrefix) {
		st.LastPollError = ""
	}
	if f.past {
		st.follow(choice{at: st.FollowedAt}, st.FollowedAt)
	} else if ref := st.followed(); ref != "" && st.FollowedRepo == "" {
		st.follow(chosenAt(b, ref, st.FollowedAt), st.FollowedAt)
	}
}

// followedRef is the tag or branch that a binding follows, "" for the one
// that its plan names.
func followedRef(b *config.GitOpsBinding, st *BindingStatus) string {
	return followsOf(b, st).ref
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

// errWaits is the poll error of a binding that runs nothing by itself.
func errWaits(waits string) error { return errors.New(waitsPrefix + waits) }

const waitsPrefix = "nothing runs by itself: "

// eventFollowed is the kind of an event that asks for the tag or branch that
// the binding follows when the run starts.
const eventFollowed = "followed"

func (e *WebhookEvent) isFollowed() bool { return e != nil && e.Event == eventFollowed }

// ScheduleFollowed runs a binding by hand (TriggerManual) at the tag or
// branch that it follows: a changed Binding runs the version that it has. It
// is not gitops sync, which goes back to the branch of the plan.
//
// The status has first that a run is due. So the change is not lost when a push takes
// the place of this run, or when the run ends early: whatever runs next takes the
// binding as it is then, at a commit that failed too. With an error nothing is due.
func (r *Reconciler) ScheduleFollowed(ctx context.Context, name string) error {
	b, ok := r.binding(name)
	if !ok {
		return fmt.Errorf("binding %q not found", name)
	}
	if _, err := r.updateStatus(ctx, &b, func(st *BindingStatus) {
		st.ask()
		st.ConsecutiveFailures = 0 // they are of the binding as it was
	}); err != nil {
		return fmt.Errorf("gitops binding %s: the run of the changed binding is not recorded, so it is not started: %w", name, err)
	}
	r.ScheduleTrigger(name, TriggerManual, &WebhookEvent{Event: eventFollowed})
	return nil
}

// asked reports whether the status of a binding says that a run is due.
func (r *Reconciler) asked(ctx context.Context, name string) bool {
	b, ok := r.binding(name)
	if !ok {
		return false
	}
	st, err := r.updateStatus(ctx, &b, nil)
	return err == nil && st.asked()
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
func (r *Reconciler) choose(name string, c choice) { r.chosen[name] = c }

// chooseForRun is choose for a run that starts. A push that arrived after the
// event of the run is newer than it and keeps its choice.
func (r *Reconciler) chooseForRun(b *config.GitOpsBinding, event *WebhookEvent, ref string) {
	if !filtersChoose(b) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.debouncers[b.Name]; ok && d.pushed {
		return
	}
	at := r.now()
	if event != nil && !event.accepted.IsZero() {
		at = event.accepted
	}
	r.choose(b.Name, chosenAt(b, ref, at))
}

// chosenFor is the choice that the status of a binding does not have yet.
func (r *Reconciler) chosenFor(name string) (choice, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.chosen[name]
	return c, ok
}

// recorded drops the choice c, which the status has now; a newer one stays.
func (r *Reconciler) recorded(name string, c choice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.chosen[name] == c {
		delete(r.chosen, name)
	}
}

// recordTimeout bounds one write of a choice, and the writes of recordChosen
// together: a daemon that stops does not wait long for servers that do not answer.
const recordTimeout = 10 * time.Second

// choiceRecorder writes what the pushes of a binding chose into its status.
type choiceRecorder struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	wg       sync.WaitGroup
	retrying bool // a write failed, and one goroutine tries again
}

// startRecord writes the choice of a push at once, before the debounce time: a
// Git host does not send a push again, so a process that is killed must not be
// the only one that knows of it. The channel is closed after the first try. r.mu
// is held, and the reconciler is not closed.
func (r *Reconciler) startRecord(name string) <-chan struct{} {
	rec, ok := r.recorders[name]
	if !ok {
		rec = &choiceRecorder{}
		rec.ctx, rec.cancel = context.WithCancelCause(r.ctx)
		r.recorders[name] = rec
	}
	tried := make(chan struct{})
	rec.wg.Add(1)
	r.wg.Go(func() {
		defer rec.wg.Done()
		err := r.record(rec.ctx, name)
		close(tried)
		if err != nil {
			r.recordAgain(rec, name, err)
		}
	})
	return tried
}

// record writes the choice that the status of a binding does not have yet, if
// there is one.
func (r *Reconciler) record(ctx context.Context, name string) error {
	b, ok := r.binding(name)
	if _, chosen := r.chosenFor(name); !ok || !chosen {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	// The read drops a choice that the status has already.
	if _, err := r.updateStatus(ctx, &b, nil); err != nil {
		return err
	}
	if _, chosen := r.chosenFor(name); !chosen {
		return nil
	}
	_, err := r.updateStatus(ctx, &b, func(*BindingStatus) {})
	return err
}

// recordAgain tries until a write went through, also when the binding is not
// polled. It warns once. Until then the choice counts in this process only.
func (r *Reconciler) recordAgain(rec *choiceRecorder, name string, err error) {
	r.mu.Lock()
	was := rec.retrying
	rec.retrying = true
	r.mu.Unlock()
	if was || rec.ctx.Err() != nil {
		return
	}

	r.logger.Log(LogEntry{BindingName: name, Trigger: triggerWebhook, Phase: "WARN", Error: err.Error(),
		Details: "The tag or branch of the push was not written into the status. It is tried again. Until then only this process knows of it"})
	for {
		select {
		case <-rec.ctx.Done():
			return
		case <-time.After(r.recordEvery):
		}
		if r.record(rec.ctx, name) != nil {
			continue
		}
		r.mu.Lock()
		_, left := r.chosen[name]
		rec.retrying = left
		r.mu.Unlock()
		if !left {
			r.logger.Log(LogEntry{BindingName: name, Trigger: triggerWebhook, Phase: "TRIGGER", Details: "The tag or branch of the push is written into the status now"})
			return
		}
	}
}

// AwaitRecords waits until each push that Schedule accepted had its first try to
// be written into its status, but not longer than a Git host waits for the answer
// of its webhook.
func (r *Reconciler) AwaitRecords(ctx context.Context, tried ...<-chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, r.recordWait)
	defer cancel()
	for _, t := range tried {
		select {
		case <-t:
		case <-ctx.Done():
			return
		}
	}
}

// unfitPush says why the plan would not take a push that the webhook accepted
// before (WebhookEvent.repo), "" when it would.
func unfitPush(b *config.GitOpsBinding, event *WebhookEvent) string {
	switch {
	case event == nil || event.repo == "" || (event.Tag == "" && event.Branch == ""):
		return ""
	case !sameRepo(event.repo, b.EffectiveRepo().URL):
		return "the plan names another repository now"
	case b.Webhook == nil || !bindingMatches(event, b):
		return "the plan no longer lets in its tag or branch"
	}
	return ""
}

// sayLeftOut writes into the status why a push was left out: nobody asked for that.
func (r *Reconciler) sayLeftOut(ctx context.Context, b *config.GitOpsBinding, why string, log func(phase, details string, err error)) {
	r.saveStatus(ctx, b, log, func(st *BindingStatus) {
		st.LastPollError = "a push was left out: " + why
		if waits := followsOf(b, st).waits; waits != "" {
			st.LastPollError = errWaits(waits).Error()
		}
	})
}

// stillPushed tells whether the event of a push still runs its binding when its
// turn comes: the plan and its filters may have changed since, and another process
// may have recorded a newer choice. chose says that the push chose what the
// binding follows when it was accepted.
func (r *Reconciler) stillPushed(ctx context.Context, name string, event *WebhookEvent, chose bool) bool {
	b, ok := r.binding(name)
	if !ok || (event.Tag == "" && event.Branch == "") {
		return true
	}
	log := func(phase, details string, err error) {
		e := LogEntry{BindingName: name, Provider: b.EffectiveProvider(), Trigger: triggerWebhook, Phase: phase, Details: details, CommitSHA: event.CommitSHA}
		if err != nil {
			e.Error = err.Error()
		}
		r.logger.Log(e)
	}
	skip := func(why string) bool {
		log("SKIPPED", why, nil)
		metrics, _ := r.observers()
		metrics.ran(name, "skipped", 0)
		return false
	}
	if why := unfitPush(&b, event); why != "" {
		r.sayLeftOut(ctx, &b, why, log)
		return skip("The push is left out: " + why)
	}
	ref, chooses := chosenRef(&b, event)
	if !chooses {
		return true
	}
	if !chose {
		r.chooseForRun(&b, event, ref)
	}

	st, err := r.updateStatus(ctx, &b, nil)
	if err == nil && ref != followedRef(&b, st) {
		return skip("The binding follows another tag or branch since the push")
	}
	return true // the run reads the status itself, and says so when it cannot
}

// recordChosen writes the choices that no status has yet, at the end of the
// reconciler. The log ends with the process, so the warning goes to its error
// output too.
func (r *Reconciler) recordChosen() {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()

	r.mu.Lock()
	chosen, owed := maps.Clone(r.chosen), maps.Clone(r.owed)
	r.mu.Unlock()
	names := slices.Collect(maps.Keys(chosen))
	for name := range owed {
		if _, ok := chosen[name]; !ok {
			names = append(names, name)
		}
	}
	for _, name := range names {
		b, ok := r.binding(name)
		if !ok {
			continue
		}
		if _, err := r.updateStatus(ctx, &b, func(*BindingStatus) {}); err != nil {
			lost := "The tag or branch of the last push was not written into the status: the next start does not run it unless its webhook is sent again"
			if owed[name] > 0 {
				lost = "The run that was asked for was not written into the status: the next start does not run it unless it is asked for again"
			}
			r.logger.Log(LogEntry{BindingName: name, Provider: b.EffectiveProvider(), Trigger: "shutdown", Phase: "WARN", Details: lost, Error: err.Error()})
			fmt.Fprintf(r.errOut, "[WARN] gitops binding %s: %s: %s\n", name, lost, safeError(err))
		}
	}
}
