// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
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

	objects, err := controller.NewNativeObjects(Kind, backend)
	if err != nil {
		t.Fatal(err)
	}

	b := &config.GitOpsBinding{Name: BindingName("norca-system", "platform")}
	store := &ObjectStatusStore{Objects: objects, Keys: func(name string) (controller.ObjectKey, bool) {
		if name != b.Name {
			return controller.ObjectKey{}, false
		}

		return controller.ObjectKey{Namespace: "norca-system", Name: "platform"}, true
	}}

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
		Stacks: []gitops.StackOutcome{{Stack: "workbook-global", Namespace: "default", Outcome: gitops.OutcomeInSync}},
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
}

// The common fields another writer set (the observed generation of the
// reconcile) stay when a run saves the binding's status.
func TestObjectStatusStore_KeepsCommonStatus(t *testing.T) {
	t.Parallel()

	backend, store, b := statusFixture(t)

	obj, err := store.Objects.Get(t.Context(), controller.ObjectKey{Namespace: "norca-system", Name: "platform"})
	if err != nil {
		t.Fatal(err)
	}

	var first Status
	first.Observe(obj)

	if _, err := store.Objects.UpdateStatus(t.Context(), obj, &first); err != nil {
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
		st.SyncRequestServed, st.SpecHash = "s1", "h1"
	})
	if err != nil {
		t.Fatal(err)
	}

	if s := storedStatus(t, backend); s.LastAppliedCommit != "c1" || s.Phase != gitops.PhaseInSync || s.SyncRequestServed != "s1" {
		t.Fatalf("status after the update %+v", s)
	}

	if err := store.Save(t.Context(), b, &gitops.BindingStatus{Binding: b.Name, Phase: gitops.PhaseApplying}); err != nil {
		t.Fatal(err)
	}

	if s := storedStatus(t, backend); s.SyncRequestServed != "s1" || s.SpecHash != "h1" || s.Phase != gitops.PhaseApplying {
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
