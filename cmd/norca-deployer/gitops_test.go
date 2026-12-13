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
	if strings.Join(names, " ") != ".rigger-stack.json stack.hcl" {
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
		b, err := f.resolveBinding(&cobra.Command{})
		if err != nil {
			t.Fatal(err)
		}
		if got := b.EffectiveProvider(); got != want || b.EffectiveRepo().URL != url {
			t.Errorf("%s: provider %s, want %s", url, got, want)
		}
	}
	f := &runFlags{url: "https://github.com/o/r.git", provider: "forgejo"}
	if b, err := f.resolveBinding(&cobra.Command{}); err != nil || b.EffectiveProvider() != "forgejo" {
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

// The status of a federation binding shows what it holds, what its plan
// takes over, and a package it only planned because it is older than the
// applied one.
func TestWriteStatusRows_HeldAndTakeover(t *testing.T) {
	var out strings.Builder
	writeStatusRows(&out, &gitops.BindingStatus{
		Phase:         gitops.PhaseInSync,
		PlannedObject: "1.9-sha256:aaaa",
		Held:          []string{"namespace/team: namespace"},
		TakesOver:     "norca-system/ns: an apply takes over resources no release owns: namespace/team",
		Older:         "the package of the pointer 2.3 (e2.v3-aaaaaaaaaaaa) was published as 1.3, which is not above 1.9",
		Waits:         3, WaitSince: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC),
		RequestEnded: "prune_guarded_request \"p1\" was asked for e1.v2-aaaaaaaaaaaa: ask again",
	})

	for _, want := range []string{
		"Held:     namespace/team: namespace (norca-deployer gitops sync --object norca-system/federation --prune-guarded makes the change)",
		"Takeover: norca-system/ns: an apply takes over resources no release owns: namespace/team",
		"Planned:  1.9-sha256:aaaa",
		"Older:    the package of the pointer 2.3 (e2.v3-aaaaaaaaaaaa) was published as 1.3, which is not above 1.9",
		"Waiting:  3 runs waited for the package since 2026-12-13T10:00:00Z",
		"Request:  prune_guarded_request \"p1\" was asked for e1.v2-aaaaaaaaaaaa: ask again",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("no %q in\n%s", want, out.String())
		}
	}
}
