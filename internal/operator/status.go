// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/controller"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Status is the status of a Binding object (design 5.1): the status of its
// binding as the reconciler keeps it, under the JSON names of
// gitops.BindingStatus, and the common fields of the controller SDK
// (observedGeneration, observedSpecHash, conditions).
type Status struct {
	controller.CommonStatus
	gitops.BindingStatus
}

// ObjectStatusStore keeps the status of each binding in its Binding object
// (gitops.StatusStore): the operator's runs write it with check-and-set.
type ObjectStatusStore struct {
	// Objects reads and writes the Binding objects.
	Objects *controller.Objects
	// Keys gives the object of a binding by its name in the reconciler;
	// false for a binding without one.
	Keys func(bindingName string) (controller.ObjectKey, bool)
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
// its phase gives; the common fields another writer set (the observed
// generation) stay. A binding whose object is gone, or was created anew
// since it was read, writes nothing and fails nothing: the run belongs to a
// Binding that no longer exists.
func (s *ObjectStatusStore) Save(ctx context.Context, b *config.GitOpsBinding, st *gitops.BindingStatus) error {
	obj, err := s.object(ctx, b.Name)
	if err != nil || obj == nil {
		return err
	}

	// A status that can't be read is replaced: it would block every later
	// write otherwise.
	var cur Status
	if obj.DecodeStatus(&cur) != nil {
		cur = Status{}
	}

	next := Status{CommonStatus: cur.CommonStatus, BindingStatus: *st}
	next.setConditions(time.Now())

	_, err = s.Objects.UpdateStatus(ctx, obj, &next)
	switch {
	case errors.Is(err, controller.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("writing the status of the binding %s: %w", b.Name, err)
	}

	return nil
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
