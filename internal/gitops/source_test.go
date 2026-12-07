// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// registryNorca answers the stack detail and the syncs of a registry on
// top of the fake cluster; version is what a constraint resolves to.
type registryNorca struct {
	*fakeNorca
	mu       sync.Mutex
	version  string
	versions []string // the version queries of the stack detail
	synced   int
}

func (s *registryNorca) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	u, _ := url.Parse(path)
	switch {
	case u.Path == "/v1/rigger/registry/global/stack":
		s.mu.Lock()
		defer s.mu.Unlock()
		s.versions = append(s.versions, u.Query().Get("version"))
		if u.Query().Get("name") != "acme/data-platform" {
			return http.StatusNotFound, "no such stack", nil
		}
		v := s.version
		if q := u.Query().Get("version"); q != "" && !strings.HasPrefix(q, "~>") {
			v = q
		}
		return http.StatusOK, `{"Source":"acme/data-platform","Metadata":{"name":"data-platform","version":"` + v + `"}}`, nil
	case u.Path == "/v1/rigger/registry/global/sync":
		s.mu.Lock()
		s.synced++
		s.mu.Unlock()
		return http.StatusOK, "{}", nil
	}
	return s.fakeNorca.API(ctx, method, path, body)
}

func sourceBinding() *config.GitOpsBinding {
	return &config.GitOpsBinding{Name: "data", Namespace: "production", Source: "acme/data-platform", Version: "~> 1.2",
		Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
}

// A run of a published stack resolves the constraint and sends source and
// the exact version, no files; mode apply needs no verify block, since the
// servers check the signatures of the stack.
func TestRunner_SourceBinding(t *testing.T) {
	api := &registryNorca{fakeNorca: &fakeNorca{}, version: "1.2.7"}
	b := sourceBinding()

	res, err := (&Runner{Client: api}).Run(t.Context(), b, FetchOptionsFor(b), map[string]any{"tier": "prod"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeApplied || res.Commit != "1.2.7" {
		t.Fatalf("result %+v", res)
	}
	for _, req := range api.fakeNorca.asked() {
		var body struct {
			Source, Version string
			Files           []byte
			ValuesJSON      json.RawMessage
		}
		if err := json.Unmarshal(mustJSON(t, req.Keys), &body); err != nil {
			t.Fatal(err)
		}
		if body.Source != "acme/data-platform" || body.Version != "1.2.7" || body.Files != nil || string(body.ValuesJSON) != `{"tier":"prod"}` {
			t.Fatalf("%s: body %+v", req.Path, body)
		}
	}

	// A pinned version (the one a poll saw, or a rollback names) is asked
	// for as it is.
	opts := FetchOptionsFor(b)
	opts.CommitSHA = "1.2.3"
	if res, err := (&Runner{Client: api}).Run(t.Context(), b, opts, nil); err != nil || res.Commit != "1.2.3" {
		t.Fatalf("pinned: %+v, %v", res, err)
	}

	b.Source = "acme/nothing"
	if _, err := (&Runner{Client: api}).Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "resolving the stack acme/nothing of the registry global") {
		t.Fatalf("unknown stack: %v", err)
	}
}

// The poll of a published stack resolves its constraint, after a sync of
// the registry when sync_registries names it, and runs a version it has
// not applied.
func TestReconciler_PollsAPublishedStack(t *testing.T) {
	api := &registryNorca{fakeNorca: &fakeNorca{}, version: "1.2.7"}
	store := &MemoryStore{}
	r := NewReconciler(nil, api, 10*time.Millisecond)
	r.SetStore(store)
	t.Cleanup(r.Close)
	b := sourceBinding()
	b.SyncRegistries = []string{"global"}
	r.RegisterBinding(*b)

	r.PollOnce(t.Context(), "data")
	waitFor(t, func() bool { return api.count(applyCall) == 1 })
	waitFor(t, func() bool {
		st, _ := store.Load(t.Context(), b)
		return st.LastAppliedCommit == "1.2.7"
	})

	// The same version again runs nothing; a newer one does.
	r.PollOnce(t.Context(), "data")
	time.Sleep(50 * time.Millisecond)
	if n := api.count(applyCall); n != 1 {
		t.Fatalf("%d applies after the same version", n)
	}
	api.mu.Lock()
	api.version = "1.2.8"
	api.mu.Unlock()
	r.PollOnce(t.Context(), "data")
	waitFor(t, func() bool {
		st, _ := store.Load(t.Context(), b)
		return st.LastAppliedCommit == "1.2.8" && st.PreviousAppliedCommit == "1.2.7"
	})

	api.mu.Lock()
	synced := api.synced
	api.mu.Unlock()
	// Each poll syncs; each run syncs again before it resolves.
	if synced < 5 {
		t.Fatalf("%d syncs", synced)
	}
}

func TestBindingSource(t *testing.T) {
	if got := BindingSource(sourceBinding()); got != "acme/data-platform ~> 1.2 (registry global)" {
		t.Fatalf("source %q", got)
	}
	repo := &config.GitOpsBinding{Forgejo: &config.RepoConfig{URL: "https://user:secret@git.example/o/r.git"}}
	if got := BindingSource(repo); strings.Contains(got, "secret") {
		t.Fatalf("repo %q", got)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A secret of the binding's values that a stack puts in an output it does
// not mark sensitive is redacted from the outputs the run reports, for a
// published stack and a stack of a repository (doc/errors.md 2.10).
func TestRunner_SecretValuesAreRedactedFromTheOutputs(t *testing.T) {
	plan := planOf(`{"Plan":{"outputs":[{"name":"dsn","value":"postgres://app:s3cr3t@db/app"}]}}`,
		fakeRelease{name: "cache", action: "install"})
	type binding struct {
		api APIClient
		b   *config.GitOpsBinding
	}
	for name, tc := range map[string]binding{
		"source": {&registryNorca{fakeNorca: &fakeNorca{plans: []fakeAnswer{plan}}, version: "1.2.7"}, sourceBinding()},
		"stack":  {&fakeNorca{plans: []fakeAnswer{plan}}, unsignedBinding(t, config.GitOpsModeApply)},
	} {
		t.Run(name, func(t *testing.T) {
			b := tc.b
			b.Values = map[string]any{"db_password": "s3cr3t"}
			b.SecretValues = []string{"s3cr3t"}
			res, err := (&Runner{Client: tc.api}).Run(t.Context(), b, FetchOptionsFor(b), b.Values)
			if err != nil {
				t.Fatal(err)
			}
			if out := string(res.Outputs["dsn"]); out == "" || strings.Contains(out, "s3cr3t") {
				t.Fatalf("outputs %v", res.Outputs)
			}
		})
	}
}
