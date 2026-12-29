// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// stackRepo serves the archive of a repository with a stack at stacks/a, as
// a Forgejo does.
func stackRepo(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{
		"r/stacks/a/stack.hcl": "rigger {\n  name      = \"demo\"\n  namespace = \"production\"\n}\n",
		"r/stacks/a/.env":      "TOKEN=secret",
		"r/README.md":          "not of the stack",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gz.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(buf.Bytes())
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/o/r.git"
}

// cluster is a Norca API that answers a plan with one release to install,
// and records what it is asked.
type cluster struct {
	mu     sync.Mutex
	calls  []string
	tokens []string
	bodies []map[string]json.RawMessage
	// info is the answer of GET /v1/rigger/info; empty is HTTP 404, as
	// servers before the evaluation in a process of their own answer.
	info string
	// checks counts the checks of which stacks changed
	// (POST /v1/rigger/stack/check), which the test cluster does not have:
	// HTTP 404, and every stack is sent. They are not in calls.
	checks int
}

func newCluster(t *testing.T) (*cluster, string) {
	t.Helper()
	c := &cluster{}
	srv := httptest.NewServer(c.handler())
	t.Cleanup(srv.Close)
	return c, srv.URL
}

// handler answers a plan with one release to install.
func (c *cluster) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		if r.Method == http.MethodPost && r.URL.Path == "/v1/rigger/stack/check" {
			c.checks++
			http.Error(w, "unknown Rigger stack path", http.StatusNotFound)
			return
		}
		c.calls = append(c.calls, r.Method+" "+r.URL.RequestURI())
		c.tokens = append(c.tokens, r.Header.Get("X-Nomad-Token"))
		var members map[string]json.RawMessage
		_ = json.Unmarshal(body, &members)
		c.bodies = append(c.bodies, members)
		if r.Method == http.MethodGet && r.URL.Path == "/v1/rigger/info" && c.info != "" {
			_, _ = w.Write([]byte(c.info))
			return
		}
		// The status of a binding: none yet, and a write is taken.
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/var/") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if r.Method != http.MethodPut || r.URL.Path != "/v1/rigger/stack/plan" {
			http.Error(w, "the test cluster only plans", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"Plan":{"stack":"demo","region":"global","releases":[` +
			`{"release":{"namespace":"production","name":"cache"},"action":"install","module":{"name":"redis","version":"0.4.1"}}],"outputs":[]},"Warnings":null}`))
	})
}

// newMutualTLSCluster is a cluster whose API verifies its clients
// (security.verify_https_client): it returns its address and the files of
// its CA and of a client certificate it takes.
func newMutualTLSCluster(t *testing.T) (c *cluster, addr, caFile, certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "operator"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	clientCA, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	c = &cluster{}
	srv := httptest.NewUnstartedServer(c.handler())
	pool := x509.NewCertPool()
	pool.AddCert(clientCA)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	caFile, certFile, keyFile = filepath.Join(dir, "ca.pem"), filepath.Join(dir, "cli.pem"), filepath.Join(dir, "cli-key.pem")
	for file, block := range map[string]*pem.Block{
		caFile:   {Type: "CERTIFICATE", Bytes: srv.Certificate().Raw},
		certFile: {Type: "CERTIFICATE", Bytes: der},
		keyFile:  {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return c, srv.URL, caFile, certFile, keyFile
}

// gitops run reaches a cluster that verifies its clients with the client
// certificate of the flags or of NORCA_CLIENT_CERT and NORCA_CLIENT_KEY,
// as the norca CLI does (review G6.2).
func TestGitOpsRun_PresentsAClientCertificate(t *testing.T) {
	c, server, caFile, certFile, keyFile := newMutualTLSCluster(t)
	repo := stackRepo(t)
	args := []string{"gitops", "run", "--server", server, "--norca-ca-cert", caFile,
		"--provider", "forgejo", "--url", repo, "--subpath", "stacks/a", "--namespace", "production", "--mode", "plan-only"}

	if code, _, _ := execute(t, args...); code == exitOK {
		t.Fatal("the cluster must refuse a run without a client certificate")
	}
	code, stdout, stderr := execute(t, append(args, "--norca-client-cert", certFile, "--norca-client-key", keyFile)...)
	if code != exitOK || !strings.Contains(stdout, "[OK] stack demo planned") {
		t.Fatalf("flags: code %d stdout %s stderr %s", code, stdout, stderr)
	}
	t.Setenv("NORCA_CLIENT_CERT", certFile)
	t.Setenv("NORCA_CLIENT_KEY", keyFile)
	if code, stdout, stderr := execute(t, args...); code != exitOK || !strings.Contains(stdout, "[OK] stack demo planned") {
		t.Fatalf("environment: code %d stdout %s stderr %s", code, stdout, stderr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.calls) != 2 {
		t.Fatalf("calls %v", c.calls)
	}

	// A certificate without its key is an error, not a run without it.
	t.Setenv("NORCA_CLIENT_KEY", "")
	if code, _, stderr := execute(t, args...); code == exitOK || !strings.Contains(stderr, "client certificate") {
		t.Fatalf("code %d stderr %s", code, stderr)
	}
}

func TestGitOpsRun_PlansAStackOfTheFlags(t *testing.T) {
	c, server := newCluster(t)
	t.Setenv("NORCA_TOKEN", "cluster-token")
	t.Setenv("GIT_TOKEN", "git-token")

	code, stdout, stderr := execute(t, "gitops", "run", "--server", server,
		"--provider", "forgejo", "--url", stackRepo(t), "--subpath", "stacks/a", "--token-env", "GIT_TOKEN",
		"--namespace", "production", "--mode", "plan-only", "--prune", "--var", "replicas=5", "--var", "name=web")
	if code != exitOK {
		t.Fatalf("code %d stderr %s", code, stderr)
	}
	for _, want := range []string{
		"Binding:      command-line",
		`Target:       namespace "production", region "" (mode: plan-only, prune: true)`,
		"[FETCH] fetching the stack from ",
		"[PLAN] plan of the stack demo (region global): 1 install",
		"[PLAN] install production/cache: module redis 0.4.1",
		"[PLAN] the binding only plans: nothing is applied",
		"[OK] stack demo planned, nothing applied",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout+stderr, "git-token") || strings.Contains(stdout+stderr, "cluster-token") {
		t.Errorf("a credential is in the output:\n%s\n%s", stdout, stderr)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.calls) != 1 || c.calls[0] != "PUT /v1/rigger/stack/plan?namespace=production" || c.tokens[0] != "cluster-token" {
		t.Fatalf("calls %v tokens %v", c.calls, c.tokens)
	}
	// The servers were asked first whether the stack changed; the test
	// cluster cannot tell, and the stack is sent with a warning.
	if c.checks != 1 || !strings.Contains(stdout, "[CHECK] warning: the servers cannot check stacks; every stack is sent") {
		t.Errorf("%d checks, stdout:\n%s", c.checks, stdout)
	}
	body := c.bodies[0]
	// The values of --var are text: the servers convert them to the types
	// of the variables.
	if string(body["ValuesJSON"]) != `{"name":"web","replicas":"5"}` || string(body["Prune"]) != "true" {
		t.Errorf("values %s prune %s", body["ValuesJSON"], body["Prune"])
	}
	var origin map[string]string
	if err := json.Unmarshal(body["Origin"], &origin); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(origin["repository"], "/o/r.git") || origin["ref"] != "main" {
		t.Errorf("origin %v", origin)
	}
	var files []byte
	if err := json.Unmarshal(body["Files"], &files); err != nil || len(files) == 0 {
		t.Fatalf("files: %v", err)
	}
	names := tarNames(t, files)
	if strings.Join(names, " ") != ".rigger-stack.json rigger.package.json stack.hcl" {
		t.Errorf("the archive has %v", names)
	}
}

func tarNames(t *testing.T, archive []byte) []string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

// gitops run sends a stack no signature vouches for to apply only to servers
// that evaluate stacks in a process of their own: older servers (no GET
// /v1/rigger/info) are asked and sent nothing; a run that only plans, by
// hand, needs no such servers.
func TestGitOpsRun_UnsignedApplyAsksTheServers(t *testing.T) {
	repo := stackRepo(t)
	key := filepath.Join(t.TempDir(), "release.asc")
	if err := os.WriteFile(key, []byte("not a key"), 0600); err != nil {
		t.Fatal(err)
	}
	const process = `{"Version":"0.4.0","Evaluation":{"Mode":"process","MaxMemory":1073741824,"MemoryEnforced":true,"MaxTime":300000000000}}`
	info := "GET /v1/rigger/info?namespace=production"
	plan := "PUT /v1/rigger/stack/plan?namespace=production"

	for name, tc := range map[string]struct {
		info  string
		args  []string
		code  int
		want  []string
		calls []string
	}{
		"the default mode, older servers": {"", nil, exitError,
			[]string{"gitops binding command-line", "HTTP 404", "process of their own", "verify block", "--verify-key-file", "--mode plan-only"}, []string{info}},
		"apply, older servers":           {"", []string{"--mode", "apply"}, exitError, []string{"HTTP 404", "--verify-key-file"}, []string{info}},
		"apply without the check, older": {"", []string{"--mode", "apply", "--no-verify"}, exitError, []string{"HTTP 404", "--verify-key-file"}, []string{info}},
		"another mode":                   {`{"Evaluation":{"Mode":"inline"}}`, nil, exitError, []string{`mode "inline"`, "--verify-key-file"}, []string{info}},
		// Servers that evaluate in a process of their own get the plan; the
		// test cluster refuses the apply that follows.
		"a process of their own": {process, nil, exitError, []string{"apply: HTTP 404"}, []string{info, plan, "PUT /v1/rigger/stack/apply?namespace=production"}},
		"plan-only by hand":      {"", []string{"--mode", "plan-only"}, exitOK, nil, []string{plan}},
		"an unknown mode":        {"", []string{"--mode", "dry-run"}, exitError, []string{`--mode "dry-run" is not apply or plan-only`}, nil},
		// With a key the run goes on to the fetch, where the key is read.
		"apply with a key file": {"", []string{"--verify-key-file", key}, exitError, []string{"public key 1"}, nil},
		// What a release was given is of the stack now.
		"a release name": {"", []string{"--name", "payment"}, exitUsage, []string{"unknown flag: --name"}, nil},
		"atomic":         {"", []string{"--atomic"}, exitUsage, []string{"unknown flag: --atomic"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newCluster(t)
			c.info = tc.info
			args := append([]string{"gitops", "run", "--server", server, "--provider", "forgejo", "--url", repo, "--subpath", "stacks/a",
				"--namespace", "production"}, tc.args...)
			code, _, stderr := execute(t, args...)
			if code != tc.code {
				t.Fatalf("code %d stderr %s", code, stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %s", want, stderr)
				}
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if !slices.Equal(c.calls, tc.calls) {
				t.Fatalf("calls %v", c.calls)
			}
		})
	}
}

// A binding of the plan runs with its policy; the flags change it for one
// run.
func TestGitOpsRun_BindingOfThePlan(t *testing.T) {
	c, server := newCluster(t)
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + stackRepo(t) + "\n          subpath: stacks/a\n" +
		"        values:\n          replicas: 3\n        policy:\n          mode: plan-only\n          poll_interval: 'off'\n"
	if err := os.WriteFile(plan, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := execute(t, "gitops", "run", "-c", plan, "--server", server, "--var", "name=web")
	if code != exitOK {
		t.Fatalf("code %d stderr %s", code, stderr)
	}
	if !strings.Contains(stdout, "Binding:      platform") || !strings.Contains(stdout, "(mode: plan-only, prune: false)") {
		t.Errorf("stdout:\n%s", stdout)
	}
	c.mu.Lock()
	if got := string(c.bodies[0]["ValuesJSON"]); got != `{"name":"web","replicas":3}` {
		t.Errorf("values %s", got)
	}
	c.mu.Unlock()

	// --full sends the stack without asking the servers whether it changed.
	if code, _, stderr = execute(t, "gitops", "run", "-c", plan, "--server", server, "--full"); code != exitOK {
		t.Fatalf("--full: code %d stderr %s", code, stderr)
	}
	c.mu.Lock()
	if c.checks != 1 || len(c.calls) != 2 {
		t.Errorf("--full: %d checks, calls %v", c.checks, c.calls)
	}
	c.mu.Unlock()

	// The flag turns the binding to apply, which it has no keys for.
	code, _, stderr = execute(t, "gitops", "run", "-c", plan, "--server", server, "--mode", "apply")
	if code != exitError || !strings.Contains(stderr, "gitops binding platform") || !strings.Contains(stderr, "--verify-key-file") {
		t.Fatalf("code %d stderr %s", code, stderr)
	}

	// The status of the bindings says what each does.
	code, stdout, stderr = execute(t, "gitops", "status", "-c", plan)
	if code != exitOK {
		t.Fatalf("code %d stderr %s", code, stderr)
	}
	for _, want := range []string{"Binding:   platform", "Stack:   stacks/a (Namespace: production, Region: )", "Policy:  mode: plan-only, prune: false, verify: false"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// Without --provider the provider of --url is guessed from its host, as a
// fetch of the options would (review G6.5).
func TestGitOpsRun_ProviderOfTheURL(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/o/r.git":         "github",
		"https://gitlab.example.com/g/p.git": "gitlab",
		"https://gitea.example.com/o/r.git":  "gitea",
		"https://git.example.com/o/r.git":    "forgejo",
	} {
		f := &runFlags{url: url}
		b, _, err := f.pickBinding()
		if err != nil {
			t.Fatal(err)
		}
		if got := b.EffectiveProvider(); got != want || b.EffectiveRepo().URL != url {
			t.Errorf("%s: provider %s, want %s", url, got, want)
		}
	}
	f := &runFlags{url: "https://github.com/o/r.git", provider: "forgejo"}
	if b, _, err := f.pickBinding(); err != nil || b.EffectiveProvider() != "forgejo" {
		t.Fatalf("--provider: %v %v", b, err)
	}
}

// fakeLogs is the logs API of a daemon: its entries, all of them after
// ?after=, else the last ?tail=.
type fakeLogs struct {
	mu       sync.Mutex
	entries  []gitops.LogEntry
	requests int
}

func (f *fakeLogs) add(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for range n {
		f.entries = append(f.entries, gitops.LogEntry{ID: fmt.Sprintf("log-%d", len(f.entries)+1), Phase: "PLAN", Details: fmt.Sprintf("entry %d", len(f.entries)+1)})
	}
}

func (f *fakeLogs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	out := f.entries
	if after := r.URL.Query().Get("after"); after != "" {
		n, _ := gitops.LogSeq(after)
		if int(n) > len(f.entries) {
			// A daemon that restarted: everything, flagged.
			w.Header().Set("X-Gitops-Log-Restarted", "1")
			n = 0
		}
		out = f.entries[n:]
	} else if tail, _ := strconv.Atoi(r.URL.Query().Get("tail")); tail < len(out) {
		out = out[len(out)-tail:]
	}
	if len(f.entries) > 0 {
		w.Header().Set("X-Gitops-Log-Last", f.entries[len(f.entries)-1].ID)
	}
	_ = json.NewEncoder(w).Encode(out)
}

// gitops logs -f prints every entry the daemon logged, also more than
// --tail between two reads (review G6.8).
func TestGitOpsLogs_FollowPrintsEveryEntry(t *testing.T) {
	daemon := &fakeLogs{}
	daemon.add(1)
	srv := httptest.NewServer(daemon)
	defer srv.Close()

	var out syncBuffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd.SetContext(ctx)
	f := &logsFlags{addr: srv.URL, tail: 50, follow: true, every: 10 * time.Millisecond}
	done := make(chan error, 1)
	go func() { done <- f.run(cmd, "") }()

	// The first read is done: 120 entries come before the next.
	deadline := time.Now().Add(3 * time.Second)
	for daemon.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	daemon.add(120)
	for strings.Count(out.String(), "entry ") < 121 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(out.String(), "entry "); got != 121 {
		t.Fatalf("%d entries printed, want 121:\n%s", got, out.String())
	}
}

// gitops logs -f says that the daemon restarted, and prints its new log
// from its first entry (review of fix/review-2026-12-01, B10).
func TestGitOpsLogs_FollowSaysTheDaemonRestarted(t *testing.T) {
	daemon := &fakeLogs{}
	daemon.add(5)
	srv := httptest.NewServer(daemon)
	defer srv.Close()

	var out syncBuffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd.SetContext(ctx)
	f := &logsFlags{addr: srv.URL, tail: 50, follow: true, every: 10 * time.Millisecond}
	done := make(chan error, 1)
	go func() { done <- f.run(cmd, "") }()

	deadline := time.Now().Add(3 * time.Second)
	for daemon.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	// The daemon restarts: its numbers start again.
	daemon.mu.Lock()
	daemon.entries = nil
	daemon.mu.Unlock()
	daemon.add(2)
	for strings.Count(out.String(), "entry ") < 7 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(out.String(), "entry "); got != 7 || !strings.Contains(out.String(), "the daemon restarted") {
		t.Fatalf("%d entries printed, want 7 and the restart:\n%s", got, out.String())
	}
}

func (f *fakeLogs) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// syncBuffer is a buffer the command writes while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// gitops status shows the webhook of a binding also when it names no
// events (it takes pushes), and gitops run --binding names an unknown
// binding (review G6.10).
func TestGitOps_WebhookLineAndUnknownBinding(t *testing.T) {
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: https://git.example/o/r.git\n" +
		"        webhook:\n          secret_key: s\n        verify:\n          public_keys: [KEY]\n        policy:\n          mode: plan-only\n"
	if err := os.WriteFile(plan, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execute(t, "gitops", "status", "-c", plan, "--server", "http://127.0.0.1:1")
	if code != exitOK || !strings.Contains(stdout, "Webhook: events: [push]") {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	code, _, stderr = execute(t, "gitops", "run", "-c", plan, "--binding", "nope")
	if code == exitOK || !strings.Contains(stderr, `binding "nope" is not in the plan`) {
		t.Fatalf("code %d stderr %s", code, stderr)
	}
}

// gitops run sends the generated values of a binding as apply made them,
// read from the state directory of the plan; one apply never made is an
// error that says to run apply first, never a literal "!generate:" (review
// G1).
func TestGitOpsRun_GeneratedValuesAreThoseOfApply(t *testing.T) {
	c, server := newCluster(t)
	dir := t.TempDir()
	plan := filepath.Join(dir, "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + stackRepo(t) + "\n          subpath: stacks/a\n" +
		"        values:\n          password: '!generate:db'\n          bus: '!nkey-public:bus'\n        policy:\n          mode: plan-only\n          poll_interval: 'off'\n"
	if err := os.WriteFile(plan, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	code, _, stderr := execute(t, "gitops", "run", "-c", plan, "--server", server)
	if code == exitOK || !strings.Contains(stderr, "run apply first") {
		t.Fatalf("before apply: code %d stderr %s", code, stderr)
	}

	store := &state.Store{Dir: filepath.Join(dir, config.StateDirName)}
	password, _, err := store.Generated("!generate:db", true)
	if err != nil {
		t.Fatal(err)
	}
	bus, _, err := store.Generated("!nkey-public:bus", true)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := execute(t, "gitops", "run", "-c", plan, "--server", server); code != exitOK {
		t.Fatalf("after apply: code %d stderr %s", code, stderr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var values map[string]string
	if err := json.Unmarshal(c.bodies[len(c.bodies)-1]["ValuesJSON"], &values); err != nil {
		t.Fatal(err)
	}
	if values["password"] != password || values["bus"] != bus {
		t.Fatalf("values %v, want the password and the NKey of apply", values)
	}
}

// A master key that was named but can't be used stops the generated values
// of the bindings too, not only the encrypted ones: apply made them with
// the key, and without it they would be read as if there were none.
func TestPlanResolverUnusableMasterKey(t *testing.T) {
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	plan, err := config.Parse([]byte("inventory:\n  masters:\n    - host: 10.0.0.1\n"), config.FormatYAML, dir)
	if err != nil {
		t.Fatal(err)
	}
	// The value apply made, here without a master key.
	stateDir := filepath.Join(plan.BaseDir(), config.StateDirName)
	if _, _, err := (&state.Store{Dir: stateDir}).Generated("!generate:db", true); err != nil {
		t.Fatal(err)
	}
	old := secretKey
	secretKey = "not-a-valid-key"
	t.Cleanup(func() { secretKey = old })

	resolve := planResolver(plan)
	if got, err := resolve("plain"); err != nil || got != "plain" {
		t.Fatalf("a plain value: %q, %v", got, err)
	}
	_, err = resolve("!generate:db")
	if err == nil || !strings.Contains(err.Error(), "master key") || !strings.Contains(err.Error(), "invalid format") {
		t.Fatalf("err = %v, want the error of the master key", err)
	}
}

// testMasterKey has the commands use a master key made for the test, never
// one of the environment.
func testMasterKey(t *testing.T) {
	t.Helper()
	encoded, _, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", encoded)
}

// linkCAPlan writes a plan of region eu with security.region_links and a
// binding, next to the ca_dir it names; it returns the plan file and
// ca_dir.
func linkCAPlan(t *testing.T) (planFile, caDir string) {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "eu")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := "metadata: {name: prod, region: eu}\nsecurity:\n  region_links: {ca: AUTO_GENERATE, ca_dir: ../link-ca}\n" +
		"inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + stackRepo(t) + "\n          subpath: stacks/a\n" +
		"        policy:\n          mode: plan-only\n          poll_interval: 'off'\n"
	planFile = filepath.Join(dir, "plan.yaml")
	if err := os.WriteFile(planFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return planFile, filepath.Join(base, "link-ca")
}

// writeLinkRoot writes a link root valid from start into caDir and returns
// its fingerprint.
func writeLinkRoot(t *testing.T, caDir string, start time.Time) string {
	t.Helper()
	certPEM, keyPEM, err := linkca.CreateRoot(start)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(caDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{config.LinkRootCertFile: certPEM, config.LinkRootKeyFile: keyPEM} {
		if err := os.WriteFile(filepath.Join(caDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fp, err := linkca.RootFingerprint(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

// linkCAStatusJSON is the answer of the link CA status of region eu.
func linkCAStatusJSON(installed bool, notAfter time.Time, fingerprint string) string {
	data, _ := json.Marshal(map[string]any{
		"TrustDomain": "eu.link", "Installed": installed, "NotAfter": notAfter, "RootFingerprint": fingerprint, "Pending": false,
	})
	return string(data)
}

// gitops run keeps the link CA of a plan with region_links before it runs
// the binding, and never creates the link root: with an empty ca_dir it
// stops, saying to run apply, and runs no binding. The binding is
// plan-only, so a due intermediate is only reported, with the key that is
// in the clear.
func TestGitOpsRun_KeepsTheLinkCA(t *testing.T) {
	testMasterKey(t)
	c := &cluster{}
	stacks := c.handler()
	var (
		mu       sync.Mutex
		status   = linkCAStatusJSON(false, time.Time{}, "")
		linkCall []string
	)
	paused := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if paused && r.URL.Path == "/v1/var/gitops/platform/status" {
			_, _ = w.Write([]byte(`{"Items":{"status":"{\"paused\":true}"}}`))
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/v1/mtls/link-ca") {
			stacks.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		linkCall = append(linkCall, r.Method+" "+r.URL.RequestURI())
		if r.Method != http.MethodGet {
			http.Error(w, "the test cluster has nothing to sign", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(status))
	}))
	t.Cleanup(srv.Close)
	plan, caDir := linkCAPlan(t)

	code, _, stderr := execute(t, "gitops", "run", "-c", plan, "--server", srv.URL)
	if code != exitError || !strings.Contains(stderr, "norca-deployer apply") {
		t.Fatalf("code %d stderr %s", code, stderr)
	}
	c.mu.Lock()
	if len(c.calls) != 0 {
		t.Errorf("the binding ran: %v", c.calls)
	}
	c.mu.Unlock()
	if _, err := os.Stat(filepath.Join(caDir, config.LinkRootCertFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("gitops run wrote a root: %v", err)
	}

	// The binding is plan-only: the region has no intermediate, and the
	// run says one is due but requests and installs nothing.
	fp := writeLinkRoot(t, caDir, time.Now())
	mu.Lock()
	linkCall = nil
	mu.Unlock()
	code, stdout, stderr := execute(t, "gitops", "run", "-c", plan, "--server", srv.URL)
	if code != exitOK || !strings.Contains(stdout, "an intermediate is due (the region had none); plan-only, nothing installed") ||
		!strings.Contains(stdout, "UNENCRYPTED") || !strings.Contains(stdout, "[OK] stack demo planned") {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	mu.Lock()
	if want := []string{"GET /v1/mtls/link-ca/status?region=eu"}; !slices.Equal(linkCall, want) {
		t.Fatalf("plan-only link CA calls %v", linkCall)
	}
	mu.Unlock()

	// The region has a valid intermediate of the root of ca_dir: nothing
	// to sign, and the binding runs.
	mu.Lock()
	status, linkCall = linkCAStatusJSON(true, time.Now().AddDate(1, 6, 0), fp), nil
	mu.Unlock()
	code, stdout, stderr = execute(t, "gitops", "run", "-c", plan, "--server", srv.URL)
	if code != exitOK || !strings.Contains(stdout, "[OK] Link CA of region eu (eu.link): the intermediate is valid until") ||
		!strings.Contains(stdout, "[OK] stack demo planned") {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	mu.Lock()
	if want := []string{"GET /v1/mtls/link-ca/status?region=eu"}; !slices.Equal(linkCall, want) {
		t.Fatalf("link CA calls %v", linkCall)
	}
	linkCall = nil
	mu.Unlock()

	// The link CA belongs to the plan: the step is done also when the binding
	// is paused and does not run.
	paused = true
	code, stdout, stderr = execute(t, "gitops", "run", "-c", plan, "--server", srv.URL, "--mode", "apply")
	if code != exitBlocked || !strings.Contains(stdout, "[OK] Link CA of region eu (eu.link): the intermediate is valid until") || !strings.Contains(stderr, "it is paused") {
		t.Fatalf("a paused binding: code %d stdout %s stderr %s", code, stdout, stderr)
	}
}

// The maintenance of gitops daemon is the link CA step of a plan with
// region_links; a pass reports a warning once, not on every pass. A root
// with less than a third of its lifetime left gets its next root, which the
// region trusts, on the first pass.
func TestLinkCAMaintenance(t *testing.T) {
	testMasterKey(t)
	planFile, caDir := linkCAPlan(t)
	plan, err := config.LoadFromFile(planFile)
	if err != nil {
		t.Fatal(err)
	}
	// A root with 100 days left: the intermediate ends with it.
	start := time.Now().AddDate(-10, 0, 0).Add(100 * 24 * time.Hour)
	fp := writeLinkRoot(t, caDir, start)
	var next string
	client := fakeBodyAPI(func(method, path string, body []byte) (int, string) {
		switch {
		case method == http.MethodGet && path == "/v1/mtls/link-ca/status?region=eu":
			data, _ := json.Marshal(map[string]any{
				"TrustDomain": "eu.link", "Installed": true, "NotAfter": start.AddDate(10, 0, 0), "RootFingerprint": fp,
				"NextRootFingerprint": next,
			})
			return http.StatusOK, string(data)
		case method == http.MethodPut && path == "/v1/mtls/link-ca/trust?region=eu":
			var in struct{ NextRootPEM string }
			if err := json.Unmarshal(body, &in); err != nil {
				return http.StatusBadRequest, err.Error()
			}
			if next, err = linkca.RootFingerprint([]byte(in.NextRootPEM)); err != nil {
				return http.StatusBadRequest, err.Error()
			}
			return http.StatusOK, "{}"
		}
		return http.StatusBadRequest, "unexpected " + method + " " + path
	})

	maintain, err := linkCAMaintenance(plan, client)
	if err != nil || maintain == nil {
		t.Fatalf("maintenance %v, %v", maintain != nil, err)
	}
	report, err := maintain(t.Context())
	if err != nil || !strings.Contains(report, "next link root prepared") || !strings.Contains(report, "trusts the next link root "+next) ||
		!strings.Contains(report, "[WARN] The link root rotation changed") || !strings.Contains(report, "UNENCRYPTED") {
		t.Fatalf("first pass: %q, %v", report, err)
	}
	if _, err := os.Stat(filepath.Join(caDir, config.LinkNextRootCertFile)); err != nil {
		t.Fatalf("no next root: %v", err)
	}
	if report, err = maintain(t.Context()); err != nil || report != "" {
		t.Fatalf("second pass: %q, %v", report, err)
	}

	plan.Security.RegionLinks = nil
	if maintain, err := linkCAMaintenance(plan, client); err != nil || maintain != nil {
		t.Fatalf("without region_links: %v, %v", maintain != nil, err)
	}
}

// linkCARegion is the link CA API of region eu for the daemon's maintenance
// test: it keeps the key of the pending request, checks an installed
// intermediate as the servers do, and reports it in the status.
type linkCARegion struct {
	fingerprint string
	key         *ecdsa.PrivateKey
	notBefore   time.Time
	notAfter    time.Time
	calls       []string
}

func (r *linkCARegion) API(_ context.Context, method, path string, body []byte) (int, string, error) {
	r.calls = append(r.calls, method+" "+path)
	switch {
	case method == http.MethodGet && path == "/v1/mtls/link-ca/status?region=eu":
		data, err := json.Marshal(map[string]any{
			"TrustDomain": "eu.link", "Installed": true, "NotBefore": r.notBefore, "NotAfter": r.notAfter,
			"RootFingerprint": r.fingerprint, "Pending": r.key != nil,
		})
		return http.StatusOK, string(data), err
	case method == http.MethodPut && path == "/v1/mtls/link-ca/request?region=eu":
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return 0, "", err
		}
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
		if err != nil {
			return 0, "", err
		}
		r.key = key
		data, err := json.Marshal(map[string]string{"CSR": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))})
		return http.StatusOK, string(data), err
	case method == http.MethodPut && path == "/v1/mtls/link-ca?region=eu":
		if refusal := r.install(body); refusal != "" {
			return http.StatusBadRequest, refusal, nil
		}
		return http.StatusOK, "{}", nil
	}
	return http.StatusBadRequest, "unexpected " + method + " " + path, nil
}

// install checks an install as the servers do and returns why it is
// refused, or "" when the intermediate is installed.
func (r *linkCARegion) install(body []byte) string {
	var in struct{ CertPEM, RootPEM string }
	if err := json.Unmarshal(body, &in); err != nil {
		return err.Error()
	}
	if r.key == nil {
		return "no pending request"
	}
	if err := linkca.CheckIntermediate([]byte(in.CertPEM), []byte(in.RootPEM), "eu", r.key.Public()); err != nil {
		return err.Error()
	}
	if fp, err := linkca.RootFingerprint([]byte(in.RootPEM)); err != nil || fp != r.fingerprint {
		return fmt.Sprintf("root %s, %v", fp, err)
	}
	block, _ := pem.Decode([]byte(in.CertPEM))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err.Error()
	}
	r.key, r.notBefore, r.notAfter = nil, cert.NotBefore, cert.NotAfter
	return ""
}

// A pass of the daemon's maintenance renews an intermediate past two thirds
// of its lifetime: it requests, signs with the root of ca_dir for the
// region of the plan and installs, and the next pass finds nothing to do.
// The root key is read without the step of apply that encrypts it: the
// daemon never writes ca_dir.
func TestLinkCAMaintenance_RenewsTheIntermediate(t *testing.T) {
	testMasterKey(t)
	planFile, caDir := linkCAPlan(t)
	plan, err := config.LoadFromFile(planFile)
	if err != nil {
		t.Fatal(err)
	}
	fp := writeLinkRoot(t, caDir, time.Now().AddDate(-1, 0, 0))
	before, err := os.ReadFile(filepath.Join(caDir, config.LinkRootKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	// Two years, of which 100 days are left: past two thirds.
	region := &linkCARegion{fingerprint: fp, notAfter: time.Now().Add(100 * 24 * time.Hour)}
	region.notBefore = region.notAfter.AddDate(-2, 0, 0)

	maintain, err := linkCAMaintenance(plan, region)
	if err != nil || maintain == nil {
		t.Fatalf("maintenance %v, %v", maintain != nil, err)
	}
	report, err := maintain(t.Context())
	if err != nil || !strings.Contains(report, "intermediate installed (") {
		t.Fatalf("first pass: %q, %v (calls %v)", report, err, region.calls)
	}
	want := []string{
		"GET /v1/mtls/link-ca/status?region=eu",
		"PUT /v1/mtls/link-ca/request?region=eu",
		"PUT /v1/mtls/link-ca?region=eu",
	}
	if !slices.Equal(region.calls, want) {
		t.Fatalf("calls %v, want %v", region.calls, want)
	}
	if left := time.Until(region.notAfter); left < 700*24*time.Hour {
		t.Fatalf("the new intermediate ends on %s", region.notAfter)
	}

	region.calls = nil
	if report, err = maintain(t.Context()); err != nil || strings.Contains(report, "installed") {
		t.Fatalf("second pass: %q, %v", report, err)
	}
	if want := []string{"GET /v1/mtls/link-ca/status?region=eu"}; !slices.Equal(region.calls, want) {
		t.Fatalf("second pass calls %v", region.calls)
	}
	after, err := os.ReadFile(filepath.Join(caDir, config.LinkRootKeyFile))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the daemon changed the root key file: %v", err)
	}
}

// fakeBodyAPI is an APIClient that answers with a function of the body
// too.
type fakeBodyAPI func(method, path string, body []byte) (int, string)

func (f fakeBodyAPI) API(_ context.Context, method, path string, body []byte) (int, string, error) {
	code, out := f(method, path, body)
	return code, out, nil
}
