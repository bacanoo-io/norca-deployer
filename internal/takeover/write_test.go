// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

var update = flag.Bool("update", false, "rewrite the golden files of testdata")

func testVault(t *testing.T) *crypto.Vault {
	t.Helper()
	v, err := crypto.NewVault(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func testCA(t *testing.T) *pki.CertificateAuthority {
	t.Helper()
	ca, err := pki.NewCA("norca", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// importable is the cluster of planOfTheTest with the CA of its servers, and what an operator
// gives to write it.
func importable(t *testing.T) (*Cluster, WriteOptions) {
	t.Helper()
	plan, err := config.Parse([]byte(planOfTheTest), config.FormatYAML, "")
	if err != nil {
		t.Fatal(err)
	}
	c, ca := clusterOf(t, plan), testCA(t)
	for i := range c.Nodes {
		c.Nodes[i].CA = string(ca.CertPEM)
		c.Nodes[i].GossipKey = plan.Security.GossipEncryptionKey
		c.Nodes[i].ClientID = "client-id-of-" + c.Nodes[i].Name
	}
	c.Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "admin", SSHAgent: true}
	return c, WriteOptions{Dir: filepath.Join(t.TempDir(), "cluster"), Vault: testVault(t), Token: "marker-token",
		CACert: ca.CertPEM, CAKey: ca.KeyPEM, KnownHosts: []byte("10.0.0.11 ssh-ed25519 AAAA\n"),
		Proof: func(string) (string, error) { return "No changes.\n", nil }}
}

// filesOf are the files of a directory with their texts.
func filesOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	res := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		name, _ := filepath.Rel(dir, path)
		res[filepath.ToSlash(name)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// nothingLeft says that an import that failed left nothing beside the directory.
func nothingLeft(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil || len(entries) > 0 {
		t.Errorf("there is %v, %v", entries, err)
	}
}

func TestWrite_SameConfiguration(t *testing.T) {
	c, o := importable(t)
	// Node scaling can use the name of a node again.
	c.Nodes = append(c.Nodes, Node{Name: "c1", ClientID: "of a machine", Role: RoleClient, Scaled: true})
	o.Proof = func(file string) (string, error) {
		if _, err := config.LoadFromFile(file); err != nil {
			t.Error(err)
		}
		return "look at " + file, nil
	}
	res, err := Write(c, o)
	if err != nil {
		t.Fatal(err)
	}
	if res.NoCAKey != "" || res.NoProof != "" || res.Proof != "look at "+filepath.Join(o.Dir, PlanFile) {
		t.Errorf("%+v", res)
	}
	loaded, err := config.LoadFromFile(filepath.Join(o.Dir, PlanFile))
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Security.GossipEncryptionKey != config.GossipAutoGenerate {
		t.Errorf("the plan has the gossip key %q", loaded.Security.GossipEncryptionKey)
	}
	store := state.New(loaded, o.Vault)
	key, _, err := store.ReadUserSecret(store.GossipKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	loaded.Security.GossipEncryptionKey = strings.TrimSpace(key)
	again := clusterOf(t, loaded)
	if len(again.Nodes) != len(c.Nodes)-1 {
		t.Fatalf("%d nodes", len(again.Nodes))
	}
	for i, n := range again.Nodes {
		if was := c.Nodes[i]; string(n.Config[0].Data) != string(was.Config[0].Data) || n.Config[0].Path != was.Config[0].Path || n.Address != was.Address {
			t.Errorf("%s has %s\n%s\nand had %s\n%s", n.Name, n.Config[0].Path, n.Config[0].Data, was.Config[0].Path, was.Config[0].Data)
		}
	}
	if conn := loaded.Inventory.Clients[2].Connection; conn.SSHUser != "admin" || !conn.SSHAgent {
		t.Errorf("the login is %+v", conn)
	}

	inst, err := store.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	if e := inst.Nodes["c1"]; len(inst.Nodes) != 6 || e == nil || e.Role != config.RoleClient || e.State != state.StateInstalled || e.Release != "v1.2.3" ||
		e.ClientID != "client-id-of-c1" || inst.Nodes["s1"].Role != config.RoleMaster {
		t.Errorf("%+v", inst.Nodes)
	}
	for file, want := range map[string]string{loaded.Security.ACL.ManagementTokenOutput: o.Token, "certs/norca-ca-key.pem": string(o.CAKey)} {
		if got, _, err := store.ReadUserSecret(filepath.Join(o.Dir, filepath.FromSlash(file))); err != nil || strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s: %v, or another value", file, err)
		}
	}
	files := filesOf(t, o.Dir)
	if !strings.Contains(files[PlanFile], "\n  extra {\n    gc_interval") || !strings.Contains(files["inventory/eu/servers.hcl"], "    extra {\n      event_buffer_size") {
		t.Errorf("the settings in extra are no block:\n%s", files[PlanFile])
	}
	if text := files["inventory/eu/clients.hcl"]; strings.Contains(text, "become") {
		t.Errorf("a login of root without a difference:\n%s", text)
	}
	if files["certs/norca-ca.pem"] != string(o.CACert) || files[".norca-deployer/known_hosts"] != string(o.KnownHosts) {
		t.Error("the CA or the known hosts are other ones")
	}
}

// No secret of the cluster or of the operator is in a file in the clear, whatever part of the
// cluster it is from.
func TestWrite_NoSecretInClear(t *testing.T) {
	c, o := importable(t)
	c.Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "admin", SSHPassword: "marker-ssh", BecomePassword: "marker-become", SSHKeyPassphrase: "marker-phrase"}
	c.Bastions = []config.BastionConfig{{Host: "192.0.2.1", SSHUser: "admin", SSHPassword: "marker-bastion", SSHKeyPassphrase: "marker-bphrase"}}
	secrets := `
vault { enabled = true
 address = "http://10.0.0.5:8200"
 token = "marker-vault" }
consul { token = "marker-consul"
 auth = "user:marker-auth" }
client { enabled = true
 meta { db_password = "marker-meta" }
 options { "api.secret" = "marker-option" } }
plugin "docker" { config { auth { config = "marker-docker" } } }
acl { replication_token = "marker-replication" }
telemetry { circonus_api_token = "marker-telemetry" }
`
	n := &c.Nodes[4]
	n.Config = append(n.Config, ConfigFile{Path: "/etc/norca.d/other.hcl", Data: []byte(secrets)})
	proof := o.Proof
	o.Proof = func(file string) (string, error) {
		// The deployer can read what is encrypted.
		p, err := config.LoadFromFile(file)
		if err != nil {
			t.Error(err)
			return "", err
		}
		if got, err := o.Vault.ResolveSecret(p.Inventory.Clients[0].Connection.SSHPassword); err != nil || got != "marker-ssh" {
			t.Errorf("the password of a login cannot be read again: %v", err)
		}
		return proof(file)
	}
	if _, err := Write(c, o); err != nil {
		t.Fatal(err)
	}
	report := ""
	for name, text := range filesOf(t, o.Dir) {
		if i := strings.Index(text, "marker-"); i >= 0 {
			t.Errorf("%s has a secret: %s", name, strings.SplitN(text[i:], "\n", 2)[0])
		}
		for what, secret := range map[string]string{"the gossip key": n.GossipKey, "the key of the CA": strings.Split(string(o.CAKey), "\n")[1]} {
			if strings.Contains(text, secret) {
				t.Errorf("%s has %s", name, what)
			}
		}
		if name == ReportFile {
			report = text
		}
	}
	for _, key := range []string{"consul.token", "client.meta.db_password", "acl.replication_token"} {
		if !strings.Contains(report, key) {
			t.Errorf("the report does not name %s:\n%s", key, report)
		}
	}
}

func TestWrite_Refused(t *testing.T) {
	other := testCA(t)
	for name, test := range map[string]struct {
		change func(c *Cluster, o *WriteOptions)
		want   string
	}{
		"no master key":     {func(_ *Cluster, o *WriteOptions) { o.Vault = nil }, "master encryption key not found"},
		"unread server":     {func(c *Cluster, _ *WriteOptions) { c.Nodes[1].Error = "no route to host" }, "the server s2 was not read: no route to host"},
		"one name":          {func(c *Cluster, _ *WriteOptions) { c.Nodes[4].Name = "c1" }, "several nodes with the name c1"},
		"one name, one bad": {func(c *Cluster, _ *WriteOptions) { c.Nodes[4].Name, c.Nodes[4].Error = "s1", "x" }, "several nodes with the name s1"},
		"region":            {func(c *Cluster, _ *WriteOptions) { c.Region = "../eu" }, "the region \"../eu\""},
		"region ..":         {func(c *Cluster, _ *WriteOptions) { c.Region = ".." }, "the region \"..\""},
		"region .":          {func(c *Cluster, _ *WriteOptions) { c.Region = "." }, "the region \".\""},
		"region of words":   {func(c *Cluster, _ *WriteOptions) { c.Region = "a b" }, "the region \"a b\""},
		"region with ü":     {func(c *Cluster, _ *WriteOptions) { c.Region = "ü" }, "the region \"ü\""},
		"unwritable server": {func(c *Cluster, _ *WriteOptions) {
			c.Nodes[1].Config = append(c.Nodes[1].Config, ConfigFile{Path: argumentsFile, Data: []byte(`{"server":{"raft_odd":"x ${ y"}}`)})
		}, "the server s2 was not read: a value of its configuration cannot be written"},
		"other CA":      {func(_ *Cluster, o *WriteOptions) { o.CACert = other.CertPEM }, "is not that of the CA of the servers"},
		"no CA":         {func(c *Cluster, o *WriteOptions) { o.CACert, o.CAKey = nil, nil; forgetCA(c) }, "Give its certificate with --ca-cert"},
		"no encryption": {func(_ *Cluster, o *WriteOptions) { o.Vault = &crypto.Vault{} }, "crypto/aes"},
	} {
		t.Run(name, func(t *testing.T) {
			c, o := importable(t)
			test.change(c, &o)
			if _, err := Write(c, o); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v, want %q", err, test.want)
			}
			nothingLeft(t, o.Dir)
		})
	}

	// A CA for a cluster without TLS.
	_, o := importable(t)
	c := &Cluster{Region: "eu", Nodes: []Node{aNode("s1", RoleServer, "10.0.0.1", aServer)}}
	if _, err := Write(c, o); err == nil || !strings.Contains(err.Error(), "without TLS") {
		t.Errorf("got %v", err)
	}
	nothingLeft(t, o.Dir)
	o.CACert, o.CAKey = nil, nil
	if res, err := Write(c, o); err != nil || res.NoCAKey != "" {
		t.Errorf("got %+v, %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(o.Dir, "certs")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a cluster without TLS has certs: %v", err)
	}
}

func forgetCA(c *Cluster) {
	for i := range c.Nodes {
		c.Nodes[i].CA = ""
	}
}

func TestWrite_Directory(t *testing.T) {
	c, o := importable(t)
	if err := os.Mkdir(o.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(o.Dir); err != nil {
		t.Errorf("an empty directory: %v", err)
	}
	if _, err := Write(c, o); err != nil {
		t.Fatal(err)
	}
	before := filesOf(t, o.Dir)
	if _, err := Write(c, o); err == nil || !strings.Contains(err.Error(), "never writes over a plan") {
		t.Errorf("a second import: %v", err)
	}
	if after := filesOf(t, o.Dir); len(after) != len(before) || after[PlanFile] != before[PlanFile] {
		t.Error("the second import changed the directory")
	}
	// A shell completes the name with a slash.
	if err := CheckDir(filepath.Join(t.TempDir(), "new") + string(filepath.Separator)); err != nil {
		t.Errorf("a slash at the end: %v", err)
	}
	// Nobody can put another directory in the place of the current one.
	t.Chdir(t.TempDir())
	for _, dir := range []string{".", "." + string(filepath.Separator), filepath.Join("..", filepath.Base(must(os.Getwd())))} {
		if err := CheckDir(dir); err == nil || !strings.Contains(err.Error(), "the current directory") {
			t.Errorf("%s: %v", dir, err)
		}
	}
	file := filepath.Join(o.Dir, PlanFile)
	for _, dir := range []string{file, filepath.Join(o.Dir, "no", "cluster"), filepath.Join(file, "cluster")} {
		if err := CheckDir(dir); err == nil {
			t.Errorf("%s can be written", dir)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// The directory has the secrets of the cluster, and only the user can read it.
func TestWrite_Rights(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such rights")
	}
	c, o := importable(t)
	if _, err := Write(c, o); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(o.Dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has the mode %s", path, info.Mode())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// An import that ends early leaves nothing, wherever it ends.
func TestWrite_AllOrNothing(t *testing.T) {
	real, full := writePrivate, errors.New("no space left on device")
	t.Cleanup(func() { writePrivate = real })
	for left := 0; ; left++ {
		c, o := importable(t)
		n := left
		writePrivate = func(path string, data []byte) error {
			if n--; n < 0 {
				return errors.Join(real(path, data[:len(data)/2]), full)
			}
			return real(path, data)
		}
		_, err := Write(c, o)
		if err == nil {
			if left < 7 { // the CA, the known hosts, four files of the plan and the report
				t.Errorf("only %d files are written that way", left)
			}
			break
		}
		if !errors.Is(err, full) {
			t.Errorf("after %d files: %v", left, err)
		}
		nothingLeft(t, o.Dir)
	}

	writePrivate = real
	c, o := importable(t)
	end := errors.New("interrupted")
	stopped := false
	o.Proof = func(string) (string, error) { stopped = true; return "half of it", errors.New("x") }
	o.Interrupted = func() error {
		if stopped {
			return end
		}
		return nil
	}
	if _, err := Write(c, o); !errors.Is(err, end) {
		t.Errorf("got %v", err)
	}
	nothingLeft(t, o.Dir)
}

func TestWrite_NoKeyOfTheCA(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string][]byte{"none": nil, "RSA": rsaKey, "of another CA": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), "no key": []byte("x")} {
		c, o := importable(t)
		o.CAKey, o.CACert = key, nil
		res, err := Write(c, o)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		files := filesOf(t, o.Dir)
		if _, there := files["certs/norca-ca-key.pem"]; there || files["certs/norca-ca.pem"] != c.Nodes[0].CA || res.NoCAKey == "" {
			t.Errorf("%s: %+v", name, res)
		}
		if first, _, _ := strings.Cut(files[ReportFile], "\n"); !strings.HasPrefix(first, "No node can be added") || !strings.Contains(first, "pki rotate-ca --lost-key") {
			t.Errorf("%s: the report starts with %q", name, first)
		}
		if !strings.Contains(files[ReportFile], res.NoCAKey) {
			t.Errorf("%s: the report does not say %q", name, res.NoCAKey)
		}
	}
}

// A plan that an apply refuses is written, and the report says why.
func TestWrite_PlanToComplete(t *testing.T) {
	c, o := importable(t)
	c.Nodes[3].Config = append(c.Nodes[3].Config, ConfigFile{Path: "/etc/norca.d/z.hcl", Data: []byte(`client { meta { "my rack" = "r1" } }`)})
	o.Proof = func(string) (string, error) { t.Error("the nodes were compared"); return "", nil }
	res, err := Write(c, o)
	if err != nil {
		t.Fatal(err)
	}
	if files := filesOf(t, o.Dir); res.NoProof == "" || !strings.Contains(files[ReportFile], res.NoProof) || !strings.Contains(files[ReportFile], "completed by hand") {
		t.Errorf("%+v\n%s", res, files[ReportFile])
	}
}

func TestWrite_Report(t *testing.T) {
	c, o := importable(t)
	c.Nodes[4].Error = "no answer\nfrom it"
	c.Nodes[5].Config = append(c.Nodes[5].Config, ConfigFile{Path: `C:\norca\more.hcl`, Data: []byte("client {\n  odd = \"a `b`\"\n  token = \"x\"\n}\nnew_key = " + `"` + strings.Repeat("ä", 300) + `"`)})
	for i := range 7 {
		c.Nodes = append(c.Nodes, Node{Name: "web-" + string(rune('a'+i)), Role: RoleClient, Scaled: true})
	}
	c.Releases = []Release{{"apps", "shop", "norca-gitops"}, {"apps", "db", ""}}
	c.Bindings = []string{"gitops/shop"}
	c.LinkCA, c.Scaling = true, &Scaling{Namespace: "norca-system", Validity: "720h", TrustDomain: "eu.example.com", Boot: true}
	c.Notes = []string{"the servers disagree about something"}
	o.Token = ""
	o.Proof = func(string) (string, error) { return "c1: 1 change\n", errors.New("c3 did not answer") }
	res, err := Write(c, o)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.LeftOut, []string{"c2"}) || res.NoProof != "c3 did not answer" {
		t.Errorf("%+v", res)
	}
	files := filesOf(t, o.Dir)
	golden := filepath.Join("testdata", ReportFile)
	if *update {
		if err := os.WriteFile(golden, []byte(files[ReportFile]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if files[ReportFile] != string(want) {
		t.Errorf("the report is another one than %s. Run the test with -update and look at the change:\n%s", golden, files[ReportFile])
	}

	// What the plan does not have is there as a comment that can become a part of it.
	clients := files["inventory/eu/clients.hcl"]
	if !strings.Contains(clients, "# c2 was not read: no answer\n# from it\n# clients {\n") {
		t.Errorf("%s", clients)
	}
	_, scaling, _ := strings.Cut(files[PlanFile], "# node_scaling {")
	for _, line := range []string{`#   namespace = "norca-system"`, `#   validity = "720h"`, `#     install = "boot"`, "# }"} {
		if !strings.Contains(scaling, "\n"+line+"\n") {
			t.Errorf("the plan has no line %s:\n%s", line, files[PlanFile])
		}
	}
}

// A line of many nodes names some of them.
func TestTogether(t *testing.T) {
	var rest []Rest
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		rest = append(rest, Rest{Node: n, Key: "x", Value: "1"}, Rest{Node: n, Key: "token", Value: "of " + n, Secret: true}, Rest{Node: n, Key: "token", Value: "2 of " + n, Secret: true})
	}
	rest = append(rest, Rest{Node: "h", Key: "x", Value: "2", File: "/f", Line: 3})
	rest = append(rest, Rest{Node: "h", Key: "token", Secret: true, Place: "p"}, Rest{Node: "h", Key: "token", Secret: true, Added: true, Place: "q"})
	r := &reportWriter{}
	r.lines(rest)
	want := "- `x` = `1` on a, b, c, d, e and 2 more\n" +
		"- `token` = a value is there, which this file does not show on a, b, c, d, e and 2 more. The plan has no key for it\n" +
		"- `x` = `2` (`/f`, line 3) on h\n" +
		"- `token` = a value is there, which this file does not show on h. Its place in the plan is `p`, in clear text\n" +
		"- `token` = a value is there, which this file does not show on h\n"
	if r.String() != want {
		t.Errorf("got\n%s\nwant\n%s", r.String(), want)
	}
}

// What the report says about a cluster that has something special.
func TestIsLogin(t *testing.T) {
	for name, want := range map[string]bool{"AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true, "AWS_SESSION_TOKEN": true, "AWS_PROFILE": true,
		"AWS_SHARED_CREDENTIALS_FILE": true, "AWS_WEB_IDENTITY_TOKEN_FILE": true, "AWS_REGION": false, "NORCA_TOKEN_FILE": false} {
		if got := isLogin("the variable " + name + " of the service"); got != want {
			t.Errorf("%s: %t", name, got)
		}
	}
	if isLogin("AWS_PROFILE") {
		t.Error("a key of the configuration is no variable")
	}
}

func TestReport_Special(t *testing.T) {
	plain := func() *writer {
		w := &writer{cluster: &Cluster{Region: "eu"}, plan: &config.DeploymentPlan{}, res: &Written{}}
		w.plan.Security.TLSEnabled = true
		return w
	}
	for name, test := range map[string]struct {
		change func(w *writer)
		want   string
	}{
		"no TLS":         {func(w *writer) { w.plan.Security.TLSEnabled = false }, "The cluster runs without TLS."},
		"no clients":     {func(w *writer) {}, "3. Run `norca-deployer apply -c cluster.hcl`."},
		"client name":    {func(w *writer) { w.plan.Inventory.Clients = []config.NodeConfig{{Hostname: "it's 1"}} }, `--limit 'it'\''s 1'`},
		"key of backups": {func(w *writer) { w.rest = []Rest{{Node: "s1", Key: "server.backup.signing.key_file", Value: "/k"}} }, "deletes it from the servers"},
		"login of the backup": {func(w *writer) {
			w.rest = []Rest{{Node: "s1", Key: "server.backup.destination.far.secret_key", Secret: true}, {Node: "s2", Key: "server.backup.destination.far.secret_key", Secret: true}}
		}, "- The login of the backup destination `far` goes on s1, s2 with"},
		"login in a variable": {func(w *writer) {
			w.cluster.Nodes = []Node{{Name: "s1", Role: RoleServer}, {Name: "c1", Role: RoleClient}}
			w.plan.Backup = &config.BackupConfig{Enabled: true, Destination: config.BackupDestinationConfig{Name: "far", Type: "s3"}}
			w.rest = []Rest{{Node: "s1", Key: "the variable AWS_SECRET_ACCESS_KEY of the service"}, {Node: "c1", Key: "the variable AWS_SECRET_ACCESS_KEY of the service"}}
		}, "- The login of the backup destination `far` goes on s1 with"},
		"a setting of AWS": {func(w *writer) {
			w.cluster.Nodes = []Node{{Name: "s1", Role: RoleServer}}
			w.plan.Backup = &config.BackupConfig{Enabled: true, Destination: config.BackupDestinationConfig{Name: "far", Type: "s3"}}
			w.rest = []Rest{{Node: "s1", Key: "the variable AWS_REGION of the service"}, {Node: "s1", Key: "the variable AWS_EC2_METADATA_DISABLED of the service"}}
		}, ""},
		"place in clear": {func(w *writer) { w.rest = []Rest{{Node: "s1", Key: "x", Secret: true, Place: "a[].b"}} }, "on s1. Its place in the plan is `a[].b`, in clear text\n"},
		"place in a file": {func(w *writer) {
			w.rest = []Rest{{Node: "s1", Key: "consul.token", Secret: true, Place: "consul.token_file"}}
		}, "on s1. Its place is the file of `consul.token_file`, which can be encrypted\n"},
		"no login":       {func(w *writer) { w.rest = []Rest{{Node: "s1", Key: "server.backup.destination.far.region"}} }, ""},
		"no place":       {func(w *writer) { w.rest = []Rest{{Node: "s1", Key: "vault.token", Secret: true}} }, "on s1. The plan has no key for it\n"},
		"the gossip key": {func(w *writer) { w.rest = []Rest{{Node: "s1", Key: "server.encrypt", Secret: true}} }, "on s1. The plan has the key that the servers use\n"},
		"variables":      {func(w *writer) { w.rest = []Rest{{Node: "s1", Key: "the variable A of the service"}} }, "drop-in of systemd"},
		"a directory that changes": {func(w *writer) {
			w.rest = []Rest{{Node: "s1", Key: "tls_dir", Value: "/a", To: "/b", Why: "/a also has x"}}
		},
			"- `tls_dir`: `/a` becomes `/b` on s1, because /a also has x\n"},
		"a directory that stays": {func(w *writer) {
			w.rest = []Rest{{Node: "s1", Key: "log_dir", Value: "/a", To: "/a", Why: "/a leads to /b by a link"}, {Node: "s2", Key: "log_dir", Value: "/a", To: "/a", Why: "/a leads to /c by a link"}}
		}, "- `log_dir`: /a leads to /b by a link on s1\n- `log_dir`: /a leads to /c by a link on s2\n"},
		"drop-ins": {func(w *writer) {
			w.cluster.Nodes = []Node{{Name: "s1", Service: Service{DropIns: []string{"/a.conf", "/b.conf"}}}, {Name: "s2", Service: Service{DropIns: []string{"/a.conf"}}}, {Name: "s3", Error: "x", Service: Service{DropIns: []string{"/a.conf"}}}}
		}, "stay, and win over the service of the deployer: `/a.conf` on s1, s2; `/b.conf` on s1"},
		"leaves on a stop": {func(w *writer) {
			w.cluster.Nodes = []Node{{Name: "s1", Platform: "linux"}, {Name: "s2", Platform: "linux"}, {Name: "w1", Platform: "windows"}, {Name: "w2", Platform: "windows"}}
			w.rest = []Rest{{Node: "s1", Key: "leave_on_terminate", Value: "true"}, {Node: "s2", Key: "leave_on_interrupt", Value: "true"}, {Node: "w1", Key: "leave_on_interrupt", Value: "true"}, {Node: "w2", Key: "leave_on_terminate", Value: "true"},
				{Node: "s2", Key: "leave_on_terminate", Value: "false"}}
		}, "- At the first apply s1, w1 leave the cluster"},
		"distrusted": {func(w *writer) {
			w.rest = []Rest{{Node: "s1", Key: "tls.distrusted_ca_file", Value: "/etc/x.pem"}}
		}, "- After the first apply s1 trust the CAs again that `tls.distrusted_ca_file` (`/etc/x.pem`) names."},
		"added":             {func(w *writer) { w.rest = []Rest{{Node: "s1", Key: "x", Value: "1", Added: true}} }, "## Settings that an apply adds"},
		"without a place":   {func(w *writer) { w.rest = []Rest{{Node: "s1", Key: "x", Value: "1"}} }, "## Settings without a place in the plan"},
		"client of the API": {func(w *writer) { w.plan.Security.VerifyHTTPSClient, w.res.NoCAKey = true, "x" }, "begin the rotation of the CA before the first apply"},
		"scaled machines":   {func(w *writer) { w.cluster.Nodes = []Node{{Name: "web-a", Scaled: true}} }, "Node scaling made 1 machine: web-a."},
		"fences":            {func(w *writer) { w.res.Proof = "a ``` b" }, "````text\na ``` b\n````\n"},
	} {
		w := plain()
		if name != "no clients" && test.want != "" && strings.Contains(w.report(), test.want) {
			t.Errorf("%s: each report has %q", name, test.want)
		}
		test.change(w)
		if test.want == "" && strings.Contains(w.report(), "The login of the backup") {
			t.Errorf("%s: %s", name, w.report())
		}
		if text := w.report(); !strings.Contains(text, test.want) {
			t.Errorf("%s: no %q in\n%s", name, test.want, text)
		}
	}
}

func TestSameNodes(t *testing.T) {
	load := func(old, new string) *config.DeploymentPlan {
		p, err := config.Parse([]byte(strings.Replace(planOfTheTest, old, new, 1)), config.FormatYAML, "")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := sameNodes(load("", ""), load("", "")); err != nil {
		t.Error(err)
	}
	for old, want := range map[string]string{"raft_multiplier: 3": "of s2", "node_pool: web": "of c1", "    - {host: 10.0.0.23, hostname: c3": "2 nodes of 3"} {
		change := "raft_multiplier: 4"
		switch want {
		case "of c1":
			change = "node_pool: other"
		case "2 nodes of 3":
			change = "    #" + old
		}
		if err := sameNodes(load("", ""), load(old, change)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", old, err)
		}
	}
}

// A machine with Windows has no sudo. The login of an administrator is the same one for all.
func TestWrite_BecomeWithWindows(t *testing.T) {
	c, o := importable(t)
	c.Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "ops", SSHAgent: true, Become: true}
	c.Nodes = append(c.Nodes, Node{Name: "w9", Address: "10.0.0.99", Role: RoleClient, Platform: "windows", Error: "x"})
	asked := false
	o.Proof = func(string) (string, error) { asked = true; return "", nil }
	res, err := Write(c, o)
	if err != nil {
		t.Fatal(err)
	}
	if !asked || res.NoProof != "" {
		t.Errorf("not compared: %s", res.NoProof)
	}
	loaded, err := config.LoadFromFile(filepath.Join(o.Dir, PlanFile))
	if err != nil {
		t.Fatal(err)
	}
	platforms := map[string]bool{}
	for _, n := range slices.Concat(loaded.Inventory.Masters, loaded.Inventory.Clients) {
		platforms[n.Platform] = true
		if n.Connection.Become != (n.Platform == "linux") || n.Connection.SSHUser != "ops" {
			t.Errorf("%s with %s: %+v", n.Hostname, n.Platform, n.Connection)
		}
	}
	if len(platforms) != 2 {
		t.Errorf("only %v", platforms)
	}
	inst, err := state.New(loaded, o.Vault).LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	for name, n := range inst.Nodes {
		if n.Node.Connection.Become != (n.Node.Platform == "linux") {
			t.Errorf("%s is installed with %+v", name, n.Node.Connection)
		}
	}
	if text := filesOf(t, o.Dir)["inventory/eu/clients.hcl"]; !strings.HasSuffix(text, "#   platform = \"windows\"\n#   connection {\n#     become = false\n#   }\n# }\n") {
		t.Errorf("the client that was not read: %s", text)
	}
}
