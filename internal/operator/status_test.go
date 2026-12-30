// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/fake"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// statusFixture is a fake backend with the Binding norca-system/platform and
// a status store over it.
func statusFixture(t *testing.T) (*fake.Backend, *ObjectStatusStore, *config.GitOpsBinding) {
	t.Helper()

	backend := fake.New()
	backend.PutObject(&api.CustomObject{Group: Kind.Group, Kind: Kind.Kind, Namespace: "norca-system", Name: "platform",
		Spec: map[string]any{"published": map[string]any{"source": "norca/nats"}}})

	b := &config.GitOpsBinding{Name: BindingName("norca-system", "platform")}

	store, err := newObjectStatusStore(backend, func(name string) (controller.ObjectKey, bool) {
		if name != b.Name {
			return controller.ObjectKey{}, false
		}

		return controller.ObjectKey{Namespace: "norca-system", Name: "platform"}, true
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	return backend, store, b
}

// storedStatus is the status of the Binding as the server keeps it.
func storedStatus(t *testing.T, backend *fake.Backend) Status {
	t.Helper()

	obj := backend.GetObject(Kind, "norca-system", "platform")
	if obj == nil {
		t.Fatal("the Binding is gone")
	}

	raw, err := json.Marshal(obj.Status)
	if err != nil {
		t.Fatal(err)
	}

	var s Status
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}

	return s
}

func TestObjectStatusStore_RoundTrip(t *testing.T) {
	t.Parallel()

	backend, store, b := statusFixture(t)

	// A Binding without a status starts with an empty one.
	st, err := store.Load(t.Context(), b)
	if err != nil || !reflect.DeepEqual(st, &gitops.BindingStatus{Binding: b.Name}) {
		t.Fatalf("Load of a new Binding = %+v, %v", st, err)
	}

	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	want := &gitops.BindingStatus{
		Binding: b.Name, Phase: gitops.PhaseInSync,
		LastSeenCommit: "c2", LastAppliedCommit: "c2", PreviousAppliedCommit: "c1", LastGoodCommit: "c2",
		LastApplied: now, LastRun: now, Updated: now, LastOperation: "op-1",
		Stacks: []gitops.StackOutcome{{Stack: "workbook-shared", Namespace: "default", Outcome: gitops.OutcomeInSync}},
	}

	if err := store.Save(t.Context(), b, want); err != nil {
		t.Fatal(err)
	}

	got, err := store.Load(t.Context(), b)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Load after Save = %+v, %v; want %+v", got, err, want)
	}

	// The JSON names of the binding's status are kept.
	obj := backend.GetObject(Kind, "norca-system", "platform")
	if obj.Status["lastAppliedCommit"] != "c2" || obj.Status["phase"] != gitops.PhaseInSync {
		t.Errorf("status = %v", obj.Status)
	}

	s := storedStatus(t, backend)
	if !s.IsTrue(controller.ConditionReady) || s.IsTrue(controller.ConditionDegraded) || s.IsTrue(controller.ConditionProgressing) {
		t.Errorf("conditions of InSync = %+v", s.Conditions)
	}

	// Degraded: the Degraded condition, the error as its message.
	want.Phase, want.LastError, want.ConsecutiveFailures = gitops.PhaseDegraded, "the plan failed", 3
	if err := store.Save(t.Context(), b, want); err != nil {
		t.Fatal(err)
	}

	s = storedStatus(t, backend)
	degraded := s.Condition(controller.ConditionDegraded)
	if s.IsTrue(controller.ConditionReady) || degraded == nil || degraded.Status != controller.ConditionTrue || degraded.Message != "the plan failed" {
		t.Errorf("conditions of Degraded = %+v", s.Conditions)
	}

	// Applying is progressing, not ready.
	want.Phase = gitops.PhaseApplying
	if err := store.Save(t.Context(), b, want); err != nil {
		t.Fatal(err)
	}

	if s = storedStatus(t, backend); !s.IsTrue(controller.ConditionProgressing) || s.IsTrue(controller.ConditionReady) || s.IsTrue(controller.ConditionDegraded) {
		t.Errorf("conditions of Applying = %+v", s.Conditions)
	}

	// AwaitingApproval waits for an operator: not ready, not progressing,
	// not degraded; Ready names the deployments that wait.
	want.Phase, want.LastError, want.ConsecutiveFailures = gitops.PhaseAwaitingApproval, "", 0
	want.ApprovalCommit = "c3"
	want.AwaitingApproval = []gitops.GatedRelease{{Stack: "workbook-ns-apps", Namespace: "apps", Release: "web", Revision: 4,
		Deployments: []gitops.WaitingDeployment{{Job: "web", ID: "0b5e9f3c"}}}}
	if err := store.Save(t.Context(), b, want); err != nil {
		t.Fatal(err)
	}

	s = storedStatus(t, backend)
	ready := s.Condition(controller.ConditionReady)
	if ready == nil || ready.Status != controller.ConditionFalse || ready.Reason != gitops.PhaseAwaitingApproval ||
		ready.Message != "the deployments wait for approval: apps/web (deployment 0b5e9f3c of the job web)" ||
		s.IsTrue(controller.ConditionProgressing) || s.IsTrue(controller.ConditionDegraded) {
		t.Errorf("conditions of AwaitingApproval = %+v", s.Conditions)
	}

	if got, err := store.Load(t.Context(), b); err != nil || !reflect.DeepEqual(got.AwaitingApproval, want.AwaitingApproval) || got.ApprovalCommit != "c3" {
		t.Errorf("Load of AwaitingApproval = %+v, %v", got, err)
	}

	// A rejection leaves it OutOfSync, and Ready says why; so does a
	// deployment a newer version replaced.
	want.Phase, want.AwaitingApproval, want.ApprovalCommit, want.RejectedCommit, want.RejectedReason = gitops.PhaseOutOfSync, nil, "", "c3", "Rejected"
	if err := store.Save(t.Context(), b, want); err != nil {
		t.Fatal(err)
	}

	if ready = storedStatus(t, backend).Condition(controller.ConditionReady); ready == nil || ready.Status != controller.ConditionFalse ||
		ready.Message != "a deployment of the commit c3 was rejected; the binding waits for a new commit or a sync, which runs the branch or ref of the spec" {
		t.Errorf("Ready after a rejection = %+v", ready)
	}

	want.RejectedReason = "Superseded"
	if err := store.Save(t.Context(), b, want); err != nil {
		t.Fatal(err)
	}

	if ready = storedStatus(t, backend).Condition(controller.ConditionReady); ready == nil ||
		ready.Message != "a deployment of the commit c3 was replaced by a newer version; the binding waits for a new commit or a sync, which runs the branch or ref of the spec" {
		t.Errorf("Ready after a supersede = %+v", ready)
	}
}

// The common fields another writer set (the observed generation of the
// reconcile) stay when a run saves the binding's status.
func TestObjectStatusStore_KeepsCommonStatus(t *testing.T) {
	t.Parallel()

	backend, store, b := statusFixture(t)

	obj, err := store.objects.Get(t.Context(), controller.ObjectKey{Namespace: "norca-system", Name: "platform"})
	if err != nil {
		t.Fatal(err)
	}

	var first Status
	first.Observe(obj)

	if _, err := store.objects.UpdateStatus(t.Context(), obj, &first); err != nil {
		t.Fatal(err)
	}

	if err := store.Save(t.Context(), b, &gitops.BindingStatus{Binding: b.Name, Phase: gitops.PhaseOutOfSync}); err != nil {
		t.Fatal(err)
	}

	if s := storedStatus(t, backend); s.ObservedGeneration != obj.Generation || s.Phase != gitops.PhaseOutOfSync {
		t.Errorf("status = %+v, want generation %d and OutOfSync", s, obj.Generation)
	}
}

// The writes of the reconcile (Update) and of the runs (Save) keep each
// other's fields: the served requests stay when a run saves, the binding's
// status stays when the reconcile writes.
func TestObjectStatusStore_UpdateKeepsTheOtherFields(t *testing.T) {
	t.Parallel()

	backend, store, b := statusFixture(t)
	key := controller.ObjectKey{Namespace: "norca-system", Name: "platform"}

	if err := store.Save(t.Context(), b, &gitops.BindingStatus{Binding: b.Name, Phase: gitops.PhaseInSync, LastAppliedCommit: "c1"}); err != nil {
		t.Fatal(err)
	}

	err := store.Update(t.Context(), key, func(st *Status) {
		st.ResumeRequestServed, st.SpecHash = "s1", "h1"
	})
	if err != nil {
		t.Fatal(err)
	}

	if s := storedStatus(t, backend); s.LastAppliedCommit != "c1" || s.Phase != gitops.PhaseInSync || s.ResumeRequestServed != "s1" {
		t.Fatalf("status after the update %+v", s)
	}

	if err := store.Save(t.Context(), b, &gitops.BindingStatus{Binding: b.Name, Phase: gitops.PhaseApplying}); err != nil {
		t.Fatal(err)
	}

	if s := storedStatus(t, backend); s.ResumeRequestServed != "s1" || s.SpecHash != "h1" || s.Phase != gitops.PhaseApplying {
		t.Fatalf("status after the save %+v", s)
	}
}

// A fence that refuses (the operator no longer leads) stops every write.
func TestObjectStatusStore_Fence(t *testing.T) {
	t.Parallel()

	backend, store, b := statusFixture(t)
	refused := errors.New("not the leader")
	store.Fence = func(context.Context) error { return refused }

	if err := store.Save(t.Context(), b, &gitops.BindingStatus{Binding: b.Name, Phase: gitops.PhaseFailed}); !errors.Is(err, refused) {
		t.Fatalf("Save = %v, want the fence's error", err)
	}

	err := store.Update(t.Context(), controller.ObjectKey{Namespace: "norca-system", Name: "platform"}, func(st *Status) { st.SpecHash = "h" })
	if !errors.Is(err, refused) {
		t.Fatalf("Update = %v, want the fence's error", err)
	}

	if n := backend.Calls("UpdateObjectStatus"); n != 0 {
		t.Fatalf("%d status writes", n)
	}
}

// writeMeanwhile is a change of Update that, at its first call, has another
// writer (another instance, or the run beside the reconcile) write the
// status of the Binding first, with theirs as its served sync request; then
// it sets its own field, the spec hash mine.
func writeMeanwhile(t *testing.T, backend *fake.Backend, calls *int) func(*Status) {
	t.Helper()

	other, err := controller.NewNativeObjects(Kind, backend)
	if err != nil {
		t.Fatal(err)
	}

	key := controller.ObjectKey{Namespace: "norca-system", Name: "platform"}

	return func(st *Status) {
		*calls++
		if *calls == 1 {
			obj, err := other.Get(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}

			var theirs Status
			_ = obj.DecodeStatus(&theirs)
			theirs.ResumeRequestServed = "theirs"

			if _, err := other.UpdateStatus(t.Context(), obj, &theirs); err != nil {
				t.Fatal(err)
			}
		}

		st.SpecHash = "mine"
	}
}

// A write that loses the check-and-set to another writer is computed again
// from the object as it is now: both writers keep their fields.
func TestObjectStatusStore_ConflictKeepsBothWriters(t *testing.T) {
	t.Parallel()

	backend, store, _ := statusFixture(t)

	var calls int

	if err := store.Update(t.Context(), controller.ObjectKey{Namespace: "norca-system", Name: "platform"}, writeMeanwhile(t, backend, &calls)); err != nil {
		t.Fatal(err)
	}

	if s := storedStatus(t, backend); s.ResumeRequestServed != "theirs" || s.SpecHash != "mine" {
		t.Fatalf("status %+v: want the field of each writer", s)
	}

	if calls != 2 {
		t.Fatalf("the change was made %d times, want 2 (once per attempt)", calls)
	}
}

// Every attempt of a write is fenced: an instance that lost its lease while
// it retried a conflict writes nothing more.
func TestObjectStatusStore_LostLeaseStopsTheRetry(t *testing.T) {
	t.Parallel()

	backend, store, _ := statusFixture(t)
	refused := errors.New("not the leader")

	var fences int

	store.Fence = func(context.Context) error {
		if fences++; fences > 1 {
			return refused
		}

		return nil
	}

	var calls int

	err := store.Update(t.Context(), controller.ObjectKey{Namespace: "norca-system", Name: "platform"}, writeMeanwhile(t, backend, &calls))
	if !errors.Is(err, refused) {
		t.Fatalf("Update = %v, want the fence's error", err)
	}

	if s := storedStatus(t, backend); s.SpecHash == "mine" || s.ResumeRequestServed != "theirs" {
		t.Fatalf("status %+v: a write after the lease was gone", s)
	}

	if fences != 2 {
		t.Fatalf("the fence was asked %d times, want 2 (once per attempt)", fences)
	}
}

// A Binding deleted and created anew while a write retried its conflict is
// not written: the status was computed for the object that is gone.
func TestObjectStatusStore_RecreatedWhileRetrying(t *testing.T) {
	t.Parallel()

	backend, store, _ := statusFixture(t)

	var calls int

	err := store.Update(t.Context(), controller.ObjectKey{Namespace: "norca-system", Name: "platform"}, func(st *Status) {
		if calls++; calls == 1 {
			backend.RemoveObject(Kind, "norca-system", "platform")
			backend.PutObject(&api.CustomObject{Group: Kind.Group, Kind: Kind.Kind, Namespace: "norca-system", Name: "platform",
				Spec: map[string]any{"published": map[string]any{"source": "norca/other"}}})
		}

		st.SpecHash = "mine"
	})
	if err != nil {
		t.Fatal(err)
	}

	if s := storedStatus(t, backend); s.SpecHash != "" {
		t.Fatalf("the new Binding got the status of the old one: %+v", s)
	}

	if calls != 1 {
		t.Fatalf("the change was made %d times for the new Binding, want once (for the old one)", calls)
	}
}

// Conflicts without an end give up after a bounded number of attempts with
// an error of a conflict.
func TestObjectStatusStore_ConflictsAreBounded(t *testing.T) {
	t.Parallel()

	backend, store, _ := statusFixture(t)
	key := controller.ObjectKey{Namespace: "norca-system", Name: "platform"}

	other, err := controller.NewNativeObjects(Kind, backend)
	if err != nil {
		t.Fatal(err)
	}

	var calls int

	err = store.Update(t.Context(), key, func(st *Status) {
		calls++

		obj, err := other.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := other.UpdateStatus(t.Context(), obj, &Status{ResumeRequestServed: strconv.Itoa(calls)}); err != nil {
			t.Fatal(err)
		}

		st.SpecHash = "mine"
	})
	if !errors.Is(err, controller.ErrConflict) {
		t.Fatalf("Update = %v, want a conflict", err)
	}

	if calls != maxStatusAttempts {
		t.Fatalf("%d attempts, want %d", calls, maxStatusAttempts)
	}
}

// A run of a Binding deleted meanwhile saves nothing and fails nothing.
func TestObjectStatusStore_DeletedObject(t *testing.T) {
	t.Parallel()

	backend, store, b := statusFixture(t)
	backend.RemoveObject(Kind, "norca-system", "platform")

	if err := store.Save(t.Context(), b, &gitops.BindingStatus{Binding: b.Name, Phase: gitops.PhaseFailed}); err != nil {
		t.Fatalf("Save after the delete: %v", err)
	}

	if n := backend.Calls("UpdateObjectStatus"); n != 0 || backend.GetObject(Kind, "norca-system", "platform") != nil {
		t.Errorf("a status was written: %d writes", n)
	}

	if st, err := store.Load(t.Context(), b); err != nil || st.Phase != "" {
		t.Errorf("Load after the delete = %+v, %v", st, err)
	}

	// A binding the store knows no object of: the same.
	other := &config.GitOpsBinding{Name: "norca-system.other"}
	if err := store.Save(t.Context(), other, &gitops.BindingStatus{Phase: gitops.PhaseFailed}); err != nil || backend.Calls("UpdateObjectStatus") != 0 {
		t.Errorf("Save of an unknown binding: %v", err)
	}
}

// A change of the status of a binding is made on the status as the object holds
// it when it is written: what another instance wrote meanwhile stays.
func TestObjectStatusStore_ChangeKeepsAnotherWriter(t *testing.T) {
	t.Parallel()

	backend, store, b := statusFixture(t)

	_, other, _ := statusFixture(t)
	other.objects = store.objects

	calls := 0

	st, err := gitops.UpdateStatus(t.Context(), store, b, func(st *gitops.BindingStatus) {
		if calls++; calls == 1 {
			if _, err := gitops.UpdateStatus(t.Context(), other, b, func(st *gitops.BindingStatus) { st.FollowedRef = "refs/tags/v1" }); err != nil {
				t.Fatal(err)
			}
		}

		st.Pause("incident")
	})
	if err != nil {
		t.Fatal(err)
	}

	if s := storedStatus(t, backend); !s.Paused || s.FollowedRef != "refs/tags/v1" || st.FollowedRef != "refs/tags/v1" || calls != 2 {
		t.Fatalf("after %d calls: status %+v, returned %+v", calls, s.BindingStatus, st)
	}
}

// Save puts a status in the place of the one of a binding, as a run does.
func (s *ObjectStatusStore) Save(ctx context.Context, b *config.GitOpsBinding, st *gitops.BindingStatus) error {
	_, err := s.Change(ctx, b, func(cur *gitops.BindingStatus) { *cur = *st })
	return err
}

// The status of a binding that can't be read is not written over by a run: it
// may say that the binding is paused.
func TestObjectStatusStore_AStatusThatIsNotReadable(t *testing.T) {
	t.Parallel()

	backend, store, b := statusFixture(t)
	obj := backend.GetObject(Kind, "norca-system", "platform")

	if _, err := backend.UpdateObjectStatus(t.Context(), Kind, "norca-system", "platform", map[string]any{"paused": "yes"}, obj.ModifyIndex); err != nil {
		t.Fatal(err)
	}

	before := backend.Calls("UpdateObjectStatus")

	if err := store.Save(t.Context(), b, &gitops.BindingStatus{Binding: b.Name}); err == nil || backend.Calls("UpdateObjectStatus") != before {
		t.Fatalf("error %v, %d writes", err, backend.Calls("UpdateObjectStatus"))
	}
}

// A change sees the name of the binding also when its Binding has no status yet, and
// when the Binding is gone.
func TestObjectStatusStore_ChangeOfNoStatus(t *testing.T) {
	t.Parallel()

	_, store, b := statusFixture(t)
	for _, name := range []string{b.Name, "gone"} {
		var seen string

		st, err := store.Change(t.Context(), &config.GitOpsBinding{Name: name}, func(st *gitops.BindingStatus) {
			seen = st.Binding
			st.Pause("incident")
		})
		if err != nil || seen != name || st == nil || st.Binding != name || !st.Paused {
			t.Errorf("%s: seen %q, %+v, %v", name, seen, st, err)
		}
	}
}
