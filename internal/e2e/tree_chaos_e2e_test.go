// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// Chaos test of tree watch against a cluster of three servers, the case
// workbook-chaos of norca-lab (T6-4 of the implementation plan):
//
//	NORCA_E2E_CHAOS=1 NORCA_E2E_REGION=work/workbook-chaos/region.hcl \
//	NORCA_E2E_HOOK="labctl chaos -dir work/workbook-chaos" NORCA_E2E_API_NODE=nt-r1-dc1 \
//	NORCA_E2E_DEPLOYER=bin/norca-deployer go test -tags e2e -run TestTreeChaos ./internal/e2e/
//
// NORCA_E2E_REGION is a file with the region block of the cluster (its
// address, token, CA and placement) and the proxy blocks it names; the test
// adds the watch block. NORCA_E2E_API_NODE is the node whose agent answers
// at the address of the region. NORCA_E2E_HOOK is a command whose last
// arguments say what to do:
//
//	leader              prints the node of the Raft leader
//	stop|start NODE     stops or starts the agent of a node
//	restart NODE        restarts it
//	api PATH            GET PATH of the API on a server that is up: the
//	                    status code on the first line, the body after it
//
// NORCA_E2E_DEPLOYER is a built norca-deployer (on Windows a binary the
// antivirus has an exception for); without it the test builds one.
//
// The tree is a namespace, a Variable and a service job whose deployment
// takes about twenty seconds, so that an operation is still running when the
// chaos starts. Each scenario ends with the cluster at the last commit, the
// binding in sync, and no change applied twice.
package e2e

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	chaosNamespace = "chaos"
	chaosBinding   = "chaos"
	chaosRelease   = "workbook-chaos"
)

// chaosTree is the tree at a level: the namespace, the Variable
// chaos/config and the job web, both carrying the level.
func chaosTree(level string) map[string]string {
	return map[string]string{
		"workbook.hcl":                              "workbook {\n  name    = \"chaos\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n",
		"shared/namespaces/chaos.namespace.hcl":     "namespace \"chaos\" {\n  description = \"workbook watch chaos test\"\n}\n",
		"namespaces/chaos/variables/config.var.hcl": "variable \"config\" {\n  path = \"chaos/config\"\n\n  items {\n    level = \"" + level + "\"\n  }\n}\n",
		"namespaces/chaos/jobs/web.norca.hcl": `job "web" {
  type        = "service"
  datacenters = ["*"]

  meta {
    level = "` + level + `"
  }

  update {
    max_parallel     = 1
    min_healthy_time = "8s"
    healthy_deadline = "2m"
  }

  group "web" {
    count = 2

    task "web" {
      driver = "raw_exec"

      config {
        command = "/bin/sleep"
        args    = ["3600"]
      }

      resources {
        cpu    = 50
        memory = 32
      }
    }
  }
}
`,
	}
}

// chaosHook runs the hook of the lab.
type chaosHook struct {
	t    *testing.T
	args []string
}

func (h *chaosHook) run(args ...string) string {
	h.t.Helper()
	all := append(append([]string{}, h.args[1:]...), args...)
	out, err := exec.Command(h.args[0], all...).CombinedOutput()
	if err != nil {
		h.t.Fatalf("hook %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (h *chaosHook) leader() string { return h.run("leader") }

// api returns the status code and the body of GET path.
func (h *chaosHook) api(path string) (int, string) {
	h.t.Helper()
	out := h.run("api", path)
	first, body, _ := strings.Cut(out, "\n")
	code, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil {
		h.t.Fatalf("hook api %s: no status code: %s", path, out)
	}
	return code, body
}

// level is the level of the Variable chaos/config, "" when it is missing.
func (h *chaosHook) level() string {
	h.t.Helper()
	code, body := h.api("/v1/var/chaos/config?namespace=" + chaosNamespace)
	if code == http.StatusNotFound {
		return ""
	}
	var v struct{ Items map[string]string }
	if code != http.StatusOK || json.Unmarshal([]byte(body), &v) != nil {
		h.t.Fatalf("the Variable: %d %s", code, body)
	}
	return v.Items["level"]
}

// job is the level in the meta of the job web and its version.
func (h *chaosHook) job() (string, uint64) {
	h.t.Helper()
	code, body := h.api("/v1/job/web?namespace=" + chaosNamespace)
	if code == http.StatusNotFound {
		return "", 0
	}
	var j struct {
		Meta    map[string]string
		Version uint64
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &j) != nil {
		h.t.Fatalf("the job: %d %s", code, body)
	}
	return j.Meta["level"], j.Version
}

// revisions is the number of revisions of the release of the namespace
// that did not fail. An apply that a leader change interrupted leaves a
// failed revision (the new leader marks it so) and is applied again: that
// is one change, applied once.
func (h *chaosHook) revisions() int {
	h.t.Helper()
	code, body := h.api("/v1/release/" + chaosRelease + "/history?namespace=" + chaosNamespace)
	if code == http.StatusNotFound {
		return 0
	}
	var revs []struct {
		Status *struct {
			Phase string `json:"phase"`
		}
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &revs) != nil {
		h.t.Fatalf("the history of %s: %d %s", chaosRelease, code, body)
	}
	n := 0
	for _, r := range revs {
		if r.Status == nil || r.Status.Phase != "failed" {
			n++
		}
	}
	return n
}

// history is the phases of the revisions of the release, oldest first.
func (h *chaosHook) history() string {
	h.t.Helper()
	_, body := h.api("/v1/release/" + chaosRelease + "/history?namespace=" + chaosNamespace)
	var revs []struct {
		Revision uint64
		Status   *struct {
			Phase   string `json:"phase"`
			Message string `json:"message"`
		}
	}
	_ = json.Unmarshal([]byte(body), &revs)
	var parts []string
	for _, r := range revs {
		if r.Status == nil {
			parts = append(parts, fmt.Sprintf("%d:?", r.Revision))
			continue
		}
		p := fmt.Sprintf("%d:%s", r.Revision, r.Status.Phase)
		if r.Status.Message != "" {
			p += " (" + r.Status.Message + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

// settled waits until commit is the last good commit of the binding, in
// sync (applied, or found in sync: a commit with the content of the cluster
// applies nothing), the cluster is at level, and nothing runs; it returns
// the status.
func settled(t *testing.T, w *watcher, h *chaosHook, commit, level string, timeout time.Duration) watchStatus {
	t.Helper()
	var st watchStatus
	waitFor(t, timeout, fmt.Sprintf("%.12s in sync at level %s", commit, level), func() bool {
		// The status is read from the cluster: an agent that starts may not
		// answer yet.
		st = watchStatus{}
		if w.api(http.MethodGet, "/v1/workbook/status", &st) != http.StatusOK {
			return false
		}
		return st.State == "idle" && st.Status.LastGoodCommit == commit && st.Status.Phase == "InSync"
	})
	if got := h.level(); got != level {
		t.Fatalf("the Variable is at %q, want %q", got, level)
	}
	if got, _ := h.job(); got != level {
		t.Fatalf("the job is at %q, want %q", got, level)
	}
	return st
}

// applying waits until the watcher runs an apply of commit.
func applying(t *testing.T, w *watcher, commit string) {
	t.Helper()
	waitFor(t, 60*time.Second, fmt.Sprintf("an apply of %.12s", commit), func() bool {
		st := w.status()
		return st.State == "running" || st.Status.Phase == "Applying"
	})
}

func TestTreeChaos(t *testing.T) {
	if os.Getenv("NORCA_E2E_CHAOS") == "" {
		t.Skip("NORCA_E2E_CHAOS is not set")
	}
	need := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is not set", name)
		}
		return v
	}
	region, err := os.ReadFile(need("NORCA_E2E_REGION"))
	if err != nil {
		t.Fatal(err)
	}
	h := &chaosHook{t: t, args: strings.Fields(need("NORCA_E2E_HOOK"))}
	apiNode := need("NORCA_E2E_API_NODE")
	bin := cmp.Or(os.Getenv("NORCA_E2E_DEPLOYER"), "")
	if bin == "" {
		bin = buildDeployer(t)
	}

	repo := newTreeRepo(t)
	cfgDir := t.TempDir()
	key := repo.publicKey(cfgDir)
	listen := freeAddr(t)
	config := filepath.Join(cfgDir, "norca-workbook.hcl")
	body := string(region) + fmt.Sprintf(`
watch {
  listen   = %q
  debounce = "2s"

  binding %q {
    forgejo {
      url    = %q
      branch = "main"
    }

    verify {
      public_keys = [%q]
    }

    webhook {
      secret_key = %q
      events     = ["push"]
    }

    policy {
      mode           = "apply"
      poll_interval  = "15s"
      drift_interval = "1h"
      max_failures   = 50
    }
  }
}
`, listen, chaosBinding, repo.url(), "!file:"+filepath.ToSlash(key), twSecret)
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	var w *watcher
	start := func() *watcher { return startWatcher(t, bin, config, listen) }
	// The log of the watcher when a scenario failed; the status is in the
	// cluster, the runs only in the watcher.
	dump := func(t *testing.T) {
		t.Cleanup(func() {
			if t.Failed() && w.cmd.ProcessState == nil {
				w.dumpLog()
			}
		})
	}

	// The base: the first commit applied on a quiet cluster.
	c1 := repo.commit("level one", chaosTree("one"))
	w = start()
	w.push(repo, c1)
	settled(t, w, h, c1, "one", 4*time.Minute)
	revs := h.revisions()
	t.Logf("level one applied, the release has %d revisions, the leader is %s", revs, h.leader())

	// A. The API the watcher talks to is down when a commit comes, and comes
	// back: the watcher keeps running, and the run of the commit is skipped
	// (the binding status is in the cluster, so the run cannot tell whether
	// it may start). Once the API is back, the next poll runs the commit and
	// applies it once: its package changed, so the change check sends it.
	t.Run("api-down", func(t *testing.T) {
		dump(t)
		h.run("stop", apiNode)
		stopped := true
		defer func() {
			if stopped {
				h.run("start", apiNode)
			}
		}()
		c := repo.commit("level two", chaosTree("two"))
		w.push(repo, c)
		waitFor(t, 2*time.Minute, "a skipped run of the commit while the API is down", func() bool {
			for _, r := range w.runs() {
				if r.CommitSHA == c && r.Phase == "SKIPPED" {
					t.Logf("the run was skipped: %s: %s", r.Details, r.Error)
					return true
				}
			}
			return false
		})
		if code := w.api(http.MethodGet, "/healthz", nil); code != http.StatusOK {
			t.Fatalf("healthz while the API is down: %d", code)
		}
		h.run("start", apiNode)
		stopped = false
		st := settled(t, w, h, c, "two", 5*time.Minute)
		if st.Status.ConsecutiveFailures != 0 || st.Status.LastError != "" {
			t.Fatalf("the status after the recovery: %+v", st.Status)
		}
		if got := h.revisions(); got != revs+1 {
			t.Fatalf("the release has %d revisions, want %d: the commit was applied more than once", got, revs+1)
		}
		revs++
	})

	// B. The leader restarts while an operation runs: the operation ends on
	// the new leader or is retried, and the commit is applied once.
	t.Run("leader-change", func(t *testing.T) {
		dump(t)
		c := repo.commit("level three", chaosTree("three"))
		w.push(repo, c)
		applying(t, w, c)
		time.Sleep(3 * time.Second) // the operation is on the servers
		old := h.leader()
		h.run("restart", old)
		waitFor(t, 2*time.Minute, "a leader", func() bool {
			code, _ := h.api("/v1/status/leader")
			return code == http.StatusOK
		})
		t.Logf("the leader %s restarted, the leader is %s", old, h.leader())
		settled(t, w, h, c, "three", 6*time.Minute)
		t.Logf("the revisions: %s", h.history())
		if got := h.revisions(); got != revs+1 {
			t.Fatalf("the release has %d revisions, want %d", got, revs+1)
		}
		revs++
	})

	// C. The watcher is killed while it applies, and started again: it goes
	// on from the status in the cluster and does not apply the change twice.
	t.Run("watcher-killed", func(t *testing.T) {
		dump(t)
		c := repo.commit("level four", chaosTree("four"))
		w.push(repo, c)
		applying(t, w, c)
		time.Sleep(3 * time.Second)
		_ = w.cmd.Process.Kill()
		_ = w.cmd.Wait()
		t.Logf("the watcher was killed; its output:\n%s", w.output())
		w = start()
		settled(t, w, h, c, "four", 6*time.Minute)
		if got := h.revisions(); got != revs+1 {
			t.Fatalf("the release has %d revisions, want %d: the restarted watcher applied the change again", got, revs+1)
		}
		revs++
	})

	// D. A flapping commit: level five, six and five again in quick
	// succession, the last while the first is applied. The cluster ends at
	// the last commit, and nothing is lost or applied in a wrong order.
	t.Run("flapping", func(t *testing.T) {
		dump(t)
		c5 := repo.commit("level five", chaosTree("five"))
		w.push(repo, c5)
		applying(t, w, c5)
		c6 := repo.commit("level six", chaosTree("six"))
		w.push(repo, c6)
		c7 := repo.commit("level five again", chaosTree("five"))
		w.push(repo, c7)
		settled(t, w, h, c7, "five", 8*time.Minute)
		t.Logf("five %.12s, six %.12s, five again %.12s", c5, c6, c7)
		got := h.revisions()
		// c5, then c7 (c6 debounced away) or c6 and c7: at most three.
		if got < revs+1 || got > revs+3 {
			t.Fatalf("the release has %d revisions, want %d to %d", got, revs+1, revs+3)
		}
		t.Logf("the flapping commits made %d revisions", got-revs)
		revs = got

		// A broken commit between two good ones: the cluster stays, the
		// failure is reported, the next good commit is applied.
		bad := chaosTree("seven")
		bad["namespaces/chaos/variables/config.var.hcl"] = "variable \"config\" {\n  path = \n"
		c8 := repo.commit("a broken file", bad)
		w.push(repo, c8)
		waitFor(t, 2*time.Minute, "the broken commit refused", func() bool {
			return w.status().Status.LastFailedCommit == c8
		})
		if got := h.level(); got != "five" {
			t.Fatalf("a broken commit changed the cluster: %q", got)
		}
		c9 := repo.commit("level eight", chaosTree("eight"))
		w.push(repo, c9)
		settled(t, w, h, c9, "eight", 5*time.Minute)
	})
}
