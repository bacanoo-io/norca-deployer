// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// APISecrets reads a secret of the namespace asked, through the API of the
// local agent; a missing one is an error that names the path.
func TestAPISecrets_ReadSecret(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/secret/gitops/web/token" || r.URL.Query().Get("namespace") != "team-a" {
			http.Error(w, "secret not found", http.StatusNotFound)
			return
		}

		_, _ = w.Write([]byte(`{"Version": 2, "Items": {"token": "t-1"}}`))
	}))
	t.Cleanup(srv.Close)

	conf := api.DefaultConfig()
	conf.Address = srv.URL

	client, err := api.NewClient(conf)
	if err != nil {
		t.Fatal(err)
	}

	s := &APISecrets{Client: client}

	items, err := s.ReadSecret(t.Context(), "team-a", "gitops/web/token")
	if err != nil || items["token"] != "t-1" {
		t.Fatalf("ReadSecret = %v, %v", items, err)
	}

	_, err = s.ReadSecret(t.Context(), "team-b", "gitops/web/token")
	if !errors.Is(err, api.ErrSecretNotFound) || !strings.Contains(err.Error(), "gitops/web/token") {
		t.Fatalf("a secret of another namespace: %v", err)
	}
}
