// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/storage/filesystem"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
	"github.com/bacanoo-io/norca/rigger/credstore"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/source"
)

// gitServer serves the git repository in dir (its .git) to fetches over
// http, or https with secure, until the test ends; with user set it
// answers only requests with that user and password. It counts the
// requests that transfer objects (git-upload-pack): a fetch of a mirror
// that is current makes none.
type gitServer struct {
	srv    *httptest.Server
	url    string
	packs  atomic.Int32
	denied atomic.Int32
}

func serveGit(t *testing.T, dir string, secure bool, user, password string) *gitServer {
	t.Helper()

	ep, err := transport.NewEndpoint("http://test.invalid/repo")
	if err != nil {
		t.Fatal(err)
	}

	g := &gitServer{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); user != "" && (!ok || u != user || p != password) {
			g.denied.Add(1)
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}

		storage := filesystem.NewStorage(osfs.New(filepath.Join(dir, ".git")), cache.NewObjectLRUDefault())
		s, err := server.NewServer(server.MapLoader{ep.String(): storage}).NewUploadPackSession(ep, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer s.Close()

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs"):
			refs, err := s.AdvertisedReferencesContext(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			refs.Prefix = [][]byte{[]byte("# service=git-upload-pack"), pktline.Flush}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_ = refs.Encode(w)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
			g.packs.Add(1)
			req := packp.NewUploadPackRequest()
			if err := req.Decode(r.Body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			resp, err := s.UploadPack(r.Context(), req)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			defer resp.Close()
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_ = resp.Encode(w)
		default:
			http.NotFound(w, r)
		}
	})

	if secure {
		g.srv = httptest.NewTLSServer(h)
	} else {
		g.srv = httptest.NewServer(h)
	}
	t.Cleanup(g.srv.Close)
	g.url = g.srv.URL + "/acme/registry"

	return g
}

// caPEM is the certificate of the server in PEM, as a binding's ca_cert
// holds it.
func (g *gitServer) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: g.srv.Certificate().Raw}))
}

// registryStack writes the registry acme with the module api 1.0.0, served
// as srv says, and the stack site that uses it, without a lock file. It
// returns the server and the directory of the stack.
func registryStack(t *testing.T, secure bool, user, password string) (*gitServer, string) {
	t.Helper()

	registry := t.TempDir()
	writeTree(t, registry, map[string]string{
		"modules/api/metadata.hcl":  "module {\n  name    = \"api\"\n  version = \"1.0.0\"\n}\n",
		"modules/api/variables.hcl": "variable \"replicas\" {\n  default = 1\n}\n",
	})
	commitAll(t, registry, "api/v1.0.0")

	g := serveGit(t, registry, secure, user, password)

	stack := t.TempDir()
	writeTree(t, stack, siteStack(g.url))

	return g, stack
}

// lockWith writes the lock file of the stack in dir, synced by p.
func lockWith(t *testing.T, p *Packer, dir string) {
	t.Helper()

	lock, err := p.SyncLock(t.Context(), os.DirFS(dir), ".")
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, dir, map[string]string{"rigger.lock.hcl": string(lock)})
}

// stackFiles are the files of the stack in dir, by their slash separated
// paths.
func stackFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()

	files := map[string][]byte{}
	err := fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(os.DirFS(dir), p)
		files[p] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// countingFetcher counts what the engine asks its fetcher.
type countingFetcher struct {
	source.Fetcher
	asked atomic.Int32
}

func (c *countingFetcher) Versions(ctx context.Context, req source.Request) ([]source.Available, error) {
	c.asked.Add(1)
	return c.Fetcher.Versions(ctx, req)
}

func (c *countingFetcher) Fetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	c.asked.Add(1)
	return c.Fetcher.Fetch(ctx, req)
}

// The packer of a run packs the same stack once: a second pack asks the
// fetcher nothing and gives the same archive.
func TestPacker_PacksAStackOnce(t *testing.T) {
	registry, _ := signedRegistry(t)
	dir := t.TempDir()
	writeTree(t, dir, siteStack(registry))
	syncLock(t, dir)

	counter := &countingFetcher{Fetcher: fetch.New(t.TempDir())}
	p := &Packer{sources: Sources{AllowLocal: true}, fetcher: counter}

	first, _, err := p.Pack(t.Context(), stackFiles(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	asked := counter.asked.Load()
	if asked == 0 {
		t.Fatal("the first pack fetched nothing: the test counts nothing")
	}

	second, warnings, err := p.Pack(t.Context(), stackFiles(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if got := counter.asked.Load(); got != asked || !bytes.Equal(first, second) || warnings != nil {
		t.Fatalf("the second pack asked the fetcher %d times more, same archive %t, warnings %q", got-asked, bytes.Equal(first, second), warnings)
	}
}

// A run that plans, applies and destroys a stack packs it once: each
// request carries the package of the first pack.
func TestRunner_OneRunPacksEachStackOnce(t *testing.T) {
	registry, _ := signedRegistry(t)
	dir := t.TempDir()
	writeTree(t, dir, siteStack(registry))
	syncLock(t, dir)
	files := stackFiles(t, dir)

	counter := &countingFetcher{Fetcher: fetch.New(t.TempDir())}
	p := &Packer{sources: Sources{AllowLocal: true}, fetcher: counter}
	f := &fakeNorca{}
	r := &Runner{Client: f}
	run := func() *StackRun { return &StackRun{Namespace: "production", Files: files, Packer: p} }

	if _, _, err := r.Plan(t.Context(), run()); err != nil {
		t.Fatal(err)
	}
	asked := counter.asked.Load()
	if _, err := r.Sync(t.Context(), run()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Destroy(t.Context(), run()); err != nil {
		t.Fatal(err)
	}
	if got := counter.asked.Load(); got != asked {
		t.Fatalf("the apply and the destroy asked the fetcher %d times more", got-asked)
	}

	reqs := f.asked()
	if len(reqs) < 3 {
		t.Fatalf("requests %v", f.called())
	}
	for _, req := range reqs[1:] {
		if req.Files != nil && !bytes.Equal(req.Files, reqs[0].Files) {
			t.Fatalf("%s sent another package", req.Path)
		}
	}
}

// The sources stay in the cache between runs: a later run asks the
// repository whether it changed and transfers nothing.
func TestPacker_CacheKeepsTheSourcesBetweenRuns(t *testing.T) {
	g, dir := registryStack(t, false, "", "")
	sources := Sources{Cache: t.TempDir()}

	lockWith(t, NewPacker(sources), dir)
	transferred := g.packs.Load()
	if transferred == 0 {
		t.Fatal("the sync transferred nothing: the test counts nothing")
	}

	if _, _, err := NewPacker(sources).Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatal(err)
	}
	if got := g.packs.Load(); got != transferred {
		t.Fatalf("the next run transferred the repository %d times more", got-transferred)
	}

	// A packer of another cache fetches it again.
	if _, _, err := NewPacker(Sources{Cache: t.TempDir()}).Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatal(err)
	}
	if g.packs.Load() == transferred {
		t.Fatal("a run with an empty cache transferred nothing")
	}
}

// The CA of a binding verifies the sources on its host; without it they
// are refused.
func TestPacker_BindingCA(t *testing.T) {
	g, dir := registryStack(t, true, "", "")
	opts := &FetchOptions{URL: g.srv.URL + "/acme/stacks", TLS: &TLSConfig{CACertPEM: g.caPEM()}}
	r := &Runner{}

	if _, err := (&Packer{}).SyncLock(t.Context(), os.DirFS(dir), "."); err == nil ||
		!strings.Contains(err.Error(), "certificate") {
		t.Fatalf("without the CA of the binding: %v, want a certificate error", err)
	}

	lockWith(t, r.packerFor(opts), dir)
	if _, _, err := r.packerFor(opts).Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatal(err)
	}

	insecure := &FetchOptions{URL: opts.URL, TLS: &TLSConfig{InsecureSkipVerify: true}}
	if _, _, err := r.packerFor(insecure).Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatalf("insecure_skip_verify: %v", err)
	}

	// The CA and insecure_skip_verify are for the binding's origin only:
	// neither another host nor another port of the same host.
	u, err := url.Parse(g.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"https://git.example.com/acme/stacks", "https://" + u.Hostname() + ":1/acme/stacks"} {
		for _, tlsc := range []*TLSConfig{opts.TLS, insecure.TLS} {
			o := &FetchOptions{URL: other, TLS: tlsc}
			if _, _, err := r.packerFor(o).Pack(t.Context(), stackFiles(t, dir)); err == nil {
				t.Errorf("the TLS of %s (%+v) verified %s", other, tlsc, g.srv.URL)
			}
		}
	}
}

// The CLI takes the credentials of RIGGER_GIT_* for the host of
// RIGGER_GIT_HOST, as the rigger program does.
func TestPacker_EnvironmentCredentials(t *testing.T) {
	g, dir := registryStack(t, false, "deployer", "s3cr3t")
	host := strings.TrimPrefix(g.srv.URL, "http://")
	credentials := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv(credstore.FileEnv, credentials)

	if _, err := NewPacker(Sources{}).SyncLock(t.Context(), os.DirFS(dir), "."); err == nil {
		t.Fatal("the sources were read without credentials")
	}

	t.Setenv("RIGGER_GIT_HOST", "http://"+host)
	t.Setenv("RIGGER_GIT_USERNAME", "deployer")
	t.Setenv("RIGGER_GIT_PASSWORD", "s3cr3t")

	if _, err := NewPacker(Sources{}).SyncLock(t.Context(), os.DirFS(dir), "."); err == nil {
		t.Fatal("sources without Environment took the credentials of the environment")
	}

	denied := g.denied.Load()
	lockWith(t, NewPacker(Sources{Environment: true, Login: true}), dir)
	if _, _, err := NewPacker(Sources{Environment: true, Login: true}).Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatal(err)
	}
	if got := g.denied.Load(); got != denied {
		t.Errorf("%d requests went without the credentials", got-denied)
	}

	// Without the environment, those rigger login keeps.
	t.Setenv("RIGGER_GIT_PASSWORD", "")
	if err := credstore.New(credentials, os.Getenv).Login(g.srv.URL, "deployer", "s3cr3t"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewPacker(Sources{Environment: true, Login: true}).Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatalf("with the credentials of rigger login: %v", err)
	}
	if got := g.denied.Load(); got != denied {
		t.Errorf("%d requests went without the credentials", got-denied)
	}
}

// A pack takes the credentials of the environment before those rigger login
// keeps for the same host (the ruling for the deployer: the environment
// first, then rigger login): with both set, the server sees the user of
// the environment only.
func TestPacker_EnvironmentBeforeLogin(t *testing.T) {
	g, dir := registryStack(t, false, "deployer", "s3cr3t")
	credentials := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv(credstore.FileEnv, credentials)

	if err := credstore.New(credentials, os.Getenv).Login(g.srv.URL, "login-user", "login-password"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIGGER_GIT_HOST", g.srv.URL)
	t.Setenv("RIGGER_GIT_USERNAME", "deployer")
	t.Setenv("RIGGER_GIT_PASSWORD", "s3cr3t")

	sources := Sources{Environment: true, Login: true}
	lockWith(t, NewPacker(sources), dir)
	if _, _, err := NewPacker(sources).Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatalf("with the credentials of the environment and of rigger login: %v", err)
	}
	if denied := g.denied.Load(); denied != 0 {
		t.Errorf("%d requests went with the credentials of rigger login", denied)
	}
}

// The credentials of the environment come first, then those rigger login
// keeps, by host, for git and OCI alike.
func TestRiggerCredentials_Order(t *testing.T) {
	credentials := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv(credstore.FileEnv, credentials)
	store := credstore.New(credentials, os.Getenv)
	for host, user := range map[string]string{"git.example.com": "login", "other.example.com": "other-login", "registry.example.com": "oci-login"} {
		if err := store.Login(host, user, user+"-password"); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("RIGGER_GIT_HOST", "git.example.com")
	t.Setenv("RIGGER_GIT_USERNAME", "env")
	t.Setenv("RIGGER_GIT_PASSWORD", "env-password")
	t.Setenv("RIGGER_OCI_HOST", "registry.example.com")
	t.Setenv("RIGGER_OCI_USERNAME", "oci-env")
	t.Setenv("RIGGER_OCI_PASSWORD", "oci-env-password")

	for repository, want := range map[string]string{
		"https://git.example.com/o/r":   "env",
		"https://other.example.com/o/r": "other-login",
		"https://github.com/o/r":        "",
	} {
		c, err := RiggerCredentials(t.Context(), repository)
		if err != nil {
			t.Fatalf("%s: %v", repository, err)
		}
		if got := ""; c != nil {
			got = c.Username
			if got != want {
				t.Errorf("%s: user %q, want %q", repository, got, want)
			}
		} else if want != "" {
			t.Errorf("%s: no credentials, want those of %s", repository, want)
		}
	}

	if user, _, ok, err := (Sources{Environment: true, Login: true}).lookup(credstore.OCI, "registry.example.com"); err != nil || !ok || user != "oci-env" {
		t.Errorf("OCI: %q %t %v, want those of the environment", user, ok, err)
	}

	// Without the environment, rigger login's.
	t.Setenv("RIGGER_GIT_PASSWORD", "")
	t.Setenv("RIGGER_OCI_PASSWORD", "")
	if c, err := RiggerCredentials(t.Context(), "https://git.example.com/o/r"); err != nil || c == nil || c.Username != "login" {
		t.Errorf("git without the environment: %+v %v, want rigger login's", c, err)
	}
	if user, _, ok, err := (Sources{Environment: true, Login: true}).lookup(credstore.OCI, "registry.example.com"); err != nil || !ok || user != "oci-login" {
		t.Errorf("OCI without the environment: %q %t %v, want rigger login's", user, ok, err)
	}
}

// The credentials of the environment go to the host RIGGER_GIT_HOST names,
// over https (http on this machine only), and the password needs the host.
func TestRiggerCredentials_Environment(t *testing.T) {
	t.Setenv(credstore.FileEnv, filepath.Join(t.TempDir(), "credentials.json"))
	t.Setenv("RIGGER_GIT_USERNAME", "u")
	t.Setenv("RIGGER_GIT_PASSWORD", "p")
	t.Setenv("RIGGER_GIT_HOST", "")

	if _, err := RiggerCredentials(t.Context(), "https://git.example.com/o/r"); err == nil || !strings.Contains(err.Error(), "RIGGER_GIT_HOST") {
		t.Fatalf("a password without a host: %v", err)
	}

	t.Setenv("RIGGER_GIT_HOST", "git.example.com")
	for repository, want := range map[string]bool{
		"https://git.example.com/o/r.git":     true,
		"git.example.com/o/r":                 true,
		"https://git.example.com:443/o/r.git": true,
		"https://git.example.com:8443/o/r":    false,
		"https://github.com/o/r":              false,
	} {
		c, err := RiggerCredentials(t.Context(), repository)
		if err != nil {
			t.Fatalf("%s: %v", repository, err)
		}
		if got := c != nil; got != want || (c != nil && (c.Username != "u" || c.Password != "p")) {
			t.Errorf("%s: credentials %+v, want %t", repository, c, want)
		}
	}

	if _, err := RiggerCredentials(t.Context(), "http://git.example.com/o/r"); err == nil || !strings.Contains(err.Error(), "https only") {
		t.Errorf("http to another machine: %v", err)
	}

	if c, err := RiggerCredentials(t.Context(), "git@git.example.com:o/r.git"); err != nil || c == nil || !c.SSHAgent {
		t.Errorf("ssh: %+v %v, want the ssh agent", c, err)
	}
}

// hopDialer is the hop of a git path in a test: it reaches the host name
// only it knows, which no resolver does, at the address of a test server,
// and counts its dials.
type hopDialer struct {
	name, addr string
	dials      atomic.Int32
}

func (d *hopDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d.dials.Add(1)
	if addr != d.name {
		return nil, fmt.Errorf("the hop reaches %s only, not %s", d.name, addr)
	}
	return (&net.Dialer{}).DialContext(ctx, network, d.addr)
}

// The sources on the binding's git host go over the git path of the
// startup configuration, as the fetch of the binding does: the host is
// reachable through the hop only.
func TestPacker_GitPath(t *testing.T) {
	g, _ := registryStack(t, false, "", "")
	u, err := url.Parse(g.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	hop := &hopDialer{name: "git.hop.invalid:" + u.Port(), addr: u.Host}
	path := &netpath.Path{Dialer: hop, Profile: &netpath.Profile{Name: "bastion", Type: netpath.TypeSSH}}
	opts := &FetchOptions{URL: "http://" + hop.name + "/acme/stacks", Path: path}
	r := &Runner{}

	dir := t.TempDir()
	writeTree(t, dir, siteStack("http://"+hop.name+"/acme/registry"))

	if _, err := (&Packer{}).SyncLock(t.Context(), os.DirFS(dir), "."); err == nil {
		t.Fatal("the host of the hop was reached without the git path")
	}

	lockWith(t, r.packerFor(opts), dir)
	p := r.packerFor(opts)
	defer p.Close()
	if _, _, err := p.Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatal(err)
	}
	if hop.dials.Load() == 0 || g.packs.Load() == 0 {
		t.Fatalf("dials over the hop %d, transfers %d", hop.dials.Load(), g.packs.Load())
	}

	// The path is that of the host, whatever the scheme and the port;
	// another host goes as net/http sends it.
	route := routeFor(opts)
	for address, want := range map[string]*http.Transport{
		"http://" + hop.name + "/o/r":        route.onHost,
		"https://git.hop.invalid:8443/o/r":   route.onHost,
		"https://GIT.HOP.INVALID/o/r":        route.onHost,
		"https://github.com/o/r":             nil,
		"https://git.hop.invalid.example/o/": nil,
	} {
		target, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		if got := route.transportFor(target); got != want {
			t.Errorf("%s: transport %p, want %p", address, got, want)
		}
	}
}

// A source over ssh on the binding's git host cannot take the hop of the
// git path: it is refused with the hop named, not dialled directly.
func TestPacker_GitPathRefusesSSHSources(t *testing.T) {
	hop := &hopDialer{name: "git.hop.invalid:22", addr: "127.0.0.1:1"}
	path := &netpath.Path{Dialer: hop, Profile: &netpath.Profile{Name: "bastion", Type: netpath.TypeSSH}}
	opts := &FetchOptions{URL: "https://git.hop.invalid/acme/stacks", Path: path}

	dir := t.TempDir()
	writeTree(t, dir, siteStack("git@git.hop.invalid:acme/registry.git"))

	_, err := (&Runner{}).packerFor(opts).SyncLock(t.Context(), os.DirFS(dir), ".")
	if err == nil || !strings.Contains(err.Error(), "ssh proxy bastion") || !strings.Contains(err.Error(), "https URL") {
		t.Fatalf("an ssh source on the host of the hop: %v, want the refusal that names the hop", err)
	}
	if hop.dials.Load() != 0 {
		t.Errorf("the refused source was dialled %d times", hop.dials.Load())
	}

	// An ssh source on another host, and any over a direct path, are not
	// the hop's.
	route := routeFor(opts)
	if err := route.refuseSSH("git@github.com:acme/registry.git"); err != nil {
		t.Errorf("another host: %v", err)
	}
	direct := routeFor(&FetchOptions{URL: opts.URL, Path: netpath.Direct()})
	if err := direct.refuseSSH("git@git.hop.invalid:acme/registry.git"); err != nil {
		t.Errorf("a direct path: %v", err)
	}
}
