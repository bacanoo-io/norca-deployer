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
	"time"
)

// destroyCluster serves what gitops destroy --object asks of the servers:
// the Binding object and its status (objectCluster), the releases, and the
// destroy of a stack with the operation it starts, which ends at once.
type destroyCluster struct {
	objects *objectCluster

	mu sync.Mutex
	// calls are the requests in their order, without those of the log.
	calls []string
	// destroys are the bodies of the destroys.
	destroys []map[string]any
	// statuses are the statuses written.
	statuses []map[string]any
	tokens   []string
	// probes are the dry runs of a status write.
	probes int

	// silent is an operator that does not run: the pause of the spec never
	// reaches the status.
	silent bool
	// onPause changes the object when the operator sees the pause, after it
	// wrote the pause to the status.
	onPause func(c *destroyCluster, status map[string]any)
	// forbidStatus refuses every status write, a dry run too, as for a
	// token without write-status.
	forbidStatus bool
	// loseStatus is the number of status writes (no dry runs) to refuse
	// with a conflict.
	loseStatus int
	// extra are releases the stacks own beside the one of the cluster.
	extra []map[string]any
	// gone are the stacks whose releases a destroy uninstalled.
	gone []string
}

// release is a release of the list of releases, owned by a stack.
func release(namespace, name, stackNamespace, stack string, revision int) map[string]any {
	return map[string]any{"Namespace": namespace, "Name": name,
		"Spec":   map[string]any{"owner": map[string]string{"kind": "stack", "namespace": stackNamespace, "name": stack}},
		"Status": map[string]any{"phase": "Deployed", "revision": revision}}
}

func newDestroyCluster(t *testing.T, namespace, name string, spec, status map[string]any) (*destroyCluster, string) {
	t.Helper()

	c := &destroyCluster{objects: &objectCluster{index: 7, obj: map[string]any{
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
		if r.Method == http.MethodPut {
			c.operatorSeesThePause()
		}
	case r.URL.Path == "/v1/releases":
		c.mu.Lock()
		all := append([]map[string]any{release("apps", "cache", "apps", "shop", 2)}, c.extra...)
		left := slices.DeleteFunc(all, func(rel map[string]any) bool {
			owner := rel["Spec"].(map[string]any)["owner"].(map[string]string)
			return slices.Contains(c.gone, owner["namespace"]+"/"+owner["name"])
		})
		c.mu.Unlock()

		_ = json.NewEncoder(w).Encode(left)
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
		// The releases of every stack are gone: the tests destroy one
		// stack, or the stacks of one workbook.
		c.gone = append(c.gone, "apps/shop", "team-a/web")
		c.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "apps", "name": "op-1",
			"spec": map[string]any{"action": "destroy"}, "status": map[string]any{"phase": "Running"}})
	case strings.HasPrefix(r.URL.Path, "/v1/rigger/operation/") && strings.HasSuffix(r.URL.Path, "/log"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Phase": "Succeeded", "Finished": true, "Lines": []any{}})
	case strings.HasPrefix(r.URL.Path, operation):
		outcome := map[string]any{"namespace": "apps", "release": "cache", "action": "uninstall"}
		_ = json.NewEncoder(w).Encode(map[string]any{"Group": "rigger.norca.io", "Kind": "Operation", "Name": strings.TrimPrefix(r.URL.Path, operation),
			"Spec": map[string]any{"action": "destroy"}, "Status": map[string]any{"phase": "Succeeded", "outcomes": []any{outcome}}})
	default:
		http.NotFound(w, r)
	}
}

// operatorSeesThePause does what the operator does of a spec that is paused:
// it writes the pause and its reason to the status.
func (c *destroyCluster) operatorSeesThePause() {
	c.objects.mu.Lock()
	defer c.objects.mu.Unlock()

	spec, _ := c.objects.obj["Spec"].(map[string]any)
	if c.silent || spec["paused"] != true {
		return
	}

	status, _ := c.objects.obj["Status"].(map[string]any)
	if status == nil {
		status = map[string]any{}
		c.objects.obj["Status"] = status
	}

	status["paused"], status["pauseReason"] = true, spec["pause_reason"]
	c.objects.index++

	if c.onPause != nil {
		c.onPause(c, status)
	}
}

// writeStatus is the status write of the object API: the body names the
// status, and the write is made if the ModifyIndex is still the cas. A dry
// run checks the right to write and writes nothing.
func (c *destroyCluster) writeStatus(w http.ResponseWriter, r *http.Request) {
	var body struct{ Status map[string]any }
	if r.Method != http.MethodPut || json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "bad status write", http.StatusBadRequest)
		return
	}

	c.objects.mu.Lock()
	defer c.objects.mu.Unlock()

	c.mu.Lock()
	forbid, dry := c.forbidStatus, r.URL.Query().Get("dry_run") == "true"
	lose := !dry && c.loseStatus > 0
	if dry {
		c.probes++
	}
	if lose {
		c.loseStatus--
	}
	c.mu.Unlock()

	switch {
	case forbid:
		http.Error(w, "Permission denied", http.StatusForbidden)
		return
	case lose:
		c.objects.index++
		http.Error(w, "object modified concurrently", http.StatusConflict)
		return
	case dry:
		_ = json.NewEncoder(w).Encode(c.objects.obj)
		return
	}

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

// shopSpec is the spec of the Binding object apps/shop, a repository
// Binding.
func shopSpec() map[string]any {
	return map[string]any{"repository": map[string]any{"url": "https://git.example/o/r.git"}, "sync_request": "s1"}
}

// shopStatus is the status of the Binding object apps/shop after a run that
// applied a commit, with fields of the operator the command does not know.
func shopStatus() map[string]any {
	return map[string]any{
		"binding": "apps.shop", "phase": "InSync", "stack": "shop",
		"lastSeenCommit": "0123456789abcdef", "lastAppliedCommit": "0123456789abcdef", "lastGoodCommit": "0123456789abcdef",
		"specHash": "h1", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
	}
}

// gitops destroy --object destroys the stack of a Binding object of the
// operator: the binding is the one of the object's spec, and the status is
// the object's. The object is paused in its spec before anything is
// destroyed, so that the operator does not install the stack again.
func TestGitOpsDestroy_Object(t *testing.T) {
	t.Setenv("NORCA_TOKEN", "person-token")

	c, server := newDestroyCluster(t, "apps", "shop", shopSpec(), shopStatus())

	code, stdout, stderr := execute(t, "gitops", "destroy", "--object", "apps/shop", "--yes", "--server", server)
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}

	if len(c.destroys) != 1 {
		t.Fatalf("%d destroys: %v", len(c.destroys), c.calls)
	}

	// The pause of the spec comes before the destroy, with the rest of the
	// spec as it was.
	probed := slices.Index(c.calls, "PUT /v1/object/gitops.norca.io/Binding/shop/status")
	paused := slices.Index(c.calls, "PUT /v1/object/gitops.norca.io/Binding/shop")
	destroyed := slices.Index(c.calls, "PUT /v1/rigger/stack/destroy")
	if c.probes != 1 || probed < 0 || probed > paused || paused > destroyed {
		t.Fatalf("%d probes; want the status write tried, then the object paused, then the destroy: %v", c.probes, c.calls)
	}

	spec := c.objects.lastSpec(t)
	if spec["paused"] != true || !strings.Contains(spec["pause_reason"].(string), "gitops destroy") || spec["sync_request"] != "s1" || spec["repository"] == nil {
		t.Fatalf("spec %v; want it paused for the destroy and otherwise as it was", spec)
	}

	if len(c.statuses) != 1 {
		t.Fatalf("%d status writes: %v", len(c.statuses), c.calls)
	}

	st := c.statuses[0]
	if st["paused"] != true || st["pauseReason"] != spec["pause_reason"] || st["lastGoodCommit"] != nil || st["phase"] != "OutOfSync" ||
		st["lastAppliedCommit"] != "0123456789abcdef" {
		t.Fatalf("status %v; want the status of a destroyed binding", st)
	}

	// What the operator wrote of its own stays.
	if st["specHash"] != "h1" || st["conditions"] == nil {
		t.Fatalf("status %v; want the fields of the operator kept", st)
	}

	if !strings.Contains(stdout, "release apps/cache of the stack apps/shop") ||
		!strings.Contains(stdout, "gitops resume --object apps/shop") {
		t.Fatalf("stdout %s; want the release listed and the resume named", stdout)
	}

	// Every request carries the token of the person, not one of the
	// Binding.
	if slices.ContainsFunc(c.tokens, func(tok string) bool { return tok != "person-token" }) {
		t.Fatalf("tokens %v; want the token of NORCA_TOKEN on every request", c.tokens)
	}

	// A binding name beside --object.
	if code, _, _ := execute(t, "gitops", "destroy", "platform", "--object", "apps/shop", "--server", server); code != exitUsage {
		t.Fatalf("name and --object: code %d", code)
	}
}

// A Binding object the operator wrote no status of has no stack to destroy:
// nothing is written.
func TestGitOpsDestroy_ObjectThatNeverRan(t *testing.T) {
	c, server := newDestroyCluster(t, "apps", "shop", shopSpec(), nil)

	code, _, stderr := execute(t, "gitops", "destroy", "--object", "apps/shop", "--yes", "--server", server)
	if code == exitOK || !strings.Contains(stderr, "has not run yet") {
		t.Fatalf("code %d stderr %s", code, stderr)
	}

	if len(c.destroys) != 0 || len(c.statuses) != 0 || len(c.objects.puts) != 0 {
		t.Fatalf("a destroy of nothing wrote or destroyed: %v", c.calls)
	}
}

// shortPauseWait makes the wait for the operator short for a test.
func shortPauseWait(t *testing.T) {
	t.Helper()

	wait, poll := objectPauseWait, objectPausePoll
	objectPauseWait, objectPausePoll = 60*time.Millisecond, 5*time.Millisecond

	t.Cleanup(func() { objectPauseWait, objectPausePoll = wait, poll })
}

// untouched fails the test when the command destroyed something or wrote
// the status; paused says whether it may have paused the object.
func untouched(t *testing.T, c *destroyCluster, paused bool) {
	t.Helper()

	if len(c.destroys) != 0 || len(c.statuses) != 0 || (!paused && len(c.objects.puts) != 0) {
		t.Fatalf("the command wrote or destroyed: %v", c.calls)
	}
}

// The status write of a Binding needs a right of its own (write-status),
// and it comes last: a token without it is refused before the object is
// paused, by a dry run of the write. A status write that fails after the
// destroy says what was done and what was not, and the command run again
// uninstalls nothing more and writes the status.
func TestGitOpsDestroy_ObjectStatusWrite(t *testing.T) {
	args := []string{"gitops", "destroy", "--object", "apps/shop", "--yes"}

	t.Run("a token without the right is refused before the pause", func(t *testing.T) {
		c, server := newDestroyCluster(t, "apps", "shop", shopSpec(), shopStatus())
		c.forbidStatus = true

		code, _, stderr := execute(t, append(args, "--server", server)...)
		if code == exitOK || !strings.Contains(stderr, "write-status") || !strings.Contains(stderr, "nothing was paused or destroyed") {
			t.Fatalf("code %d stderr %s", code, stderr)
		}

		untouched(t, c, false)
	})

	t.Run("a write lost after the destroy is made by the next run", func(t *testing.T) {
		c, server := newDestroyCluster(t, "apps", "shop", shopSpec(), shopStatus())
		c.loseStatus = objectStatusAttempts

		code, _, stderr := execute(t, append(args, "--server", server)...)
		for _, want := range []string{"the stacks are destroyed", "is paused", "status was not written", "run the command again"} {
			if code == exitOK || !strings.Contains(stderr, want) {
				t.Fatalf("code %d stderr %s; want %q", code, stderr, want)
			}
		}

		if len(c.destroys) != 1 || len(c.statuses) != 0 {
			t.Fatalf("%d destroys, %d status writes: %v", len(c.destroys), len(c.statuses), c.calls)
		}

		// The stack is empty now: the same command uninstalls nothing and
		// writes the status of a destroyed binding.
		code, stdout, stderr := execute(t, append(args, "--server", server)...)
		if code != exitOK || !strings.Contains(stdout, "owns no release") {
			t.Fatalf("the second run: code %d stdout %s stderr %s", code, stdout, stderr)
		}

		if len(c.destroys) != 1 || len(c.statuses) != 1 {
			t.Fatalf("after the second run: %d destroys, %d status writes: %v", len(c.destroys), len(c.statuses), c.calls)
		}

		if st := c.statuses[0]; st["paused"] != true || st["lastGoodCommit"] != nil || st["phase"] != "OutOfSync" {
			t.Fatalf("status %v; want the status of a destroyed binding", st)
		}
	})
}

// The destroy waits until the operator took the pause, and works from the
// object as it is then: it refuses while a run is under way, when the
// operator does not answer, and when the stacks or their releases are not
// the ones that were listed.
func TestGitOpsDestroy_ObjectWaitsForTheOperator(t *testing.T) {
	args := []string{"gitops", "destroy", "--object", "apps/shop", "--yes"}

	setup := func(t *testing.T, status map[string]any) (*destroyCluster, []string) {
		t.Helper()
		shortPauseWait(t)

		c, server := newDestroyCluster(t, "apps", "shop", shopSpec(), status)

		return c, append(slices.Clone(args), "--server", server)
	}

	t.Run("a run is under way", func(t *testing.T) {
		status := shopStatus()
		status["phase"] = "Applying"
		c, args := setup(t, status)

		code, _, stderr := execute(t, args...)
		if code == exitOK || !strings.Contains(stderr, "a run of the binding is under way") {
			t.Fatalf("code %d stderr %s", code, stderr)
		}

		untouched(t, c, false)
	})

	t.Run("the operator does not take the pause", func(t *testing.T) {
		c, args := setup(t, shopStatus())
		c.silent = true

		code, _, stderr := execute(t, args...)
		for _, want := range []string{"did not take the pause", "nothing was destroyed", "stays paused"} {
			if code == exitOK || !strings.Contains(stderr, want) {
				t.Fatalf("code %d stderr %s; want %q", code, stderr, want)
			}
		}

		untouched(t, c, true)
	})

	t.Run("a run started before the operator took the pause", func(t *testing.T) {
		c, args := setup(t, shopStatus())
		c.onPause = func(_ *destroyCluster, status map[string]any) { status["phase"] = "Applying" }

		code, _, stderr := execute(t, args...)
		if code == exitOK || !strings.Contains(stderr, "a run of the binding is under way") || !strings.Contains(stderr, "nothing was destroyed") {
			t.Fatalf("code %d stderr %s", code, stderr)
		}

		untouched(t, c, true)
	})

	t.Run("a release was added after the list", func(t *testing.T) {
		c, args := setup(t, shopStatus())
		c.onPause = func(c *destroyCluster, _ map[string]any) {
			c.mu.Lock()
			defer c.mu.Unlock()

			c.extra = append(c.extra, release("apps", "quotas", "apps", "shop", 1))
		}

		code, _, stderr := execute(t, args...)
		for _, want := range []string{"are not the ones that were listed", "apps/quotas", "nothing was destroyed", "run the command again"} {
			if code == exitOK || !strings.Contains(stderr, want) {
				t.Fatalf("code %d stderr %s; want %q", code, stderr, want)
			}
		}

		untouched(t, c, true)
	})

	t.Run("a stack was added after the list", func(t *testing.T) {
		shortPauseWait(t)

		stacks := func(names ...string) []any {
			var out []any
			for _, n := range names {
				out = append(out, map[string]any{"namespace": "team-a", "stack": n, "outcome": "applied"})
			}

			return out
		}

		c, server := newDestroyCluster(t, "norca-system", "platform", map[string]any{"workbook": map[string]any{}, "repository": map[string]any{"url": "u"}},
			map[string]any{"binding": "norca-system.platform", "phase": "InSync", "stacks": stacks("web")})
		c.extra = []map[string]any{release("team-a", "web", "team-a", "web", 3)}
		c.onPause = func(_ *destroyCluster, status map[string]any) { status["stacks"] = stacks("web", "db") }

		code, stdout, stderr := execute(t, "gitops", "destroy", "--object", "norca-system/platform", "--yes", "--server", server)
		if code == exitOK || !strings.Contains(stderr, "are not the ones that were listed") || !strings.Contains(stderr, "team-a/db") {
			t.Fatalf("code %d stderr %s", code, stderr)
		}

		// The list names each stack with its namespace.
		if !strings.Contains(stdout, "stack team-a/web") || !strings.Contains(stdout, "release team-a/web of the stack team-a/web") {
			t.Fatalf("stdout %s; want the stack and its release with their namespaces", stdout)
		}

		untouched(t, c, true)
	})
}

// A stack of a Binding is in the namespace of the object; only a workbook
// Binding has stacks elsewhere: another is refused before anything is
// written.
func TestGitOpsDestroy_ObjectRefusals(t *testing.T) {
	c, server := newDestroyCluster(t, "apps", "shop", map[string]any{"repository": map[string]any{"url": "u"}},
		map[string]any{"binding": "apps.shop", "phase": "InSync",
			"stacks": []any{map[string]any{"namespace": "norca-system", "stack": "platform", "outcome": "applied"}}})

	code, _, stderr := execute(t, "gitops", "destroy", "--object", "apps/shop", "--yes", "--server", server)
	if code == exitOK || !strings.Contains(stderr, "norca-system/platform") || !strings.Contains(stderr, "only a workbook Binding has stacks outside its own namespace") {
		t.Fatalf("code %d stderr %s", code, stderr)
	}

	if c.probes != 0 {
		t.Fatalf("%d probes of a refused object", c.probes)
	}

	untouched(t, c, false)
}
