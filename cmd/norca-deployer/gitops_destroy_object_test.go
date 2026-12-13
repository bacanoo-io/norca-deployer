// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// destroyCluster serves what gitops destroy --object asks of the servers:
// the Binding object and its status (objectCluster), the releases, and the
// destroy of a stack with the operation it starts, which ends at once.
type destroyCluster struct {
	objects *objectCluster

	mu sync.Mutex
	// holds is what the release holds after the destroy, unless the
	// destroy is sent with prune-guarded.
	holds []string
	// calls are the requests in their order, without those of the log.
	calls []string
	// destroys are the bodies of the destroys.
	destroys []map[string]any
	// statuses are the statuses written.
	statuses []map[string]any
	tokens   []string
}

func newDestroyCluster(t *testing.T, namespace, name string, spec, status map[string]any, holds ...string) (*destroyCluster, string) {
	t.Helper()

	c := &destroyCluster{holds: holds, objects: &objectCluster{index: 7, obj: map[string]any{
		"Group": "gitops.norca.io", "Kind": "Binding", "Namespace": namespace, "Name": name,
		"Generation": 3, "Spec": spec, "Status": status,
	}}}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)

	return c, srv.URL
}

func (c *destroyCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.tokens = append(c.tokens, r.Header.Get("X-Nomad-Token"))
	if !strings.HasSuffix(r.URL.Path, "/log") {
		c.calls = append(c.calls, r.Method+" "+r.URL.Path)
	}
	c.mu.Unlock()

	const operation = "/v1/object/rigger.norca.io/Operation/"

	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/object/gitops.norca.io/Binding/") && strings.HasSuffix(r.URL.Path, "/status"):
		c.writeStatus(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/object/gitops.norca.io/Binding/"):
		c.objects.ServeHTTP(w, r)
	case r.URL.Path == "/v1/releases":
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"Namespace": "norca-system", "Name": "pools", "Spec": map[string]any{"owner": map[string]string{"kind": "stack", "namespace": "norca-system", "name": "federation"}},
				"Status": map[string]any{"phase": "Deployed", "revision": 4}},
			{"Namespace": "apps", "Name": "cache", "Spec": map[string]any{"owner": map[string]string{"kind": "stack", "namespace": "apps", "name": "shop"}},
				"Status": map[string]any{"phase": "Deployed", "revision": 2}},
		})
	case r.URL.Path == "/v1/agent/self":
		_, _ = w.Write([]byte(`{"config":{"Region":"eu"}}`))
	case r.Method == http.MethodPut && r.URL.Path == "/v1/rigger/stack/destroy":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		c.mu.Lock()
		c.destroys = append(c.destroys, body)
		c.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "norca-system", "name": "op-1",
			"spec": map[string]any{"action": "destroy"}, "status": map[string]any{"phase": "Running"}})
	case strings.HasPrefix(r.URL.Path, "/v1/rigger/operation/") && strings.HasSuffix(r.URL.Path, "/log"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Phase": "Succeeded", "Finished": true, "Lines": []any{}})
	case strings.HasPrefix(r.URL.Path, operation):
		c.mu.Lock()
		outcome := map[string]any{"namespace": "norca-system", "release": "pools", "action": "uninstall"}
		if pruned, _ := c.destroys[len(c.destroys)-1]["PruneGuarded"].(bool); len(c.holds) > 0 && !pruned {
			outcome = map[string]any{"namespace": "norca-system", "release": "pools", "action": "upgrade", "held": true, "holds": c.holds}
		}
		c.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{"Group": "rigger.norca.io", "Kind": "Operation", "Name": strings.TrimPrefix(r.URL.Path, operation),
			"Spec": map[string]any{"action": "destroy"}, "Status": map[string]any{"phase": "Succeeded", "outcomes": []any{outcome}}})
	default:
		http.NotFound(w, r)
	}
}

// writeStatus is the status write of the object API: the body names the
// status, and the write is made if the ModifyIndex is still the cas.
func (c *destroyCluster) writeStatus(w http.ResponseWriter, r *http.Request) {
	var body struct{ Status map[string]any }
	if r.Method != http.MethodPut || json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "bad status write", http.StatusBadRequest)
		return
	}

	c.objects.mu.Lock()
	defer c.objects.mu.Unlock()

	if r.URL.Query().Get("cas") != itoa(c.objects.index) {
		http.Error(w, "object modified concurrently", http.StatusConflict)
		return
	}

	c.objects.index++
	c.objects.obj["Status"] = body.Status

	c.mu.Lock()
	c.statuses = append(c.statuses, body.Status)
	c.mu.Unlock()

	_ = json.NewEncoder(w).Encode(c.objects.obj)
}

// federationObjectStatus is the status of a federation Binding that applied
// a package, with fields of the operator the command does not know.
func federationObjectStatus() map[string]any {
	return map[string]any{
		"binding": "norca-system.federation", "phase": "InSync", "stack": "federation",
		"lastSeenCommit": "e1.v5-aaaaaaaaaaaa", "lastAppliedCommit": "e1.v5-aaaaaaaaaaaa", "lastGoodCommit": "e1.v5-aaaaaaaaaaaa",
		"specHash": "h1", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
	}
}

// gitops destroy --object destroys the stack of a Binding object of the
// operator: the binding is the one of the object's spec, so the stack of a
// federation Binding goes as a federation destroy; the status is the
// object's, and what the destroy held is written to it. The object is
// paused in its spec before anything is destroyed, so that the operator
// does not install the stack again.
func TestGitOpsDestroy_FederationObject(t *testing.T) {
	const held = "node-pool/pool-old: node pool"

	federation := map[string]any{"trusted_keys": []any{"-----BEGIN PUBLIC KEY-----"}}

	for name, tc := range map[string]struct {
		args         []string
		pruneGuarded bool
		wantHeld     []any
	}{
		"holds what stops work":       {wantHeld: []any{held}},
		"prune-guarded removes those": {args: []string{"--prune-guarded"}, pruneGuarded: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NORCA_TOKEN", "person-token")

			c, server := newDestroyCluster(t, "norca-system", "federation", map[string]any{"federation": federation, "sync_request": "s1"},
				federationObjectStatus(), held)

			args := append([]string{"gitops", "destroy", "--object", "norca-system/federation", "--yes", "--server", server}, tc.args...)

			code, stdout, stderr := execute(t, args...)
			if code != exitOK {
				t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
			}

			if len(c.destroys) != 1 {
				t.Fatalf("%d destroys: %v", len(c.destroys), c.calls)
			}

			if fed, _ := c.destroys[0]["Federation"].(bool); !fed {
				t.Fatalf("the destroy %v is no federation destroy", c.destroys[0])
			}

			if pruned, _ := c.destroys[0]["PruneGuarded"].(bool); pruned != tc.pruneGuarded {
				t.Fatalf("the destroy has prune-guarded %v, want %v", pruned, tc.pruneGuarded)
			}

			// The pause of the spec comes before the destroy, with the
			// rest of the spec as it was.
			paused := slices.Index(c.calls, "PUT /v1/object/gitops.norca.io/Binding/federation")
			destroyed := slices.Index(c.calls, "PUT /v1/rigger/stack/destroy")
			if paused < 0 || paused > destroyed {
				t.Fatalf("the object is not paused before the destroy: %v", c.calls)
			}

			spec := c.objects.lastSpec(t)
			if spec["paused"] != true || !strings.Contains(spec["pause_reason"].(string), "gitops destroy") || spec["sync_request"] != "s1" || spec["federation"] == nil {
				t.Fatalf("spec %v; want it paused for the destroy and otherwise as it was", spec)
			}

			if len(c.statuses) != 1 {
				t.Fatalf("%d status writes: %v", len(c.statuses), c.calls)
			}

			st := c.statuses[0]
			if st["paused"] != true || st["pauseReason"] != spec["pause_reason"] || st["lastGoodCommit"] != nil || st["phase"] != "OutOfSync" ||
				st["lastAppliedCommit"] != "e1.v5-aaaaaaaaaaaa" {
				t.Fatalf("status %v; want the status of a destroyed binding", st)
			}

			if got, _ := st["held"].([]any); !slices.Equal(got, tc.wantHeld) {
				t.Fatalf("status held %v, want %v", st["held"], tc.wantHeld)
			}

			// What the operator wrote of its own stays.
			if st["specHash"] != "h1" || st["conditions"] == nil {
				t.Fatalf("status %v; want the fields of the operator kept", st)
			}

			if said := strings.Contains(stdout, held); said != (len(tc.wantHeld) > 0) {
				t.Fatalf("stdout %s; held named %v", stdout, said)
			}

			if len(tc.wantHeld) > 0 && !strings.Contains(stdout, "gitops destroy --object norca-system/federation --prune-guarded") {
				t.Fatalf("stdout %s; want the command that removes what is held", stdout)
			}

			if !strings.Contains(stdout, "norca-system/pools") || !strings.Contains(stdout, "gitops resume --object norca-system/federation") {
				t.Fatalf("stdout %s; want the release listed and the resume named", stdout)
			}

			// Every request carries the token of the person, not one of
			// the Binding.
			if slices.ContainsFunc(c.tokens, func(tok string) bool { return tok != "person-token" }) {
				t.Fatalf("tokens %v; want the token of NORCA_TOKEN on every request", c.tokens)
			}
		})
	}
}

// A Binding object without a federation source is destroyed as a plain
// destroy, and --prune-guarded is refused for it before anything is
// written or destroyed. Without --object the flag is refused too: the
// bindings of the plan are no federation bindings.
func TestGitOpsDestroy_ObjectWithoutFederation(t *testing.T) {
	spec := func() map[string]any {
		return map[string]any{"repository": map[string]any{"url": "https://git.example/o/r.git"}}
	}
	status := func() map[string]any {
		return map[string]any{"binding": "apps.shop", "phase": "InSync", "stack": "shop", "lastGoodCommit": "0123456789abcdef"}
	}

	c, server := newDestroyCluster(t, "apps", "shop", spec(), status())

	code, _, stderr := execute(t, "gitops", "destroy", "--object", "apps/shop", "--prune-guarded", "--yes", "--server", server)
	if code == exitOK || !strings.Contains(stderr, "has no federation source") {
		t.Fatalf("--prune-guarded of a repository Binding: code %d stderr %s", code, stderr)
	}

	if len(c.destroys) != 0 || len(c.statuses) != 0 || len(c.objects.puts) != 0 {
		t.Fatalf("a refused destroy wrote or destroyed: %v", c.calls)
	}

	c, server = newDestroyCluster(t, "apps", "shop", spec(), status())

	code, stdout, stderr := execute(t, "gitops", "destroy", "--object", "apps/shop", "--yes", "--server", server)
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}

	if len(c.destroys) != 1 || c.destroys[0]["Federation"] != nil || c.destroys[0]["PruneGuarded"] != nil {
		t.Fatalf("destroys %v; want one plain destroy", c.destroys)
	}

	if len(c.statuses) != 1 || c.statuses[0]["paused"] != true || c.statuses[0]["held"] != nil || !strings.Contains(stdout, "apps/cache") {
		t.Fatalf("statuses %v stdout %s; want the binding destroyed and paused", c.statuses, stdout)
	}

	// A binding name beside --object, and the flag without --object.
	if code, _, _ := execute(t, "gitops", "destroy", "platform", "--object", "apps/shop", "--server", server); code != exitUsage {
		t.Fatalf("name and --object: code %d", code)
	}

	if code, _, stderr := execute(t, "gitops", "destroy", "platform", "--prune-guarded"); code != exitUsage || !strings.Contains(stderr, "--prune-guarded needs --object") {
		t.Fatalf("--prune-guarded without --object: code %d stderr %s", code, stderr)
	}
}

// A Binding object the operator wrote no status of has no stack to destroy:
// nothing is written.
func TestGitOpsDestroy_ObjectThatNeverRan(t *testing.T) {
	c, server := newDestroyCluster(t, "norca-system", "federation", map[string]any{"federation": map[string]any{}}, nil)

	code, _, stderr := execute(t, "gitops", "destroy", "--object", "norca-system/federation", "--yes", "--server", server)
	if code == exitOK || !strings.Contains(stderr, "has not run yet") {
		t.Fatalf("code %d stderr %s", code, stderr)
	}

	if len(c.destroys) != 0 || len(c.statuses) != 0 || len(c.objects.puts) != 0 {
		t.Fatalf("a destroy of nothing wrote or destroyed: %v", c.calls)
	}
}
