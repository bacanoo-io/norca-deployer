// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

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
	// SyncRequestServed and ResumeRequestServed are the values of
	// sync_request and resume_request the operator acted on: a new value is
	// a new request.
	SyncRequestServed   string `json:"syncRequestServed,omitempty"`
	ResumeRequestServed string `json:"resumeRequestServed,omitempty"`
}

// ObjectStatusStore keeps the status of each binding in its Binding object
// (gitops.StatusStore): the operator's runs write it with check-and-set.
// Every write of the operator goes through Update, one at a time per
// object, so that the runs (the binding's status) and the reconciles (the
// common fields, the served requests) keep each other's fields: a
// check-and-set conflict can then only come from a writer of the spec, and
// the status the SDK writes again on the newer object is still the merged
// one.
type ObjectStatusStore struct {
	// Objects reads and writes the Binding objects.
	Objects *controller.Objects
	// Keys gives the object of a binding by its name in the reconciler;
	// false for a binding without one.
	Keys func(bindingName string) (controller.ObjectKey, bool)
	// Fence, when set, is asked right before every write, which is made
	// only when it returns nil: the operator's Leading, so that an instance
	// that no longer leads writes nothing.
	Fence func(ctx context.Context) error

	mu    sync.Mutex
	locks map[controller.ObjectKey]*objectLock
}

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
// check-and-set. A status that can't be read is given as empty: it would
// block every later write otherwise. A Binding that is gone, or was created
// anew meanwhile, is not written, and that is no error.
func (s *ObjectStatusStore) Update(ctx context.Context, key controller.ObjectKey, change func(*Status)) error {
	unlock := s.lock(key)
	defer unlock()

	obj, err := s.Objects.Get(ctx, key)
	switch {
	case errors.Is(err, controller.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("reading the Binding %s: %w", key, err)
	}

	var cur Status
	if obj.DecodeStatus(&cur) != nil {
		cur = Status{}
	}

	change(&cur)

	if s.Fence != nil {
		if err := s.Fence(ctx); err != nil {
			return err
		}
	}

	_, err = s.Objects.UpdateStatus(ctx, obj, &cur)
	if err != nil && !errors.Is(err, controller.ErrNotFound) {
		return err
	}

	return nil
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

	obj, err := s.Objects.Get(ctx, key)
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
// the binding's last error, which the reconciler keeps free of secrets.
func (s *Status) setConditions(now time.Time) {
	ready := controller.Condition{Type: controller.ConditionReady, Status: controller.ConditionFalse, Reason: s.Phase}
	progressing := controller.Condition{Type: controller.ConditionProgressing, Status: controller.ConditionFalse, Reason: s.Phase}
	degraded := controller.Condition{Type: controller.ConditionDegraded, Status: controller.ConditionFalse, Reason: s.Phase}

	switch s.Phase {
	case gitops.PhaseInSync:
		ready.Status = controller.ConditionTrue
	case gitops.PhaseApplying:
		progressing.Status = controller.ConditionTrue
	case gitops.PhaseOutOfSync:
		ready.Message = "the last run left changes to apply"
	case gitops.PhaseFailed:
		ready.Message = s.LastError
		if s.Retryable {
			progressing.Status = controller.ConditionTrue
			progressing.Message = "the run is retried"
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
