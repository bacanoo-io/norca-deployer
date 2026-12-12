// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca-deployer/internal/federation"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// bindingServer answers the Binding federation of norca-system with the
// status the operator keeps (status; nil: the object does not exist), and
// every other request, the Binding of another namespace too, with code.
func bindingServer(t *testing.T, status *gitops.BindingStatus, code int) *federation.Client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/object/gitops.norca.io/Binding/federation" ||
			r.URL.Query().Get("namespace") != "norca-system" || status == nil {
			http.Error(w, "object not found", code)

			return
		}

		raw, err := json.Marshal(status)
		if err != nil {
			t.Error(err)
		}

		var st map[string]any
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Error(err)
		}

		obj := api.CustomObject{
			Group: "gitops.norca.io", Kind: "Binding", Namespace: "norca-system", Name: "federation",
			Spec:   map[string]any{"federation": map[string]any{"trusted_keys": []string{"k"}}},
			Status: st,
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(obj) // the client reports a broken answer
	}))
	t.Cleanup(srv.Close)

	cfg := api.DefaultConfig()
	cfg.Address = srv.URL
	cfg.SecretID = ""

	c, err := federation.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// Binding reads the status of the Binding federation of norca-system under
// the keys the operator writes it with.
func TestClient_Binding(t *testing.T) {
	t.Parallel()

	c := bindingServer(t, &gitops.BindingStatus{
		Binding:           "norca-system.federation",
		Phase:             gitops.PhaseOutOfSync,
		LastAppliedCommit: "e1.v2-aaaaaaaaaaaa",
		LastError:         "not signed",
		Held:              []string{"namespace/team: namespace"},
		TakesOver:         "norca-system/base: namespace/team",
	}, http.StatusNotFound)

	got, err := c.Binding(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if got == nil || got.Phase != "OutOfSync" || got.LastAppliedCommit != "e1.v2-aaaaaaaaaaaa" || got.LastError != "not signed" ||
		!slices.Equal(got.Held, []string{"namespace/team: namespace"}) {
		t.Fatalf("binding %+v", got)
	}

	// An object the operator has written no status into yet.
	got, err = bindingServer(t, &gitops.BindingStatus{}, http.StatusNotFound).Binding(t.Context())
	if err != nil || got == nil || got.Phase != "" {
		t.Fatalf("binding without a status: %+v, %v", got, err)
	}
}

// No Binding object is no binding, and no error; a refusal of the token is
// ErrBindingForbidden; any other answer is an error.
func TestClient_BindingMissing(t *testing.T) {
	t.Parallel()

	got, err := bindingServer(t, nil, http.StatusNotFound).Binding(t.Context())
	if err != nil || got != nil {
		t.Fatalf("missing object: %+v, %v", got, err)
	}

	got, err = bindingServer(t, nil, http.StatusForbidden).Binding(t.Context())
	if !errors.Is(err, federation.ErrBindingForbidden) || got != nil {
		t.Fatalf("forbidden: %+v, %v", got, err)
	}

	got, err = bindingServer(t, nil, http.StatusInternalServerError).Binding(t.Context())
	if err == nil || errors.Is(err, federation.ErrBindingForbidden) || got != nil {
		t.Fatalf("server error: %+v, %v", got, err)
	}
}
