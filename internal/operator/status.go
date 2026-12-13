// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Status is the status of a Binding object (design 5.1): the status of its
// binding as the reconciler keeps it, under the JSON names of
// gitops.BindingStatus, the common fields of the controller SDK
// (observedGeneration, observedSpecHash, conditions), and what the operator
// did of the spec.
type Status struct {
	controller.CommonStatus
	gitops.BindingStatus

	// SpecHash is the hash of the spec the binding was registered with,
	// without paused, pause_reason and the requests: a spec of another hash
	// runs the binding.
	SpecHash string `json:"specHash,omitempty"`
	// ResumeRequestServed is the value of resume_request the operator acted
	// on: a new value is a new request. The sync and prune-guarded requests
	// are the reconciler's (BindingStatus.SyncRequestServed,
	// PruneGuardedRequestServed and their pending ones): a run serves them.
	ResumeRequestServed string `json:"resumeRequestServed,omitempty"`
}

// ObjectStatusStore keeps the status of each binding in its Binding object
// (gitops.StatusStore): the operator's runs write it with check-and-set.
// Every write of the operator goes through Update, one at a time per
// object, so that the runs (the binding's status) and the reconciles (the
// common fields, the served requests) keep each other's fields. A write that
// loses the check-and-set (to a writer of the spec, or to another instance)
// is made again from the object as it is now, fenced again: Update runs the
// check-and-set loop itself, the SDK makes one attempt per write.
type ObjectStatusStore struct {
	// Keys gives the object of a binding by its name in the reconciler;
	// false for a binding without one.
	Keys func(bindingName string) (controller.ObjectKey, bool)
	// Fence, when set, is asked right before every write, which is made
	// only when it returns nil: the operator's Leading, so that an instance
	// that no longer leads writes nothing.
	Fence func(ctx context.Context) error

	// objects reads the Binding objects and writes their status, one
	// attempt per write (singleStatusWrite).
	objects *controller.Objects

	mu    sync.Mutex
	locks map[controller.ObjectKey]*objectLock
}

// newObjectStatusStore returns the status store of the Bindings over the
// object API, with keys and fence as ObjectStatusStore.Keys and Fence.
func newObjectStatusStore(objs controller.ObjectsAPI, keys func(string) (controller.ObjectKey, bool), fence func(context.Context) error) (*ObjectStatusStore, error) {
	objects, err := controller.NewNativeObjects(Kind, singleStatusWrite{objs})
	if err != nil {
		return nil, err
	}

	return &ObjectStatusStore{Keys: keys, Fence: fence, objects: objects}, nil
}

// errStatusConflict marks a status write that lost the check-and-set.
var errStatusConflict = errors.New("the status was written by another writer meanwhile")

// singleStatusWrite is the object API with a status write whose
// check-and-set conflict no longer wraps controller.ErrConflict: the SDK's
// Objects.UpdateStatus, which would retry a conflict with the status it
// computed for the old object and without the fence, returns it at once,
// and ObjectStatusStore.Update retries from the current object.
type singleStatusWrite struct{ controller.ObjectsAPI }

func (s singleStatusWrite) UpdateObjectStatus(ctx context.Context, kind controller.Kind, namespace, name string, status map[string]any, cas uint64) (*api.CustomObject, error) {
	out, err := s.ObjectsAPI.UpdateObjectStatus(ctx, kind, namespace, name, status, cas)
	if errors.Is(err, controller.ErrConflict) {
		return nil, statusConflict{err.Error()}
	}

	return out, err
}

// statusConflict is a lost check-and-set of a status write: errStatusConflict
// with the text of the API's error, which it does not wrap.
type statusConflict struct{ text string }

func (e statusConflict) Error() string { return e.text }

func (statusConflict) Is(target error) bool { return target == errStatusConflict }

// maxStatusAttempts bounds the attempts of a status write that loses the
// check-and-set to another writer.
const maxStatusAttempts = 5

// objectLock serializes the writes of one object; users counts those that
// hold or wait for it.
type objectLock struct {
	sync.Mutex
	users int
}

var _ gitops.StatusStore = (*ObjectStatusStore)(nil)

// Load reads the status of a binding; a binding whose object has none, or
// that has no object any more, starts with an empty one.
func (s *ObjectStatusStore) Load(ctx context.Context, b *config.GitOpsBinding) (*gitops.BindingStatus, error) {
	obj, err := s.object(ctx, b.Name)
	if err != nil {
		return nil, err
	}

	st := gitops.BindingStatus{Binding: b.Name}
	if obj == nil {
		return &st, nil
	}

	cur := Status{BindingStatus: st}
	if err := obj.DecodeStatus(&cur); err != nil {
		return nil, fmt.Errorf("the status of the binding %s is not readable: %w", b.Name, err)
	}

	if cur.Binding == "" {
		cur.Binding = b.Name
	}

	return &cur.BindingStatus, nil
}

// Save writes the status of a binding into its object, with the conditions
// its phase gives; the fields another writer set (the observed generation,
// the served requests) stay. A binding whose object is gone, or was created
// anew since it was read, writes nothing and fails nothing: the run belongs
// to a Binding that no longer exists.
func (s *ObjectStatusStore) Save(ctx context.Context, b *config.GitOpsBinding, st *gitops.BindingStatus) error {
	key, ok := s.Keys(b.Name)
	if !ok {
		return nil
	}

	err := s.Update(ctx, key, func(cur *Status) {
		cur.BindingStatus = *st
		cur.setConditions(time.Now())
	})
	if err != nil {
		return fmt.Errorf("writing the status of the binding %s: %w", b.Name, err)
	}

	return nil
}

// Update changes the status of the Binding key: change gets the status as
// the object holds it now and changes it, and the result is written with
// check-and-set. A write that loses the check-and-set reads the object again
// and calls change again, up to maxStatusAttempts times; the fence is asked
// before every attempt. A status that can't be read is given as empty: it
// would block every later write otherwise. A Binding that is gone, or was
// created anew meanwhile, is not written, and that is no error.
func (s *ObjectStatusStore) Update(ctx context.Context, key controller.ObjectKey, change func(*Status)) error {
	unlock := s.lock(key)
	defer unlock()

	// first is the object the first attempt read: a later attempt writes
	// only to it, never to a Binding created anew with its name.
	var first *controller.Object

	for range maxStatusAttempts {
		done, err := s.attempt(ctx, key, &first, change)
		if done || err != nil {
			return err
		}
	}

	return fmt.Errorf("writing the status of the Binding %s: %d attempts lost the check-and-set to other writers: %w",
		key, maxStatusAttempts, controller.ErrConflict)
}

// attempt is one attempt of Update: done is false when the write lost the
// check-and-set. first is the object of the first attempt, which the first
// attempt sets.
func (s *ObjectStatusStore) attempt(ctx context.Context, key controller.ObjectKey, first **controller.Object, change func(*Status)) (bool, error) {
	obj, err := s.objects.Get(ctx, key)
	switch {
	case errors.Is(err, controller.ErrNotFound):
		return true, nil
	case err != nil:
		return true, fmt.Errorf("reading the Binding %s: %w", key, err)
	case *first == nil:
		*first = obj
	case !sameIncarnation(*first, obj):
		// Deleted and created anew meanwhile: the status is not this one's.
		return true, nil
	}

	var cur Status
	if obj.DecodeStatus(&cur) != nil {
		cur = Status{}
	}

	change(&cur)

	if s.Fence != nil {
		if err := s.Fence(ctx); err != nil {
			return true, err
		}
	}

	_, err = s.objects.UpdateStatus(ctx, obj, &cur)
	switch {
	case err == nil, errors.Is(err, controller.ErrNotFound):
		return true, nil
	case errors.Is(err, errStatusConflict):
		return false, nil
	}

	return true, err
}

// sameIncarnation reports whether cur is a later version of obj and not an
// object created anew with its name (as the SDK's UpdateStatus checks its
// retries): the same ID, or without IDs the same CreateIndex.
func sameIncarnation(obj, cur *controller.Object) bool {
	if obj.ID != "" && cur.ID != "" {
		return obj.ID == cur.ID
	}

	return obj.CreateIndex == 0 || obj.CreateIndex == cur.CreateIndex
}

// lock takes the write lock of the object key; the function it returns
// gives it back. The lock of an object nobody holds or waits for is
// dropped.
func (s *ObjectStatusStore) lock(key controller.ObjectKey) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[controller.ObjectKey]*objectLock{}
	}

	l, ok := s.locks[key]
	if !ok {
		l = &objectLock{}
		s.locks[key] = l
	}

	l.users++
	s.mu.Unlock()

	l.Lock()

	return func() {
		l.Unlock()

		s.mu.Lock()
		defer s.mu.Unlock()

		if l.users--; l.users == 0 {
			delete(s.locks, key)
		}
	}
}

// object reads the Binding object of a binding; nil when it has none.
func (s *ObjectStatusStore) object(ctx context.Context, name string) (*controller.Object, error) {
	key, ok := s.Keys(name)
	if !ok {
		return nil, nil
	}

	obj, err := s.objects.Get(ctx, key)
	switch {
	case errors.Is(err, controller.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading the Binding %s: %w", key, err)
	}

	return obj, nil
}

// setConditions sets the standard conditions from the phase of the binding:
// Ready when it is in sync, Progressing while it applies (or a failed run is
// retried), Degraded when it stopped retrying. The message of a failure is
// the binding's last error, which the reconciler keeps free of secrets. A
// binding whose deployments wait for approval is not Ready (the reason
// AwaitingApproval, the message names the releases and deployments) and not
// Progressing: it waits for an operator.
func (s *Status) setConditions(now time.Time) {
	ready := controller.Condition{Type: controller.ConditionReady, Status: controller.ConditionFalse, Reason: s.Phase}
	progressing := controller.Condition{Type: controller.ConditionProgressing, Status: controller.ConditionFalse, Reason: s.Phase}
	degraded := controller.Condition{Type: controller.ConditionDegraded, Status: controller.ConditionFalse, Reason: s.Phase}

	switch s.Phase {
	case gitops.PhaseInSync:
		ready.Status = controller.ConditionTrue
		if len(s.Held) > 0 {
			ready.Message = "held for a person (" + config.FederationPruneCommand + "): " + strings.Join(s.Held, ", ")
		}
		if s.Older != "" {
			// The plan of the older package changes nothing.
			ready.Message = strings.TrimPrefix(ready.Message+"; "+s.Older, "; ")
		}
	case gitops.PhaseApplying:
		progressing.Status = controller.ConditionTrue
	case gitops.PhaseOutOfSync:
		ready.Message = "the last run left changes to apply"
		if s.TakesOver != "" {
			ready.Message += "; " + s.TakesOver
		}
		if s.Older != "" {
			ready.Message += "; " + s.Older
		}
		if s.RejectedCommit != "" {
			ready.Message = "a deployment of the commit " + s.RejectedCommit + " was " + s.RejectedText() + "; a new commit or a sync submits it again"
		}
	case gitops.PhaseAwaitingApproval:
		waiting := make([]string, 0, len(s.AwaitingApproval))
		for i := range s.AwaitingApproval {
			waiting = append(waiting, s.AwaitingApproval[i].String())
		}
		ready.Message = "the deployments wait for approval: " + strings.Join(waiting, ", ")
	case gitops.PhaseFailed:
		ready.Message = s.LastError
		if s.Retryable {
			progressing.Status = controller.ConditionTrue
			progressing.Message = "the run is retried"
		}
		// A wait for what the servers get by themselves: how long by now.
		if w := s.Waiting(); w != "" {
			ready.Message += " (" + w + ")"
			progressing.Message += ": " + w
		}
	case gitops.PhaseDegraded:
		ready.Message = s.LastError
		degraded.Status, degraded.Message = controller.ConditionTrue, s.LastError
	case gitops.PhasePaused:
		ready.Message = s.PauseReason
	default:
		ready.Status, ready.Reason = controller.ConditionUnknown, "NotRun"
		progressing.Reason, degraded.Reason = "NotRun", "NotRun"
	}

	// A request that ended without what it asked for is said in any phase.
	if s.RequestEnded != "" && ready.Status != controller.ConditionUnknown {
		ready.Message = strings.TrimPrefix(ready.Message+"; "+s.RequestEnded, "; ")
	}

	for _, c := range []controller.Condition{ready, progressing, degraded} {
		s.SetCondition(c, now)
	}
}

// setInvalid sets the status of a Binding whose spec is invalid: Degraded
// with the error, Ready and Degraded for the reason InvalidSpec.
func (s *Status) setInvalid(msg string, now time.Time) {
	s.Phase, s.LastError = gitops.PhaseDegraded, msg
	s.setConditions(now)

	for _, typ := range []string{controller.ConditionReady, controller.ConditionDegraded} {
		if c := s.Condition(typ); c != nil {
			c.Reason = reasonInvalidSpec
			s.SetCondition(*c, now)
		}
	}
}

// invalidSpec reports whether the status is that of an invalid spec
// (setInvalid).
func (s *Status) invalidSpec() bool {
	c := s.Condition(controller.ConditionDegraded)
	return s.Phase == gitops.PhaseDegraded && c != nil && c.Reason == reasonInvalidSpec
}
