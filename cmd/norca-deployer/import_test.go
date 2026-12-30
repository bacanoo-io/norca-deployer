// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// importHead is a cluster with all that import has to bring back.
const importHead = `
metadata: {name: prod, region: eu}
security: {tls_enabled: true, gossip_encryption_key: AUTO_GENERATE}
tuning: {apply_sysctl: false}
`

// lostCluster is a cluster that an apply set up, and whose plan and state are gone. Its nodes
// answer the questions of import, and are reached through a bastion on port 22.
type lostCluster struct {
	*fakeCluster

	bastion  *sshtest.Server
	reached  map[string]string // where an address of the cluster is, for the bastion
	key      string            // the file of the login
	out      string
	releases string // the answer of the servers
	gone     string // a server that they name and that is not there
	// config is the file of the agents, and service more lines about their service.
	config, service string
}

func newLostCluster(t *testing.T, head string, servers, clients int, extra map[string]string) *lostCluster {
	t.Helper()
	c := &lostCluster{fakeCluster: newFakeServers(t, head, servers, clients, extra), releases: "[]", config: nodeHCL}
	c.apply()
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))

	private := sshtest.NewPrivateKey(t)
	public := sshtest.PublicKeyOf(t, private)
	dir := t.TempDir()
	c.key, c.out = filepath.Join(dir, "key"), filepath.Join(dir, "prod")
	if err := os.WriteFile(c.key, []byte(private), 0o600); err != nil {
		t.Fatal(err)
	}
	at := map[string]string{}
	c.reached = at
	for i, name := range c.names() {
		h := c.nodes[name]
		h.AddKey(public)
		at[h.Host+":22"] = h.Addr()
		h.put("/var/lib/norca/server/node-id", fmt.Sprintf("id-of-%s\n", name))
		h.put("/var/lib/norca/client/client-id", fmt.Sprintf("id-of-%s\n", name))
		server := i < servers
		h.set(func(cmd string) (string, uint32, bool) { return c.answer(name, server, cmd) })
	}
	c.bastion = sshtest.Start(t, sshtest.Options{Key: public, Forward: func(addr string) (string, error) {
		if at[addr] == "" {
			return "", errors.New("no such machine")
		}
		return at[addr], nil
	}})

	// The release comes from the archive of the apply, and nothing from the network.
	archive, err := os.ReadFile(filepath.Join(c.dir, "norca.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = releaseServer(archive)
	return c
}

// names are the servers and then the clients.
func (c *lostCluster) names() []string {
	var res []string
	for name := range c.nodes {
		res = append(res, name)
	}
	slices.SortFunc(res, func(a, b string) int { return strings.Compare(b[:1]+a[1:], a[:1]+b[1:]) })
	return res
}

// releaseServer has one archive for each platform.
type releaseServer []byte

func (s releaseServer) RoundTrip(req *http.Request) (*http.Response, error) {
	body := []byte(s)
	if strings.HasSuffix(req.URL.Path, "SHA256SUMS") {
		sum := sha256.Sum256(s)
		body = []byte(hex.EncodeToString(sum[:]) + "  norca_0.3.0_linux_amd64.tar.gz\n")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: req, Header: http.Header{}}, nil
}

// answer is what a machine says to a question of import.
func (c *lostCluster) answer(name string, server bool, cmd string) (string, uint32, bool) {
	h := c.nodes[name]
	quoted := func(after string) string {
		_, rest, _ := strings.Cut(cmd, after)
		p, _, _ := strings.Cut(rest, "'")
		return p
	}
	switch {
	case strings.HasPrefix(cmd, `echo "host $(uname -n)"`):
		return "host " + name + "\nprocess 77\nprogram /usr/local/bin/norca\ndir /\nuser root\nfiles 65536\n" + c.service + "cgroup 0::/system.slice/norca.service\n" +
			"arg /usr/local/bin/norca\narg agent\narg -config=" + c.config + "\nunit " + unitOf + "\nnorca-end\n", 0, true
	case strings.HasPrefix(cmd, "if [ -e '") && strings.Contains(cmd, "; then cat -- "):
		return h.content(quoted("if [ -e '")), 0, true
	case strings.HasPrefix(cmd, "norca_path='"):
		if h.content(quoted("norca_path='")) != "" {
			return "file\nnorca-end\n", 0, true
		}
		return "norca-end\n", 0, true
	case strings.HasPrefix(cmd, "norca_dir() {"):
		return h.dirs(cmd), 0, true
	case cmd == "cat /proc/self/mountinfo":
		return "22 1 8:1 / / rw - ext4 /dev/sda1 rw\n", 0, true
	case strings.HasPrefix(cmd, "norca_cni='"):
		return "", 0, true
	case strings.HasPrefix(cmd, "umask 077; mktemp -d "):
		return "/tmp/norca-deployer.AbCdEf\n", 0, true
	case strings.Contains(cmd, "'operator' 'api' '-X' 'GET' '"):
		u, err := url.Parse(quoted("'operator' 'api' '-X' 'GET' '"))
		if err != nil || !server {
			return "", 1, true
		}
		return c.api(u), 0, true
	}
	return "", 0, false
}

// dirs says what is in the directories that import asks for. The node has no links.
func (h *fakeNode) dirs(cmd string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var b strings.Builder
	for _, m := range regexp.MustCompile(`(?m)^norca_dir (names|place) '(.*)'$`).FindAllStringSubmatch(cmd, -1) {
		b.WriteString("directory\nreal " + m[2] + "\n")
		kinds := map[string]string{}
		for f, file := range h.files {
			if rest, ok := strings.CutPrefix(f, m[2]+"/"); ok && m[1] == "names" {
				name, _, more := strings.Cut(rest, "/")
				kinds[name] = map[bool]string{true: "dir", false: "file"}[more || file.mode.IsDir()]
			}
		}
		for name, kind := range kinds {
			b.WriteString(kind + " " + name + "\n")
		}
		b.WriteString("listed\n")
	}
	return b.String() + "norca-end\n"
}

func (c *lostCluster) api(u *url.URL) string {
	var list []map[string]any
	switch u.Path {
	case "/v1/regions":
		return `["eu"]`
	case "/v1/agent/members":
		for _, name := range c.names() {
			if name[0] == 's' {
				list = append(list, map[string]any{"Name": name + ".eu", "Addr": c.nodes[name].Host, "Status": "alive",
					"Tags": map[string]string{"region": "eu", "dc": "dc1", "norca_vsn": "0.3.0", "id": "id-of-" + name}})
			}
		}
		if c.gone != "" {
			list = append(list, map[string]any{"Name": c.gone + ".eu", "Addr": "192.0.2.9", "Status": "failed",
				"Tags": map[string]string{"region": "eu", "dc": "dc1", "norca_vsn": "0.3.0", "id": "id-of-" + c.gone}})
		}
		data, _ := json.Marshal(map[string]any{"Members": list})
		return string(data)
	case "/v1/nodes":
		if u.Query().Get("filter") == "" {
			for _, name := range c.names() {
				if name[0] == 'c' {
					list = append(list, map[string]any{"ID": "id-of-" + name, "Name": name, "Address": c.nodes[name].Host, "Status": "ready", "Datacenter": "dc1",
						"NodePool": "default", "Drivers": map[string]any{"docker": map[string]any{}}, "Attributes": map[string]string{"norca.version": "0.3.0", "os.name": "debian"}})
				}
			}
		}
		data, _ := json.Marshal(list)
		return string(data)
	case "/v1/releases":
		return c.releases
	case "/v1/mtls/link-ca/status":
		return "{}"
	}
	return "[]"
}

// run runs import with the login of the cluster and more arguments.
func (c *lostCluster) run(args ...string) (code int, stdout, stderr string) {
	c.t.Helper()
	return execute(c.t, append([]string{"import", "--server", c.nodes["s1"].Host, "--out", c.out,
		"--bastion", c.bastion.Addr(), "--ssh-key", c.key}, args...)...)
}

// noWrites forgets what was written to the nodes until now, and written says what was since then.
func (c *lostCluster) noWrites() (written func() []string) {
	for _, h := range c.nodes {
		h.mu.Lock()
		h.writes = nil
		h.mu.Unlock()
	}
	return func() []string {
		var res []string
		for name, h := range c.nodes {
			h.mu.Lock()
			for _, w := range h.writes {
				if f := h.files[w]; f == nil || !f.mode.IsDir() {
					res = append(res, name+" "+w)
				}
			}
			h.mu.Unlock()
		}
		return res
	}
}

// nothingWritten checks that an import that failed left nothing beside its directory.
func (c *lostCluster) nothingWritten() {
	c.t.Helper()
	entries, err := os.ReadDir(filepath.Dir(c.out))
	if err != nil {
		c.t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "key" {
			c.t.Errorf("%s is there", e.Name())
		}
	}
}

func (c *lostCluster) caFile(name string) string { return filepath.Join(c.dir, "certs", name) }

func (c *lostCluster) report() string {
	c.t.Helper()
	data, err := os.ReadFile(filepath.Join(c.out, "IMPORT.md"))
	if err != nil {
		c.t.Fatal(err)
	}
	return string(data)
}

// A cluster whose plan and state are lost comes back: the comparison at the end finds nothing
// to change, and so do a plan and an apply of the new directory.
func TestImport_LostState(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 2, map[string]string{"c1": "      client_settings: {gc_disk_usage_threshold: 80, meta: {rack: r1}}\n"})
	c.releases = `[{"Namespace": "apps", "Name": "shop"}]`
	gossip, err := os.ReadFile(filepath.Join(c.dir, ".norca-deployer", "gossip.key"))
	if err != nil {
		t.Fatal(err)
	}
	written := c.noWrites()
	code, stdout, stderr := c.run("--ca-cert", c.caFile("norca-ca.pem"), "--ca-key", c.caFile("norca-ca-key.pem"))
	if code != exitOK || stderr != "" || !strings.HasPrefix(stdout, "Read the region eu: 3 nodes.\nPlan: nothing to change.\nWritten to "+c.out) {
		t.Fatalf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	if w := written(); len(w) > 0 {
		t.Errorf("import wrote %q", w)
	}
	if text := c.report(); !strings.Contains(text, "\nPlan: nothing to change.\n") || !strings.HasPrefix(text, "# Import of the region eu\n") || !strings.Contains(text, "`shop`") {
		t.Errorf("%s", text)
	}
	err = filepath.WalkDir(c.out, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if bytes.Contains(data, bytes.TrimSpace(gossip)) || bytes.Contains(data, []byte("PRIVATE KEY")) {
			t.Errorf("%s has a secret in the clear", p)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}

	// The host keys are known, and the nodes are installed ones.
	known, err := os.ReadFile(filepath.Join(c.out, ".norca-deployer", "known_hosts"))
	if err != nil || strings.Count(string(known), "\n") != 4 {
		t.Errorf("the host keys are %q, %v", known, err)
	}
	file := filepath.Join(c.out, "cluster.hcl")
	code, stdout, stderr = execute(t, "plan", "-c", file, "--detailed-exitcode")
	if code != exitOK || !strings.Contains(stdout, "client installed v0.3.0") || strings.Contains(stdout, "host key") {
		t.Errorf("plan: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	if code, stdout, stderr = execute(t, "apply", "-c", file); code != exitOK {
		t.Errorf("apply: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	for _, w := range written() {
		if strings.Contains(w, "/etc/") || strings.Contains(w, "/usr/") {
			t.Errorf("the apply wrote %s", w)
		}
	}
}

// A cluster that was made by hand has its files in directories of the system. An apply after the
// import moves them to directories of their own, and those of the system stay as they are.
func TestImport_DirectoriesOfTheSystem(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 1, nil)
	c.config = "/etc/norca.hcl"
	shared := []string{"/etc", "/etc/ssl/certs", "/var/log"}
	for name, h := range c.nodes {
		h.put(c.config, "log_file = \"/var/log/norca.log\"\n"+strings.ReplaceAll(h.content(nodeHCL), "/etc/norca.d/tls/", "/etc/ssl/certs/"))
		role := map[byte]string{'s': "server", 'c': "client"}[name[0]]
		for _, f := range []string{"ca.pem", role + ".pem", role + "-key.pem"} {
			h.put("/etc/ssl/certs/"+f, h.content("/etc/norca.d/tls/"+f))
		}
		h.mu.Lock()
		for _, d := range shared {
			h.files[d] = &fakeFile{nil, os.ModeDir | 0o755}
		}
		h.mu.Unlock()
	}
	if code, stdout, stderr := c.run("--ca-key", c.caFile("norca-ca-key.pem")); code != exitOK || stderr != "" {
		t.Fatalf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	for _, line := range []string{"- `config_dir`: `/etc` becomes `/etc/norca.d` on s1, c1, because /etc is a directory of the system\n", "- `tls_dir`: `/etc/ssl/certs` becomes `/etc/norca.d/tls` on s1, c1, because /etc/ssl/certs is a directory of the system\n",
		"- `log_dir`: `/var/log` becomes `/var/log/norca` on s1, c1, because /var/log is a directory of the system\n"} {
		if key, _, _ := strings.Cut(line, ":"); !strings.Contains(c.report(), line) || strings.Count(c.report(), key) != 1 {
			t.Errorf("the report does not have %q:\n%s", line, c.report())
		}
	}
	if code, stdout, stderr := execute(t, "apply", "-c", filepath.Join(c.out, "cluster.hcl")); code != exitOK {
		t.Errorf("apply: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	for name, h := range c.nodes {
		if !strings.Contains(h.content(nodeHCL), `"/var/log/norca/norca.log"`) {
			t.Errorf("%s: %s", name, h.content(nodeHCL))
		}
		h.mu.Lock()
		for _, d := range shared {
			if m := h.files[d].mode.Perm(); m != 0o755 {
				t.Errorf("%s: %s has the mode %o", name, d, m)
			}
		}
		h.mu.Unlock()
	}
}

// The machines can have SSH on another port. The bastion has a port of its own, and the plan knows
// both.
func TestImport_Port(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 1, nil)
	for _, h := range c.nodes {
		delete(c.reached, h.Host+":22")
		c.reached[h.Host+":2222"] = h.Addr()
	}
	code, stdout, stderr := c.run("--ssh-port", "2222", "--ca-key", c.caFile("norca-ca-key.pem"))
	if code != exitOK || stderr != "" || !strings.Contains(stdout, "\nPlan: nothing to change.\n") {
		t.Fatalf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	defaults, err := os.ReadFile(filepath.Join(c.out, "inventory", "eu", "defaults.hcl"))
	if err != nil || strings.Count(string(defaults), "ssh_port") != 2 || !regexp.MustCompile(`(?s)node \{.*ssh_port += 2222\n`).Match(defaults) {
		t.Errorf("%v\n%s", err, defaults)
	}
	file := filepath.Join(c.out, "cluster.hcl")
	for _, command := range []string{"plan", "apply"} {
		if code, stdout, stderr := execute(t, command, "-c", file); code != exitOK {
			t.Errorf("%s: exit code %d, stderr %q\n%s", command, code, stderr, stdout)
		}
	}
}

// The names of the certificates come back too. The comparison alone does not miss them, and the
// next certificate would be without them.
func TestImport_CertificateNames(t *testing.T) {
	head := strings.Replace(importHead, "security: {", "security: {pki: {server_additional_dns_sans: [api.example.com], server_additional_ip_sans: [192.0.2.7], spiffe: {enabled: true}}, ", 1)
	c := newLostCluster(t, head, 1, 1, nil)
	if code, stdout, stderr := c.run(); code != exitOK || !strings.Contains(stdout, "Plan: nothing to change.") {
		t.Fatalf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	plan, err := config.LoadFromFile(filepath.Join(c.out, "cluster.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	if p := plan.Security.PKI; p == nil || !slices.Equal(p.ServerAdditionalDNSSANs, []string{"api.example.com"}) || !slices.Equal(p.ServerAdditionalIPSANs, []string{"192.0.2.7"}) ||
		p.SPIFFE == nil || p.SPIFFE.TrustDomain != "prod.norca" {
		t.Errorf("%+v", p)
	}
}

// An operator who does not read the report has to see that nobody compared the nodes.
func TestImport_NotCompared(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 1, nil)
	c1 := c.nodes["c1"] // no plan can have such a key
	c1.put(nodeHCL, strings.Replace(c1.content(nodeHCL), "\nclient {\n", "\nclient {\n  meta {\n    \"my rack\" = \"r1\"\n  }\n", 1))
	code, stdout, stderr := c.run("--ca-key", c.caFile("norca-ca-key.pem"))
	if code != exitOK || !strings.Contains(stderr, "[WARN] the nodes were not compared with the plan, or not all of them: ") || strings.Contains(stdout, "Plan:") {
		t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	if !strings.Contains(c.report(), "the nodes were not compared with it") {
		t.Errorf("%s", c.report())
	}
}

// Without the key of the CA the nodes can be compared and changed, and no node can be added.
func TestImport_NoKeyOfTheCA(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 1, nil)
	code, stdout, stderr := c.run()
	if code != exitOK || !strings.Contains(stderr, "[WARN] the key of the CA is missing (it was not given)") || !strings.Contains(stdout, "Plan: nothing to change.") {
		t.Fatalf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	if !strings.HasPrefix(c.report(), "No node can be added to this cluster") {
		t.Errorf("%s", c.report())
	}
	file, clients := filepath.Join(c.out, "cluster.hcl"), filepath.Join(c.out, "inventory", "eu", "clients.hcl")
	data, err := os.ReadFile(clients)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(data), "client_settings {", "client_settings {\n    node_class = \"big\"", 1)
	if changed == string(data) {
		changed = strings.Replace(string(data), `hostname = "c1"`, "hostname = \"c1\"\n  client_settings {\n    node_class = \"big\"\n  }", 1)
	}
	if err := os.WriteFile(clients, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := execute(t, "apply", "-c", file); code != exitOK || !strings.Contains(c.nodes["c1"].content(nodeHCL), `"big"`) {
		t.Errorf("apply: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	more := startFakeNode(t, 7)
	added := fmt.Sprintf("%s\nclients {\n  host = %q\n  hostname = \"c7\"\n  connection {\n    bastion = \"\"\n    ssh_agent = false\n    ssh_password = \"x\"\n    ssh_port = %d\n  }\n}\n", changed, more.Host, more.Port)
	if err := os.WriteFile(clients, []byte(added), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := execute(t, "apply", "-c", file); code != exitError || !strings.Contains(stderr, "--lost-key") {
		t.Errorf("apply with a new node: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
}

// What is wrong on this computer is said before the first connection.
func TestImport_RefusedFirst(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 0, nil)
	before := c.nodes["s1"].Accepted.Load() + c.bastion.Accepted.Load()
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	if code, _, stderr := c.run(); code != exitError || !strings.Contains(stderr, "secret create-key") {
		t.Errorf("no master key: exit code %d, stderr %q", code, stderr)
	}
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	missing := filepath.Join(t.TempDir(), "missing")
	for want, args := range map[string][]string{
		"is not empty": {"--out", c.dir}, "--ca-key: ": {"--ca-key", missing}, "--ca-cert: ": {"--ca-cert", missing}, "--token-file: ": {"--token-file", missing},
	} {
		if code, _, stderr := c.run(args...); code != exitError || !strings.Contains(stderr, want) {
			t.Errorf("%q: exit code %d, stderr %q", args, code, stderr)
		}
	}
	for want, args := range map[string][]string{
		"--server is missing": {"--out", "x"}, "--out is missing": {"--server", "x"}, "Give the address alone, and the port with --ssh-port": {"--server", "x:2222", "--out", "x"},
		"[::1" + `" is no address`: {"--server", "[::1", "--out", "x"}, "[db1]" + `" is no address`: {"--node", "c1=[db1]", "--server", "x", "--out", "x"},
		`"[::1]:22" has a port`:   {"--server", "[::1]:22", "--out", "x"},
		"--ssh-port 0 is no port": {"--server", "x", "--out", "x", "--ssh-port", "0"}, "--ssh-port 65536 is no port": {"--server", "x", "--out", "x", "--ssh-port", "65536"},
		"of the bastion is a part of --bastion": {"--server", "x", "--out", "x", "--ssh-port", "-1"}, "is no address": {"--server", "u@x", "--out", "x"},
		"names no user": {"--server", "x", "--out", "x", "--ssh-user", ""}, "--ssh-key names no file": {"--server", "x", "--out", "x", "--ssh-key", ""},
		"is not <name>=<address>": {"--server", "x", "--out", "x", "--node", "c1"}, "two addresses": {"--server", "x", "--out", "x", "--node", "c1=a", "--node", "c1=b"},
		"is no port": {"--server", "x", "--out", "x", "--bastion", "b:0"}, "[<user>@]<host>": {"--server", "x", "--out", "x", "--bastion", "@b"},
		"reads no plan": {"--server", "x", "--out", "x", "-c", "plan.yaml"},
	} {
		if code, _, stderr := execute(t, append([]string{"import"}, args...)...); code != exitUsage || !strings.Contains(stderr, want) {
			t.Errorf("%q: exit code %d, stderr %q", args, code, stderr)
		}
	}
	if n := c.nodes["s1"].Accepted.Load() + c.bastion.Accepted.Load() - before; n > 0 {
		t.Errorf("%d connections", n)
	}
	c.nothingWritten()
}

// From step 10 on, only the directory of a restore knows that it is not over.
func TestImport_RestoreOfThisDirectory(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 0, nil)
	t.Chdir(t.TempDir())
	here := state.At(config.StateDirName, nil)
	for region, want := range map[string]int{"us": exitOK, "eu": exitError} {
		if err := os.Mkdir(config.StateDirName, 0o700); err != nil {
			t.Fatal(err)
		}
		r := &state.Restore{ID: "r-7", Region: region, StartedAt: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), Backup: "b-1", First: "s1", Begun: 11, Done: 10}
		if err := here.SaveRestore(r); err != nil {
			t.Fatal(err)
		}
		code, _, stderr := c.run()
		if code != want {
			t.Errorf("%s: exit code %d, stderr %q", region, code, stderr)
		}
		if text := "the restore of the region eu from the backup b-1, which began on 2026-12-28 10:00 UTC, is not over: step 11 of 12"; strings.Contains(stderr, text) != (want == exitError) {
			t.Errorf("%s: stderr %q", region, stderr)
		}
		if want == exitError {
			c.nothingWritten()
		}
		if err := errors.Join(os.RemoveAll(config.StateDirName), os.RemoveAll(c.out)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestImport_NodeThatIsNotReached(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 2, nil)
	c.nodes["c2"].Stop()
	code, stdout, stderr := c.run("--ca-key", c.caFile("norca-ca-key.pem"))
	if code != exitOK || !strings.Contains(stderr, "[WARN] the client c2 was not read, and is not in the plan\n") || !strings.Contains(stdout, "Plan: nothing to change.") {
		t.Errorf("a client: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	if !strings.Contains(c.report(), "1 node was not read, and so not in the plan: c2.") {
		t.Errorf("%s", c.report())
	}
	c.out = filepath.Join(filepath.Dir(c.out), "again")
	c.gone = "s2"
	if code, _, stderr := c.run(); code != exitError || !strings.Contains(stderr, "the server s2 was not read") {
		t.Errorf("a server: exit code %d, stderr %q", code, stderr)
	}
	if _, err := os.Stat(c.out); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory: %v", err)
	}
}

func TestImport_Interrupt(t *testing.T) {
	for when, question := range map[string]string{"reading": "norca_cni='", "comparing": "# check: norca service enabled"} {
		t.Run(when, func(t *testing.T) {
			c := newLostCluster(t, importHead, 1, 1, nil)
			sig := fakeInterrupts(t, func(...os.Signal) {}, func() {})
			hang := make(chan struct{})
			t.Cleanup(func() { close(hang) })
			once := make(chan struct{}, 1)
			c.nodes["c1"].set(func(cmd string) (string, uint32, bool) {
				if strings.HasPrefix(cmd, question) {
					select {
					case once <- struct{}{}:
						sig <- syscall.SIGINT
					default:
					}
					<-hang
				}
				return c.answer("c1", false, cmd)
			})
			code, _, stderr := c.run()
			if code != exitInterrupted || !strings.Contains(stderr, "nothing was written") {
				t.Errorf("exit code %d, stderr %q", code, stderr)
			}
			c.nothingWritten()
		})
	}
}

// The login of the command line is that of the plan.
func TestImportFlags_Login(t *testing.T) {
	abs, err := filepath.Abs("ops")
	if err != nil {
		t.Fatal(err)
	}
	name := "bastion"
	for _, tt := range []struct {
		args []string
		want config.ConnectionConfig
		by   []config.BastionConfig
	}{
		{nil, config.ConnectionConfig{SSHUser: "root", SSHAgent: true}, nil},
		{[]string{"--ssh-user", "ops", "--ssh-key", "ops"}, config.ConnectionConfig{SSHUser: "ops", Become: true, SSHKeyPath: abs}, nil},
		{[]string{"--ssh-port", "2222", "--bastion", "gate"}, config.ConnectionConfig{SSHUser: "root", SSHAgent: true, SSHPort: 2222, Bastion: &name},
			[]config.BastionConfig{{Name: name, Host: "gate", SSHUser: "root", SSHAgent: true}}},
		{[]string{"--ssh-port", "22"}, config.ConnectionConfig{SSHUser: "root", SSHAgent: true}, nil},
		{[]string{"--ssh-key", "~/.ssh/ops", "--bastion", "jump@gate:2222"}, config.ConnectionConfig{SSHUser: "root", SSHKeyPath: "~/.ssh/ops", Bastion: &name},
			[]config.BastionConfig{{Name: name, Host: "gate", SSHPort: 2222, SSHUser: "jump", SSHKeyPath: "~/.ssh/ops"}}},
		{[]string{"--bastion", "fd00::1"}, config.ConnectionConfig{SSHUser: "root", SSHAgent: true, Bastion: &name},
			[]config.BastionConfig{{Name: name, Host: "fd00::1", SSHUser: "root", SSHAgent: true}}},
	} {
		cmd, f := newImportCmd(), importFlags{}
		if err := cmd.ParseFlags(tt.args); err != nil {
			t.Fatal(err)
		}
		if f.sshPort, err = cmd.Flags().GetInt("ssh-port"); err != nil {
			t.Fatal(err)
		}
		f.sshUser, f.sshKey, f.bastion = cmd.Flag("ssh-user").Value.String(), cmd.Flag("ssh-key").Value.String(), cmd.Flag("bastion").Value.String()
		if err := f.login(cmd); err != nil {
			t.Errorf("%q: %v", tt.args, err)
		}
		tt.want.Mode = "ssh"
		if !reflect.DeepEqual(f.connection, tt.want) || !reflect.DeepEqual(f.bastions, tt.by) {
			t.Errorf("%q: %+v, %+v", tt.args, f.connection, f.bastions)
		}
	}
}

// The list of an import counts as that of an apply: when all servers are stopped, an apply does
// not make a new cluster of them.
func TestImport_StoppedCluster(t *testing.T) {
	c := newLostCluster(t, importHead, 1, 1, nil)
	if code, stdout, stderr := c.run("--ca-key", c.caFile("norca-ca-key.pem")); code != exitOK {
		t.Fatalf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	c.nodes["s1"].halt()
	written := c.noWrites()
	file := filepath.Join(c.out, "cluster.hcl")
	if code, _, stderr := execute(t, "apply", "-c", file); code != exitError || !strings.Contains(stderr, "--start-stopped-cluster") {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
	if w := written(); len(w) > 0 {
		t.Errorf("the apply wrote %q", w)
	}
	if code, stdout, stderr := execute(t, "apply", "-c", file, "--start-stopped-cluster"); code != exitOK {
		t.Errorf("with the flag: exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
}

// An address of IPv6 can be in brackets, as in a URL. A connection puts its own around it.
func TestImportFlags_AddressInBrackets(t *testing.T) {
	for in, want := range map[string]string{"[::1]": "::1", "::1": "::1", "[fe80::1%eth0]": "fe80::1%eth0", "10.0.0.1": "10.0.0.1", "db1": "db1"} {
		if got, err := checkAddress("--server", in); err != nil || got != want {
			t.Errorf("%s: %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"[::1", "1::1]", "[db1]", "[10.0.0.1]", "[]", "["} {
		if got, err := checkAddress("--server", in); err == nil {
			t.Errorf("%s: %q", in, got)
		}
	}

	f := importFlags{sshUser: "root", sshPort: 22, out: "x", servers: []string{"[::1]", "[::2]"}, nodes: []string{"c1=[::3]", "no address"}}
	if err := f.check(newImportCmd()); err == nil || !slices.Equal(f.servers, []string{"::1", "::2"}) || f.addresses["c1"] != "::3" {
		t.Errorf("%q, %q, %v", f.servers, f.addresses, err)
	}
}
