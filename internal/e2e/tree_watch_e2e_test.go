// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// End-to-end test of tree watch against a running agent without ACLs:
//
//	norca agent -dev &
//	NORCA_E2E_WORKBOOK=1 NORCA_ADDR=http://127.0.0.1:4646 go test -tags e2e -run TestTreeWatch ./internal/e2e/
//
// internal/e2e/tree-watch.sh runs it in a container with an agent built from
// a Norca checkout. The test builds norca-deployer, keeps the tree in a Git
// repository of a temporary directory (commits signed with an OpenPGP key of
// the test, fetched over file://), runs tree watch as a process and drives
// it through webhooks and its API. It takes from half a minute to two: the
// drift check that starts the heal runs once a minute.
package e2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
)

const (
	twNamespace = "tw"
	twBinding   = "tw"
	twToken     = "e2e-api-token"
	twSecret    = "e2e-webhook-secret"
)

// pgpSigner signs the commits of the tree's repository.
type pgpSigner struct{ entity *openpgp.Entity }

func (s pgpSigner) Sign(_ context.Context, message io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&buf, s.entity, message, nil); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// treeRepo is the Git repository of the tree.
type treeRepo struct {
	t    *testing.T
	dir  string
	repo *git.Repository
	key  *openpgp.Entity
}

func newTreeRepo(t *testing.T) *treeRepo {
	t.Helper()
	key, err := openpgp.NewEntity("ops", "", "ops@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false, git.WithDefaultBranch(plumbing.NewBranchReferenceName("main")))
	if err != nil {
		t.Fatal(err)
	}
	return &treeRepo{t: t, dir: dir, repo: repo, key: key}
}

// url is the URL the watcher fetches.
func (r *treeRepo) url() string { return "file://" + filepath.ToSlash(r.dir) }

// publicKey writes the armored public key to a file and returns its path.
func (r *treeRepo) publicKey(dir string) string {
	r.t.Helper()
	var armored bytes.Buffer
	w, err := armor.Encode(&armored, openpgp.PublicKeyType, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.key.Serialize(w); err != nil {
		r.t.Fatal(err)
	}
	_ = w.Close()
	path := filepath.Join(dir, "ops.asc")
	if err := os.WriteFile(path, armored.Bytes(), 0o600); err != nil {
		r.t.Fatal(err)
	}
	return path
}

// commit makes the tree exactly files (removing the others) and commits it
// signed; it returns the commit.
func (r *treeRepo) commit(message string, files map[string]string) string {
	r.t.Helper()
	wt, err := r.repo.Worktree()
	if err != nil {
		r.t.Fatal(err)
	}
	err = filepath.WalkDir(r.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return err
		}
		rel, _ := filepath.Rel(r.dir, path)
		rel = filepath.ToSlash(rel)
		if _, keep := files[rel]; !keep {
			if err := os.Remove(path); err != nil {
				return err
			}
			if _, err := wt.Remove(rel); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	for name, body := range files {
		path := filepath.Join(r.dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			r.t.Fatal(err)
		}
		if _, err := wt.Add(name); err != nil {
			r.t.Fatal(err)
		}
	}
	h, err := wt.Commit(message, &git.CommitOptions{
		Author:            &object.Signature{Name: "ops", Email: "ops@example.com", When: time.Now()},
		Signer:            pgpSigner{r.key},
		AllowEmptyCommits: true,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return h.String()
}

// tree is the files of the e2e tree: the namespace, a Variable of level,
// and the extra files.
func tree(level string, extra map[string]string) map[string]string {
	files := map[string]string{
		"workbook.hcl":                           "workbook {\n  name    = \"tw\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n",
		"global/namespaces/tw.namespace.hcl":     "namespace \"tw\" {\n  description = \"workbook watch e2e\"\n}\n",
		"namespaces/tw/variables/config.var.hcl": "variable \"config\" {\n  path = \"tw/config\"\n\n  items {\n    level = \"" + level + "\"\n  }\n}\n",
	}
	for k, v := range extra {
		files[k] = v
	}
	return files
}

// watcherJob is a job of the watcher's own name: the watcher must hold it.
const watcherJob = `job "watcher" {
  type        = "service"
  datacenters = ["*"]

  group "w" {
    task "w" {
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
`

// norca talks to the agent.
type norca struct {
	t    *testing.T
	addr string
	// token is sent with every request when it is set (an agent with
	// ACLs).
	token string
}

func (n *norca) do(method, path string, body any) (int, []byte) {
	n.t.Helper()
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	// Not the test's context: a cleanup reads the cluster after it ended.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, n.addr+path, rd)
	if err != nil {
		n.t.Fatal(err)
	}
	if n.token != "" {
		req.Header.Set("X-Nomad-Token", n.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		n.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// level is the item level of the Variable tw/config; "" when it is missing.
func (n *norca) level() string {
	n.t.Helper()
	code, body := n.do(http.MethodGet, "/v1/var/tw/config?namespace="+twNamespace, nil)
	if code == http.StatusNotFound {
		return ""
	}
	var v struct{ Items map[string]string }
	if code != http.StatusOK || json.Unmarshal(body, &v) != nil {
		n.t.Fatalf("GET the Variable: %d %s", code, body)
	}
	return v.Items["level"]
}

func (n *norca) exists(path string) bool {
	n.t.Helper()
	code, body := n.do(http.MethodGet, path, nil)
	switch code {
	case http.StatusOK:
		return true
	case http.StatusNotFound:
		return false
	}
	n.t.Fatalf("GET %s: %d %s", path, code, body)
	return false
}

// watcher is a running tree watch.
type watcher struct {
	t    *testing.T
	cmd  *exec.Cmd
	addr string
	mu   sync.Mutex
	out  bytes.Buffer
}

func (w *watcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

func (w *watcher) output() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.String()
}

// startWatcher runs tree watch with the configuration and waits for its
// API.
func startWatcher(t *testing.T, bin, config, addr string, args ...string) *watcher {
	t.Helper()
	w := &watcher{t: t, addr: "http://" + addr}
	w.cmd = exec.Command(bin, append([]string{"workbook", "watch", "--config", config}, args...)...) //nolint:gosec // the binary the test built
	w.cmd.Env = append(os.Environ(), "NORCA_WORKBOOK_API_TOKEN="+twToken)
	w.cmd.Stdout, w.cmd.Stderr = w, w
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.stop)
	waitFor(t, 15*time.Second, "the watcher's API", func() bool {
		resp, err := http.Get(w.addr + "/healthz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	return w
}

// stop stops the watcher as a service manager would, and waits for it.
func (w *watcher) stop() {
	if w.cmd.ProcessState != nil {
		return
	}
	if w.t.Failed() {
		w.dumpLog()
	}
	if runtime.GOOS == "windows" {
		_ = w.cmd.Process.Kill()
	} else {
		_ = w.cmd.Process.Signal(os.Interrupt)
	}
	done := make(chan struct{})
	go func() { _ = w.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(45 * time.Second):
		_ = w.cmd.Process.Kill()
		<-done
	}
	if w.t.Failed() {
		w.t.Logf("the watcher's output:\n%s", w.output())
	}
}

// dumpLog logs the watcher's log of its runs.
func (w *watcher) dumpLog() {
	req, _ := http.NewRequest(http.MethodGet, w.addr+"/v1/workbook/logs?tail=300", nil)
	req.Header.Set("Authorization", "Bearer "+twToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Logf("the watcher's log: %v", err)
		return
	}
	defer resp.Body.Close()
	var entries []struct {
		Timestamp time.Time `json:"timestamp"`
		Trigger   string    `json:"trigger"`
		Phase     string    `json:"phase"`
		CommitSHA string    `json:"commit_sha"`
		Details   string    `json:"details"`
		Error     string    `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&entries)
	var b strings.Builder
	for _, e := range entries {
		fmt.Fprintf(&b, "%s %-8s %-9s %.12s %s", e.Timestamp.Format("15:04:05.000"), e.Trigger, e.Phase, e.CommitSHA, e.Details)
		if e.Error != "" {
			fmt.Fprintf(&b, " (error: %s)", e.Error)
		}
		b.WriteString("\n")
	}
	w.t.Logf("the watcher's log:\n%s", b.String())
}

// api calls the watcher's API with the token and decodes the answer.
func (w *watcher) api(method, path string, out any) int {
	w.t.Helper()
	req, _ := http.NewRequestWithContext(w.t.Context(), method, w.addr+path, nil)
	req.Header.Set("Authorization", "Bearer "+twToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(body, out); err != nil {
			w.t.Fatalf("%s %s: %v: %s", method, path, err, body)
		}
	}
	return resp.StatusCode
}

// watchStatus is the part of GET /v1/workbook/status the test reads.
type watchStatus struct {
	State  string `json:"state"`
	Status struct {
		Phase               string    `json:"phase"`
		LastAppliedCommit   string    `json:"lastAppliedCommit"`
		LastApplied         time.Time `json:"lastApplied"`
		LastGoodCommit      string    `json:"lastGoodCommit"`
		LastFailedCommit    string    `json:"lastFailedCommit"`
		LastError           string    `json:"lastError"`
		LastPoll            time.Time `json:"lastPoll"`
		LastHeal            time.Time `json:"lastHeal"`
		Frozen              string    `json:"frozen"`
		Retryable           bool      `json:"retryable"`
		ConsecutiveFailures int       `json:"consecutiveFailures"`
		Stacks              []struct {
			Stack   string `json:"stack"`
			Outcome string `json:"outcome"`
			Reason  string `json:"reason"`
		} `json:"stacks"`
	} `json:"status"`
}

func (w *watcher) status() watchStatus {
	w.t.Helper()
	var st watchStatus
	if code := w.api(http.MethodGet, "/v1/workbook/status", &st); code != http.StatusOK {
		w.t.Fatalf("status %d", code)
	}
	return st
}

// runs are the outcomes of the runs the watcher made.
type runEntry struct {
	Phase     string `json:"phase"`
	CommitSHA string `json:"commit_sha"`
	Details   string `json:"details"`
	Error     string `json:"error"`
}

func (w *watcher) runs() []runEntry {
	w.t.Helper()
	var runs []runEntry
	w.api(http.MethodGet, "/v1/workbook/runs?tail=100", &runs)
	return runs
}

// waitRuns waits for n runs and returns the last.
func (w *watcher) waitRuns(n int) runEntry {
	w.t.Helper()
	var runs []runEntry
	waitFor(w.t, 90*time.Second, fmt.Sprintf("run %d", n), func() bool {
		runs = w.runs()
		return len(runs) >= n
	})
	return runs[n-1]
}

// waitRun waits for the k-th run of commit (from 1) and returns it.
func (w *watcher) waitRun(commit string, k int) runEntry {
	w.t.Helper()
	var found []runEntry
	waitFor(w.t, 90*time.Second, fmt.Sprintf("run %d of %.12s", k, commit), func() bool {
		found = found[:0]
		for _, r := range w.runs() {
			if r.CommitSHA == commit {
				found = append(found, r)
			}
		}
		return len(found) >= k
	})
	return found[k-1]
}

// push posts a signed Forgejo push of commit of the repository to the
// watcher.
func (w *watcher) push(repo *treeRepo, commit string) {
	w.t.Helper()
	payload := []byte(`{"ref":"refs/heads/main","after":"` + commit + `","repository":{"clone_url":"` + repo.url() + `"}}`)
	mac := hmac.New(sha256.New, []byte(twSecret))
	mac.Write(payload)
	req, _ := http.NewRequestWithContext(w.t.Context(), http.MethodPost, w.addr+"/v1/workbook/webhook", bytes.NewReader(payload))
	req.Header.Set("X-Forgejo-Event", "push")
	req.Header.Set("X-Forgejo-Signature", hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"matched_bindings":1`) {
		w.t.Fatalf("webhook: %d %s", resp.StatusCode, body)
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// buildDeployer builds norca-deployer into a temporary directory.
func buildDeployer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "norca-deployer")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/norca-deployer")
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestTreeWatch(t *testing.T) {
	if os.Getenv("NORCA_E2E_WORKBOOK") == "" {
		t.Skip("NORCA_E2E_WORKBOOK is not set")
	}
	n := &norca{t: t, addr: cmp.Or(os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646")}
	if code, body := n.do(http.MethodGet, "/v1/agent/self", nil); code != http.StatusOK {
		t.Fatalf("the agent at %s: %d %s", n.addr, code, body)
	}

	bin := buildDeployer(t)
	repo := newTreeRepo(t)
	cfgDir := t.TempDir()
	key := repo.publicKey(cfgDir)
	listen := freeAddr(t)

	// writeConfig writes the startup configuration, with a change window
	// when window is set.
	writeConfig := func(name, window string) string {
		line := ""
		if window != "" {
			line = fmt.Sprintf("      window         = %q\n", window)
		}
		path := filepath.Join(cfgDir, name)
		body := fmt.Sprintf(`region "global" {
  address = %q
}

watch {
  listen   = %q
  debounce = "1s"

  self {
    namespace = "tw"
    job       = "watcher"
  }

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
      poll_interval  = "10s"
      drift_interval = "1m"
      heal           = ["variable"]
      max_failures   = 2
%s    }
  }
}
`, n.addr, listen, twBinding, repo.url(), "!file:"+filepath.ToSlash(key), twSecret, line)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	config := writeConfig("norca-workbook.hcl", "")

	c1 := repo.commit("the namespace and the Variable", tree("one", nil))

	// A. Plan only: the commit is planned, nothing is written.
	t.Run("plan-only", func(t *testing.T) {
		w := startWatcher(t, bin, config, listen, "--mode", "plan-only", "--no-poll")
		req, _ := http.NewRequest(http.MethodGet, w.addr+"/v1/workbook/status", nil)
		if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status without the token: %v %v", resp, err)
		}
		w.push(repo, c1)
		if run := w.waitRuns(1); run.Phase != "SUCCESS" || !strings.Contains(run.Details, "planned") {
			t.Fatalf("run %+v", run)
		}
		st := w.status()
		if st.State != "idle" || st.Status.LastGoodCommit != c1 || st.Status.LastAppliedCommit != "" {
			t.Fatalf("status %+v", st)
		}
		if n.exists("/v1/namespace/" + twNamespace) {
			t.Fatal("a plan-only watcher created the namespace")
		}
		w.stop()
	})

	// B. Apply: the same commit is applied on a sync.
	var applied time.Time
	t.Run("apply", func(t *testing.T) {
		w := startWatcher(t, bin, config, listen, "--no-poll")
		if code := w.api(http.MethodPost, "/v1/workbook/sync", nil); code != http.StatusAccepted {
			t.Fatalf("sync %d", code)
		}
		if run := w.waitRuns(1); run.Phase != "SUCCESS" || !strings.Contains(run.Details, "applied") {
			t.Fatalf("run %+v", run)
		}
		st := w.status()
		if st.Status.LastAppliedCommit != c1 || st.Status.Phase != "InSync" {
			t.Fatalf("status %+v", st)
		}
		if got := n.level(); got != "one" {
			t.Fatalf("level %q", got)
		}
		applied = st.Status.LastApplied
		w.stop()
	})

	// C. A restarted watcher polls and does not apply the unchanged commit.
	t.Run("restart", func(t *testing.T) {
		w := startWatcher(t, bin, config, listen)
		polled := w.status().Status.LastPoll
		waitFor(t, 30*time.Second, "a poll", func() bool { return w.status().Status.LastPoll.After(polled) })
		time.Sleep(2 * time.Second)
		if runs := w.runs(); len(runs) != 0 {
			t.Fatalf("runs after a restart: %+v", runs)
		}
		if st := w.status(); !st.Status.LastApplied.Equal(applied) {
			t.Fatalf("applied again: %v, was %v", st.Status.LastApplied, applied)
		}
		w.stop()
	})

	// The rest runs on pushes only, so that a poll never races a push.
	w := startWatcher(t, bin, config, listen, "--no-poll")

	// D. A push of a new commit applies it.
	c2 := repo.commit("level two", tree("two", nil))
	t.Run("push", func(t *testing.T) {
		w.push(repo, c2)
		waitFor(t, 90*time.Second, "level two", func() bool { return n.level() == "two" })
		waitFor(t, 10*time.Second, "the status", func() bool { return w.status().Status.LastAppliedCommit == c2 })

		// The graph of the tree of the last run.
		req, _ := http.NewRequest(http.MethodGet, w.addr+"/v1/workbook/graph?format=mermaid", nil)
		req.Header.Set("Authorization", "Bearer "+twToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		graph, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Norca-Workbook-Commit") != c2 || !strings.Contains(string(graph), "workbook-ns-tw") {
			t.Fatalf("graph: %d %q %s", resp.StatusCode, resp.Header.Get("X-Norca-Workbook-Commit"), graph)
		}
	})

	// E. A commit that changes the watcher's own job is held, with the
	// rest of its stack.
	c3 := repo.commit("the watcher's job", tree("three", map[string]string{"namespaces/tw/jobs/watcher.norca.hcl": watcherJob}))
	t.Run("own job", func(t *testing.T) {
		w.push(repo, c3)
		if run := w.waitRun(c3, 1); run.Phase != "SUCCESS" {
			t.Fatalf("run %+v", run)
		}
		held := false
		for _, s := range w.status().Status.Stacks {
			if s.Stack == "workbook-ns-tw" && s.Outcome == "held" && strings.Contains(s.Reason, "own job tw/watcher") {
				held = true
			}
		}
		if !held {
			t.Fatalf("not held: %+v", w.status().Status.Stacks)
		}
		if got := n.level(); got != "two" {
			t.Fatalf("level %q: the held stack was applied", got)
		}
		if n.exists("/v1/job/watcher?namespace=" + twNamespace) {
			t.Fatal("the watcher's own job was registered")
		}
	})

	// F. A paused watcher skips a push; resumed, a sync applies it.
	t.Run("pause", func(t *testing.T) {
		if code := w.api(http.MethodPost, "/v1/workbook/pause?reason=e2e", nil); code != http.StatusOK {
			t.Fatalf("pause %d", code)
		}
		c4 := repo.commit("level four, no job", tree("four", nil))
		if st := w.status(); st.State != "paused" {
			t.Fatalf("state %s", st.State)
		}
		w.push(repo, c4)
		if run := w.waitRun(c4, 1); run.Phase != "SKIPPED" {
			t.Fatalf("run %+v", run)
		}
		if got := n.level(); got != "two" {
			t.Fatalf("level %q while paused", got)
		}
		if code := w.api(http.MethodPost, "/v1/workbook/resume", nil); code != http.StatusOK {
			t.Fatalf("resume %d", code)
		}
		w.api(http.MethodPost, "/v1/workbook/sync", nil)
		waitFor(t, 90*time.Second, "level four", func() bool { return n.level() == "four" })
		waitFor(t, 10*time.Second, "the status", func() bool { return w.status().Status.LastAppliedCommit == c4 })
	})

	// G. An invalid commit fails and is not retried; a second failure of it
	// (gitops sync runs it anyway) makes the watcher degraded; a good commit
	// clears it.
	c5 := repo.commit("an invalid file", tree("five", map[string]string{"namespaces/tw/jobs/x.hcl": "job {}"}))
	t.Run("invalid", func(t *testing.T) {
		w.push(repo, c5)
		if run := w.waitRun(c5, 1); run.Phase != "FAILED" || !strings.Contains(run.Error, "the extension names no kind") {
			t.Fatalf("run %+v", run)
		}
		st := w.status()
		if st.Status.LastFailedCommit != c5 || st.Status.Retryable || st.Status.Phase != "Failed" || st.State != "idle" {
			t.Fatalf("status %+v", st)
		}
		w.api(http.MethodPost, "/v1/workbook/sync", nil)
		if run := w.waitRun(c5, 2); run.Phase != "FAILED" {
			t.Fatalf("run %+v", run)
		}
		if st := w.status(); st.State != "degraded" || st.Status.ConsecutiveFailures != 2 {
			t.Fatalf("status %+v", st)
		}
		if got := n.level(); got != "four" {
			t.Fatalf("level %q after an invalid commit", got)
		}

		c6 := repo.commit("level six", tree("six", nil))
		w.push(repo, c6)
		waitFor(t, 90*time.Second, "level six", func() bool { return n.level() == "six" })
		waitFor(t, 10*time.Second, "the status", func() bool {
			st := w.status()
			return st.State == "idle" && st.Status.ConsecutiveFailures == 0 && st.Status.LastAppliedCommit == c6
		})
	})

	// H. A Variable changed by hand is healed from the last good commit.
	t.Run("heal", func(t *testing.T) {
		code, body := n.do(http.MethodPut, "/v1/var/tw/config?namespace="+twNamespace,
			map[string]any{"Namespace": twNamespace, "Path": "tw/config", "Items": map[string]string{"level": "by hand"}})
		if code != http.StatusOK {
			t.Fatalf("PUT the Variable: %d %s", code, body)
		}
		waitFor(t, 150*time.Second, "the heal", func() bool { return n.level() == "six" })
		if st := w.status(); st.Status.LastHeal.IsZero() {
			t.Fatalf("status %+v", st)
		}
	})

	// I. A freeze file: the commit is only planned, the state says frozen;
	// a commit without it applies.
	t.Run("freeze", func(t *testing.T) {
		c7 := repo.commit("frozen", tree("seven", map[string]string{"freeze": "incident 42: failover\n"}))
		w.push(repo, c7)
		if run := w.waitRun(c7, 1); run.Phase != "SUCCESS" || !strings.Contains(run.Details, "planned") {
			t.Fatalf("run %+v", run)
		}
		if st := w.status(); st.State != "frozen" || st.Status.Frozen != "incident 42: failover" {
			t.Fatalf("status %+v", st)
		}
		w.api(http.MethodPost, "/v1/workbook/sync", nil)
		if run := w.waitRun(c7, 2); !strings.Contains(run.Details, "planned") {
			t.Fatalf("a sync of a frozen commit: %+v", run)
		}
		if got := n.level(); got != "six" {
			t.Fatalf("level %q while frozen", got)
		}
		c8 := repo.commit("thawed", tree("eight", nil))
		w.push(repo, c8)
		waitFor(t, 90*time.Second, "level eight", func() bool { return n.level() == "eight" })
		waitFor(t, 10*time.Second, "the status", func() bool { return w.status().State == "idle" })
	})
	w.stop()

	// J. A change window that is closed: a push is only planned and the
	// state says waiting; a sync applies.
	t.Run("window", func(t *testing.T) {
		closed := time.Now().UTC().Add(48 * time.Hour).Weekday().String()[:3] + " 00:00-24:00 UTC"
		w := startWatcher(t, bin, writeConfig("window.hcl", closed), listen, "--no-poll")
		c9 := repo.commit("level nine", tree("nine", nil))
		w.push(repo, c9)
		if run := w.waitRun(c9, 1); run.Phase != "SUCCESS" || !strings.Contains(run.Details, "planned") {
			t.Fatalf("run %+v", run)
		}
		if st := w.status(); st.State != "waiting" || n.level() != "eight" {
			t.Fatalf("status %+v, level %q", st, n.level())
		}
		w.api(http.MethodPost, "/v1/workbook/sync", nil)
		waitFor(t, 90*time.Second, "level nine", func() bool { return n.level() == "nine" })
		waitFor(t, 10*time.Second, "the status", func() bool { return w.status().State == "idle" })

		// K. SIGHUP reads the configuration again: without the window a push
		// applies at once.
		if runtime.GOOS == "windows" {
			return
		}
		writeConfig("window.hcl", "")
		if err := w.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 10*time.Second, "the reload", func() bool {
			var logs []runEntry
			w.api(http.MethodGet, "/v1/workbook/logs?tail=50", &logs)
			for _, e := range logs {
				if e.Phase == "RELOAD" {
					return true
				}
			}
			return false
		})
		c10 := repo.commit("level ten", tree("ten", nil))
		w.push(repo, c10)
		waitFor(t, 90*time.Second, "level ten", func() bool { return n.level() == "ten" })
	})
}
