// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// imageNorca answers the Variable of the image updates, the releases of
// the stack demo, its job and the job's deployment.
type imageNorca struct {
	mu         sync.Mutex
	variable   string // the JSON of the entries; empty: no Variable
	image      string // the image the job runs
	deployment string // the status of its deployment; empty: none
	deleted    bool
}

func (n *imageNorca) API(_ context.Context, method, path string, body []byte) (int, string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	u, _ := url.Parse(path)
	switch {
	case u.Path == "/v1/var/gitops/shop/image-updates":
		switch method {
		case http.MethodGet:
			if n.variable == "" {
				return http.StatusNotFound, "", nil
			}
			items, _ := json.Marshal(map[string]string{"entries": n.variable})
			return http.StatusOK, `{"Items":` + string(items) + `}`, nil
		case http.MethodPut:
			var v struct{ Items map[string]string }
			_ = json.Unmarshal(body, &v)
			n.variable = v.Items["entries"]
			return http.StatusOK, "{}", nil
		case http.MethodDelete:
			// Norca answers a delete with 204 No Content
			// (command/agent/variable_endpoint.go; doc/errors.md 2.7).
			n.variable, n.deleted = "", true
			return http.StatusNoContent, "", nil
		}
	case u.Path == "/v1/releases":
		return http.StatusOK, `[{"Namespace":"production","Name":"web","Spec":{"owner":{"kind":"stack","namespace":"production","name":"demo"}},"Status":{"phase":"deployed","revision":3}}]`, nil
	case u.Path == "/v1/release/web":
		return http.StatusOK, `{"Status":{"resources":[{"type":"job","name":"web"},{"type":"job","name":"web-migrate","hook":"pre-upgrade"},{"type":"namespace","name":"production"}]}}`, nil
	case u.Path == "/v1/job/web":
		return http.StatusOK, `{"TaskGroups":[{"Tasks":[{"Config":{"image":"` + n.image + `"}},{"Config":{"command":"/bin/true"}}]}]}`, nil
	case u.Path == "/v1/job/web/deployment":
		if n.deployment == "" {
			return http.StatusOK, "null", nil
		}
		return http.StatusOK, `{"Status":"` + n.deployment + `","StatusDescription":"some allocs unhealthy"}`, nil
	}
	return http.StatusNotFound, path, nil
}

func (n *imageNorca) entries(t *testing.T) []ImageUpdate {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []ImageUpdate
	if n.variable != "" {
		if err := json.Unmarshal([]byte(n.variable), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func pending(entries ...ImageUpdate) string {
	data, _ := json.Marshal(entries)
	return string(data)
}

func TestSettleImageUpdates(t *testing.T) {
	imageHealthWait = 300 * time.Millisecond
	t.Cleanup(func() { imageHealthWait = 5 * time.Minute })

	b := &config.GitOpsBinding{Name: "shop", Namespace: "production"}
	st := &BindingStatus{Stack: "demo"}
	api := func(image, deployment string, entries ...ImageUpdate) *imageNorca {
		return &imageNorca{image: image, deployment: deployment, variable: pending(entries...)}
	}
	applying := ImageUpdate{Image: "acme/api", From: "1.4.2", To: "1.4.3", State: ImageApplying, PullRequest: "https://git/acme/env/pulls/7"}
	proposed := ImageUpdate{Image: "acme/worker", From: "2.0.0", To: "2.1.0", State: ImageProposed}

	for _, tc := range []struct {
		name        string
		norca       *imageNorca
		runErr      error
		cleared     int
		failed      int
		left        []string // the states of the entries kept
		wantDeleted bool
	}{
		{"runs and healthy: cleared, the Variable deleted", api("registry.example/acme/api:1.4.3", "successful", applying), nil, 1, 0, nil, true},
		{"a proposed one stays", api("registry.example/acme/api:1.4.3", "", applying, proposed), nil, 1, 0, []string{ImageProposed}, false},
		{"not running yet: stays applying", api("registry.example/acme/api:1.4.2", "successful", applying), nil, 0, 0, []string{ImageApplying}, false},
		{"a failed deployment: failed", api("acme/api:1.4.3", "failed", applying), nil, 0, 1, []string{ImageFailed}, false},
		{"a deployment that never ends: failed", api("acme/api:1.4.3", "running", applying), nil, 0, 1, []string{ImageFailed}, false},
		{"a failed run: failed", api("acme/api:1.4.3", "successful", applying), errors.New("operation demo-1 failed"), 0, 1, []string{ImageFailed}, false},
		{"another image of the same name does not count", api("other/api:1.4.3", "successful", applying), nil, 0, 0, []string{ImageApplying}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleared, failed, err := settleImageUpdates(t.Context(), tc.norca, nil, b, st, tc.runErr)
			if err != nil {
				t.Fatal(err)
			}
			if len(cleared) != tc.cleared || len(failed) != tc.failed {
				t.Fatalf("cleared %v, failed %v", cleared, failed)
			}
			var states []string
			for _, u := range tc.norca.entries(t) {
				states = append(states, u.State)
			}
			if strings.Join(states, ",") != strings.Join(tc.left, ",") || tc.norca.deleted != tc.wantDeleted {
				t.Fatalf("left %v (deleted %v), want %v", states, tc.norca.deleted, tc.left)
			}
			if tc.failed > 0 {
				if u := tc.norca.entries(t)[0]; u.Failures != 1 || u.LastError == "" {
					t.Fatalf("failed entry %+v", u)
				}
			}
		})
	}

	// No applying entry: nothing is read beyond the Variable.
	n := api("acme/api:1.4.3", "", proposed)
	if c, f, err := settleImageUpdates(t.Context(), n, nil, b, st, nil); err != nil || c != nil || f != nil {
		t.Fatalf("only proposed: %v %v %v", c, f, err)
	}
}

func TestSplitImage(t *testing.T) {
	for ref, want := range map[string][2]string{
		"registry.example:5000/acme/api:1.4.3": {"registry.example:5000/acme/api", "1.4.3"},
		"registry.example:5000/acme/api":       {"registry.example:5000/acme/api", "latest"},
		"api":                                  {"api", "latest"},
		"acme/api@sha256:abc":                  {"acme/api", "sha256:abc"},
		// A tag pinned to its digest: the tag is what an entry names
		// (doc/errors.md 2.16).
		"registry.example:5000/acme/api:1.4.3@sha256:abc": {"registry.example:5000/acme/api", "1.4.3"},
	} {
		repo, tag := splitImage(ref)
		if repo != want[0] || tag != want[1] {
			t.Errorf("%s: %s %s", ref, repo, tag)
		}
	}
	if !imageMatches("registry.example/acme/api", "acme/api") || imageMatches("registry.example/xacme/api", "acme/api") || !imageMatches("api", "api") {
		t.Error("imageMatches")
	}
}

// The error of a failed run is kept in the image updates Variable without
// the secrets it may carry (a token in a URL of the Git provider), as the
// log keeps it (doc/errors.md 2.16).
func TestSettleImageUpdatesRedactsTheRunError(t *testing.T) {
	b := &config.GitOpsBinding{Name: "shop", Namespace: "production"}
	applying := ImageUpdate{Image: "acme/api", From: "1.4.2", To: "1.4.3", State: ImageApplying}
	n := &imageNorca{image: "acme/api:1.4.3", deployment: "successful", variable: pending(applying)}

	_, failed, err := settleImageUpdates(t.Context(), n, nil, b, &BindingStatus{Stack: "demo"}, errors.New("push refused: token=s3cr3t"))
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed %v, err %v", failed, err)
	}
	for _, u := range append(failed, n.entries(t)...) {
		if strings.Contains(u.LastError, "s3cr3t") {
			t.Fatalf("the secret is kept: %q", u.LastError)
		}
	}
}
