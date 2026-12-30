// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// readOnlyPlan has everything that an apply makes and keeps next to the plan.
const readOnlyPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
  gossip_encryption_key: AUTO_GENERATE
  pki:
    spiffe: {enabled: true, trust_domain: prod.example}
libvirt:
  migration: {enabled: true}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - {host: 10.0.0.4, hostname: vm-01, cluster_address: 10.1.0.4}
`

// dirTree is what a directory holds: the size, mode, time and digest of each
// entry.
func dirTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	res := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Not d.Info: Windows has the time of a directory there late.
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		entry := fmt.Sprint(fi.Size(), " ", fi.Mode(), " ", fi.ModTime().UnixNano())
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entry += fmt.Sprintf(" %x", sha256.Sum256(data))
		}
		res[path] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func sameTree(t *testing.T, before, after map[string]string) {
	t.Helper()
	for p, e := range after {
		if before[p] != e {
			t.Errorf("%s: %q, was %q", p, e, before[p])
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			t.Errorf("%s is gone", p)
		}
	}
}

// readCluster are the hosts of a plan, as an apply and a run that only reads
// find them.
type readCluster struct {
	plan  *config.DeploymentPlan
	hosts map[string]*previewHost
	// wrap, when set, changes the connection of a limited run to a host.
	wrap func(host string, conn connector.Connector) connector.Connector
}

// connection is the one of a limited run to a host. A host that is nil does not answer.
func (c *readCluster) connection(host string) (connector.Connector, error) {
	switch h := c.hosts[host]; {
	case h == nil:
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("no route to host")}
	case c.wrap != nil:
		return c.wrap(host, h), nil
	default:
		return h, nil
	}
}

func newReadCluster(t *testing.T, text string) *readCluster {
	t.Helper()
	return readClusterOf(t, loadPlan(t, text))
}

func readClusterOf(t *testing.T, plan *config.DeploymentPlan) *readCluster {
	t.Helper()
	c := &readCluster{plan: plan, hosts: map[string]*previewHost{}}
	equivArtifacts(t, c.plan)
	// An archive, from which each run takes the binary out.
	archive := filepath.Join(t.TempDir(), "norca.tar.gz")
	writeTarGz(t, archive, "fake norca binary\n", "norca", "norca.exe")
	c.plan.Release.LocalBinaryPath = archive
	c.plan.Upgrade.HealthTimeout = 1
	for _, n := range slices.Concat(c.plan.Inventory.Masters, c.plan.Inventory.Clients) {
		h := newPreviewHost(c.plan, n.Arch, debianProbe)
		h.fresh, h.answer, h.windows = true, healthyAgent, n.Platform == "windows"
		if c.plan.Libvirt != nil {
			// The packages of libvirt are there.
			h.files["/etc/libvirt/libvirtd.conf"], h.files["/etc/libvirt/qemu.conf"] = nil, nil
		}
		c.hosts[n.Host] = h
	}
	return c
}

func writeTarGz(t *testing.T, path, content string, names ...string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close(), os.WriteFile(path, buf.Bytes(), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// healthyAgent answers for an agent that is up, in a cluster of one server.
func healthyAgent(cmd string) (string, error, bool) {
	switch {
	case strings.Contains(cmd, "/v1/agent/health"):
		return "< HTTP/1.1 200 OK\n{\"server\":{\"ok\":true},\"client\":{\"ok\":true}}", nil, true
	case strings.Contains(cmd, "/v1/status/leader"):
		return "< HTTP/1.1 200 OK\n\"10.0.0.1:4647\"", nil, true
	case strings.Contains(cmd, "/v1/status/peers"):
		return "< HTTP/1.1 200 OK\n[\"10.0.0.1:4647\"]", nil, true
	case strings.Contains(cmd, "'operator' 'api'"):
		return "< HTTP/1.1 200 OK\n{}", nil, true
	}
	return "", nil, false
}

func (c *readCluster) runner() *Runner {
	r := NewRunner(c.plan, nil)
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) { return c.hosts[n.Host], nil }
	return r
}

// apply sets the hosts up; they are no new ones after it.
func (c *readCluster) apply(t *testing.T) {
	t.Helper()
	c.applyKeep(t)
	for _, h := range c.hosts {
		h.fresh, h.events, h.cmds, h.writes = false, nil, nil, 0
	}
}

// applyKeep is apply that leaves what the hosts recorded. It returns what the
// apply printed.
func (c *readCluster) applyKeep(t *testing.T) string {
	t.Helper()
	var err error
	out := captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	return out
}

// previewNodes is Preview without the part of the cluster.
func (r *Runner) previewNodes(ctx context.Context) ([]NodePlan, error) {
	defer r.closeReadOnly()
	masters, clients, err := r.readNodes(ctx)
	if r.reading == nil {
		return nil, err
	}
	res := r.nodePlans(takingPart(slices.Concat(masters, clients)))
	if err == nil && r.reading.ctx.Err() != nil {
		err = fmt.Errorf("interrupted: %w", r.reading.ctx.Err())
	}
	return res, r.redactor().err(err)
}

// preview is previewNodes, which must leave the hosts and the directory of the
// plan alone and print nothing.
func (c *readCluster) preview(t *testing.T) []NodePlan {
	t.Helper()
	res, err := c.previewWith(t, c.runner())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (c *readCluster) previewWith(t *testing.T, r *Runner) (res []NodePlan, err error) {
	t.Helper()
	before := dirTree(t, c.plan.BaseDir())
	files := map[string]map[string][]byte{}
	for host, h := range c.hosts {
		files[host] = maps.Clone(h.files)
	}
	if out := captureStdout(t, func() { res, err = r.previewNodes(t.Context()) }); out != "" {
		t.Errorf("printed %q", out)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	for host, h := range c.hosts {
		if h.writes > 0 || !maps.EqualFunc(files[host], h.files, slices.Equal[[]byte]) {
			t.Errorf("%s was written", host)
		}
	}
	return res, err
}

// read is a run that only reads. It returns its runner, closed.
func (c *readCluster) read(t *testing.T) *Runner {
	t.Helper()
	r := c.runner()
	var masters, clients []*target
	var err error
	out := captureStdout(t, func() { masters, clients, err = r.readNodes(t.Context()) })
	dir := ""
	if r.reading != nil {
		dir = r.reading.dir
	}
	r.closeReadOnly()
	if err != nil || out != "" {
		t.Fatalf("read: %v, printed %q", err, out)
	}
	for _, tg := range slices.Concat(masters, clients) {
		if tg.err != nil {
			t.Fatalf("%s: %v", tg.node.Host, tg.err)
		}
	}
	for host, h := range c.hosts {
		if h.writes > 0 {
			t.Errorf("%s was written: %q", host, h.events)
		}
	}
	if _, err := os.Stat(dir); dir == "" || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary directory %q is left (%v)", dir, err)
	}
	return r
}

// A run that only reads leaves the directory of the plan alone, before the first
// apply and after it, and makes no key.
func TestReadOnly_PlanDirectoryUnchanged(t *testing.T) {
	c := newReadCluster(t, readOnlyPlan)
	before := dirTree(t, c.plan.BaseDir())
	r := c.read(t)
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	if r.ca != nil || r.libvirtCA != nil || r.gossipKey != firstApply {
		t.Errorf("a value of the first apply was made: CA %t, libvirt CA %t, gossip key %t", r.ca != nil, r.libvirtCA != nil, r.gossipKey != firstApply)
	}
	want := []Pending{{"the CA of the cluster"}, {"the libvirt CA of region eu"}, {"the gossip key"}}
	if n := r.Notes(); !slices.Equal(n.Pending, want) || len(n.Refusals) != 0 {
		t.Errorf("notes %+v, want pending %v", n, want)
	}

	c.apply(t)
	before = dirTree(t, c.plan.BaseDir())
	r = c.read(t)
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	if n := r.Notes(); len(n.Pending) != 0 || len(n.Refusals) != 0 {
		t.Errorf("notes after an apply: %+v", n)
	}
	if r.ca.PrivateKey != nil || r.libvirtCA.PrivateKey != nil {
		t.Error("the key of a CA was read")
	}
}

// downloads makes the release of the plan one that is downloaded, and returns the
// number of requests so far.
func (c *readCluster) downloads(t *testing.T) *atomic.Int32 {
	t.Helper()
	data, err := os.ReadFile(c.plan.Release.LocalBinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if strings.HasSuffix(r.URL.Path, "_SHA256SUMS") {
			for _, version := range []string{"0.2.0", "0.3.0"} {
				fmt.Fprintf(w, "%s  norca_%s_linux_amd64.tar.gz\n", equivDigest(data), version)
			}
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	c.plan.Release = config.ReleaseConfig{Version: "v0.2.0", Source: config.ReleaseCustomURL, DownloadBaseURL: srv.URL}
	return &asked
}

// The release that a run downloads is in the cache of the plan for the next run
// and for the apply. Nothing else is new in the directory of the plan.
func TestReadOnly_DownloadCache(t *testing.T) {
	c := newReadCluster(t, readOnlyPlan)
	asked := c.downloads(t)
	base := c.plan.BaseDir()
	before := dirTree(t, base)
	c.read(t)
	var files []string
	for p, e := range dirTree(t, base) {
		rel, err := filepath.Rel(base, p)
		if err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(p); err != nil {
			t.Fatal(err)
		} else if before[p] != e && !fi.IsDir() {
			files = append(files, filepath.ToSlash(rel))
		}
	}
	slices.Sort(files)
	const cache = ".norca-deployer/cache/norca/0.2.0/norca_0.2.0_"
	if want := []string{cache + "SHA256SUMS", cache + "linux_amd64.tar.gz"}; !slices.Equal(files, want) {
		t.Errorf("new or changed in the directory of the plan: %q, want %q", files, want)
	}
	before = dirTree(t, base)
	c.read(t)
	sameTree(t, before, dirTree(t, base))
	c.apply(t)
	if n := asked.Load(); n != 2 {
		t.Errorf("%d requests, want one for the checksums and one for the archive", n)
	}
}

// A directory that the user cannot write is enough to read, also for a release
// that is to be downloaded.
func TestReadOnly_DirectoryWithoutWritePermission(t *testing.T) {
	c := newReadCluster(t, readOnlyPlan)
	for _, name := range []string{"never applied", "applied", "a download"} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "applied":
				c.apply(t)
			case "a download":
				c.downloads(t)
			}
			denyWrites(t, c.plan.BaseDir())
			c.read(t)
		})
	}
}

// denyWrites takes the right to write below dir from the user until the end of
// the test.
func denyWrites(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		icacls := func(args ...string) {
			if out, err := exec.Command("icacls", append([]string{dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("icacls %q: %v\n%s", args, err, out)
			}
		}
		icacls("/deny", "*S-1-1-0:(OI)(CI)(WD,AD,WEA,WA)")
		t.Cleanup(func() { icacls("/remove:d", "*S-1-1-0") })
	} else {
		modes := map[string]fs.FileMode{}
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				var fi fs.FileInfo
				if fi, err = d.Info(); err == nil {
					modes[p] = fi.Mode()
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			for _, p := range slices.Sorted(maps.Keys(modes)) {
				_ = os.Chmod(p, modes[p])
			}
		})
		for p := range modes {
			if err := os.Chmod(p, 0o500); err != nil {
				t.Fatal(err)
			}
		}
	}
	if os.WriteFile(filepath.Join(dir, "probe"), nil, 0o600) == nil {
		t.Skip("this user can write everywhere")
	}
}

// The key of the CA is of no use to a run that only reads: one that it cannot
// decrypt does not stop it.
func TestReadOnly_CAKeyNotRead(t *testing.T) {
	c := newReadCluster(t, readOnlyPlan)
	c.apply(t)
	_, caKey, _ := caPaths(c.plan)
	if _, err := state.New(c.plan, testVault(t)).WriteSecret(caKey, "x"); err != nil {
		t.Fatal(err)
	}
	if n := c.read(t).Notes(); len(n.Refusals) != 0 {
		t.Errorf("notes %+v", n)
	}
}

// What stops an apply before its first change is told, all of it, and the nodes
// are read all the same.
func TestReadOnly_Refusals(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, c *readCluster)
		want []string
		not  string
	}{
		{"the local state is lost", func(t *testing.T, c *readCluster) {
			for _, d := range []string{"certs", ".norca-deployer"} {
				if err := os.RemoveAll(filepath.Join(c.plan.BaseDir(), d)); err != nil {
					t.Fatal(err)
				}
			}
		}, []string{"set up with another CA", "a gossip key that the deployer does not have", "trust another libvirt CA"}, "made a new"},
		{"the CA keys are gone and a certificate is due", func(t *testing.T, c *readCluster) {
			_, caKey, _ := caPaths(c.plan)
			_, vmKey, _ := libvirtCAPaths(c.plan)
			if err := errors.Join(os.Remove(caKey), os.Remove(vmKey)); err != nil {
				t.Fatal(err)
			}
			delete(c.hosts["10.0.0.4"].files, "/etc/norca.d/tls/client.pem")
		}, []string{"failed to load the libvirt CA", "client.pem does not exist"}, ""},
		{"the key is gone and nothing is due", func(t *testing.T, c *readCluster) {
			_, caKey, _ := caPaths(c.plan)
			if err := os.Remove(caKey); err != nil {
				t.Fatal(err)
			}
		}, nil, ""},
		{"a node is missing from the plan", func(t *testing.T, c *readCluster) {
			s := state.New(c.plan, nil)
			inst, err := s.LoadInstalled("eu")
			if err != nil {
				t.Fatal(err)
			}
			gone := c.plan.Inventory.Clients[0]
			gone.Host, gone.Hostname = "10.0.0.7", "gone"
			inst.Record(&gone, config.RoleClient, "v0.2.0", nil)
			if err := s.SaveInstalled(inst); err != nil {
				t.Fatal(err)
			}
		}, []string{"gone"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newReadCluster(t, readOnlyPlan)
			c.apply(t)
			tt.set(t, c)
			r := c.read(t)
			got := r.Notes().Refusals
			if len(got) != len(tt.want) {
				t.Fatalf("refusals %q, want %d", got, len(tt.want))
			}
			for i, w := range tt.want {
				if !strings.Contains(got[i].Reason, w) || tt.not != "" && strings.Contains(got[i].Reason, tt.not) {
					t.Errorf("refusal %q, want %q and not %q", got[i].Reason, w, tt.not)
				}
			}
			for _, w := range r.Notes().Warnings {
				if strings.Contains(w, "UNENCRYPTED") {
					t.Errorf("a warning about a file that this run does not write: %q", w)
				}
			}
		})
	}
}

// A run that only reads sees the key of a new machine, which it does not record
// next to the plan, and reads what is recorded there.
func TestReadOnly_NewHostKey(t *testing.T) {
	node := startNode(t, "n", "pw")
	plan := loadPlan(t, fmt.Sprintf(`
metadata: {name: prod, region: eu}
inventory:
  masters:
    - host: 127.0.0.1
      hostname: s1
      connection: {mode: ssh, ssh_port: %d, ssh_user: u, ssh_password: pw}
`, node.Port))
	before := dirTree(t, plan.BaseDir())
	open := func(t *testing.T) (*Runner, error) {
		t.Helper()
		r := NewRunner(plan, nil)
		if err := r.openReadOnly(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer r.closeReadOnly()
		conn, err := r.openConn(&plan.Inventory.Masters[0])
		if err == nil && !isPreview(conn) {
			t.Error("the connection is no preview")
		}
		return r, err
	}
	r, err := open(t)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.Notes(); len(n.NewHostKeys) != 1 || !strings.HasPrefix(n.NewHostKeys[0].Fingerprint, "SHA256:") {
		t.Errorf("new host keys %+v, want one", n.NewHostKeys)
	}
	sameTree(t, before, dirTree(t, plan.BaseDir()))

	known := filepath.Join(plan.BaseDir(), ".norca-deployer", "known_hosts")
	if err := os.MkdirAll(filepath.Dir(known), 0o700); err != nil {
		t.Fatal(err)
	}
	line := sshtest.KnownHostsLine(fmt.Sprintf("[127.0.0.1]:%d", node.Port), sshtest.NewKey(t).PublicKey())
	if err := os.WriteFile(known, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	before = dirTree(t, plan.BaseDir())
	if r, err = open(t); err == nil || !strings.Contains(err.Error(), "changed") || len(r.Notes().NewHostKeys) != 0 {
		t.Errorf("another key than the recorded one: %v, %+v", err, r.Notes())
	}
	sameTree(t, before, dirTree(t, plan.BaseDir()))
}

// A run that only reads takes no answer without an end, and so does an apply from a node that
// it leaves out. An apply is as it was for its own nodes.
func TestReadOnly_AnswerTooLarge(t *testing.T) {
	old := maxAnswer
	maxAnswer = 1000
	t.Cleanup(func() { maxAnswer = old })
	node := sshtest.Start(t, sshtest.Options{Password: "pw", Exec: func(string, []byte) (string, string, uint32) { return strings.Repeat("x", 1001), "", 0 }})
	for name, connection := range map[string]string{"ssh": fmt.Sprintf("{mode: ssh, ssh_port: %d, ssh_user: root, ssh_password: pw, host_key_checking: \"off\"}", node.Port), "local": "{mode: local}"} {
		plan := loadPlan(t, `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
inventory:
  masters:
    - {host: 127.0.0.1, hostname: s1, connection: `+connection+`}
  clients:
    - {host: 10.0.0.9, hostname: c1}
`)
		large := filepath.Join(t.TempDir(), "large")
		if err := os.WriteFile(large, make([]byte, 1001), 0o600); err != nil {
			t.Fatal(err)
		}
		ask := func(conn connector.Connector) error {
			if name == "local" {
				_, err := conn.ReadFile(large)
				return err
			}
			_, err := connector.Query(conn, "true")
			return err
		}
		r := NewRunner(plan, nil)
		conn, err := r.openConn(&plan.Inventory.Masters[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := ask(conn); err != nil {
			t.Errorf("%s, an apply: %v", name, err)
		}
		_ = conn.Close()
		for selects, tooLarge := range map[string]bool{"s1": false, "c1": true} {
			r.Selection = selected(t, plan, selects)
			if conn, err = r.openConn(&plan.Inventory.Masters[0]); err != nil {
				t.Fatal(err)
			}
			if err := ask(conn); errors.Is(err, connector.ErrTooLarge) != tooLarge || !tooLarge && err != nil {
				t.Errorf("%s, an apply for %s: %v", name, selects, err)
			}
			_ = conn.Close()
		}
		r.closeLeftOut()
		r.Selection = nil
		if err := r.openReadOnly(t.Context()); err != nil {
			t.Fatal(err)
		}
		if conn, err = r.openConn(&plan.Inventory.Masters[0]); err != nil {
			t.Fatal(err)
		}
		if err := ask(conn); !errors.Is(err, connector.ErrTooLarge) {
			t.Errorf("%s, a run that only reads: %v", name, err)
		}
		r.closeReadOnly()
	}
}

// A connection that comes after the end of the run records its key nowhere, and
// does not make the temporary directory again.
func TestReadOnly_LateHostKey(t *testing.T) {
	r := NewRunner(loadPlan(t, twoClientsPlan), nil)
	if err := r.openReadOnly(t.Context()); err != nil {
		t.Fatal(err)
	}
	check, err := r.hostKeys("tofu", "", false).Callback()
	if err != nil {
		t.Fatal(err)
	}
	r.closeReadOnly()
	if err := check("10.0.0.1:22", &net.TCPAddr{}, sshtest.NewKey(t).PublicKey()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a key after the end of the run: %v", err)
	}
	if _, err := os.Stat(r.reading.dir); !errors.Is(err, os.ErrNotExist) || len(r.Notes().NewHostKeys) != 0 {
		t.Errorf("the temporary directory is there again (%v), notes %+v", err, r.Notes())
	}
}

// The user hears of a temporary directory that is left.
func TestReadOnly_DirectoryLeft(t *testing.T) {
	r := NewRunner(loadPlan(t, twoClientsPlan), nil)
	if err := r.openReadOnly(t.Context()); err != nil {
		t.Fatal(err)
	}
	dir := r.reading.dir
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r.reading.dir = dir + string(filepath.Separator) + "." // which RemoveAll refuses
	r.closeReadOnly()
	if w := r.Notes().Warnings; len(w) != 1 || !strings.HasPrefix(w[0], "the temporary directory "+dir) {
		t.Errorf("warnings %q", w)
	}
}

func isPreview(c connector.Connector) bool {
	_, ok := c.(*connector.PreviewConn)
	return ok
}
