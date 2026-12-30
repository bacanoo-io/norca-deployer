// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl"

	"github.com/bacanoo-io/norca/rigger/sign"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const backupSigningPlan = `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
backup:
  enabled: true
  schedule: "0 * * * *"
  destination: {name: nas, type: directory, path: /srv/backups}
  encryption: {recipients: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]}
  signing:
    key_file: keys/backup.pem
    trusted_keys: [keys/one.pub, keys/two.pub]
inventory:
  masters:
    - {host: 10.0.0.1, hostname: m1}
`

func publicPEM(t *testing.T, pub crypto.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func pkcs8PEM(t *testing.T, key crypto.Signer) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func ecKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// encryptedFile in front of the content of a file has the fixture encrypt it
// with the master key.
const encryptedFile = "encrypted:"

// backupSigningFixture writes files next to backupSigningPlan, none for an
// empty content; those that files does not name are good ones.
func backupSigningFixture(t *testing.T, files map[string]string) (*config.DeploymentPlan, *state.Store) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	all := map[string]string{
		"plan.yaml": backupSigningPlan, "keys/backup.pem": pkcs8PEM(t, ecKey(t)),
		"keys/one.pub": publicPEM(t, ecKey(t).Public()), "keys/two.pub": publicPEM(t, ecKey(t).Public()),
	}
	maps.Copy(all, files)
	vault := testVault(t)
	for name, data := range all {
		if data == "" {
			continue
		}
		if text, ok := strings.CutPrefix(data, encryptedFile); ok {
			var err error
			if data, err = vault.Encrypt(text); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan := loadPlanFile(t, filepath.Join(dir, "plan.yaml"))
	store, err := state.Open(plan, vault)
	if err != nil {
		t.Fatal(err)
	}
	return plan, store
}

// The key is decrypted, uploaded for root only under the name that norca.hcl
// gives, and written again only when it changed.
func TestBackupSigningKeyUpload(t *testing.T) {
	key := pkcs8PEM(t, ecKey(t))
	for name, file := range map[string]string{"plain": key, "encrypted": encryptedFile + key} {
		plan, store := backupSigningFixture(t, map[string]string{"keys/backup.pem": file})
		signing, err := resolveBackupSigning(plan, store)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		m := &plan.Inventory.Masters[0]
		paths := storage.ResolveNodePaths(m, plan)
		conn := connector.NewFakeConnector()
		if changed, err := syncBackupSigningKey(conn, paths, signing); err != nil || !changed {
			t.Fatalf("%s: changed %v, %v", name, changed, err)
		}
		path := paths.TLSDir + "/backup-signing-key.pem"
		if string(conn.Files[path]) != key || conn.Modes[path] != 0o600 {
			t.Errorf("%s: %s has the mode %04o, or not the key", name, path, conn.Modes[path])
		}
		if cfg := generateFor(plan, m, true); !strings.Contains(cfg, `key_file = "`+path+`"`) {
			t.Errorf("%s: norca.hcl does not name %s:\n%s", name, path, cfg)
		}
		if changed, err := syncBackupSigningKey(conn, paths, signing); err != nil || changed {
			t.Errorf("%s, again: changed %v, %v", name, changed, err)
		}
	}
}

// The private keys that Norca reads without a password are taken; every other
// file is an error before a node is changed, without a part of its content.
func TestBackupSigningKeyKinds(t *testing.T) {
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey := func(bits int) *rsa.PrivateKey {
		key, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	cosign := func(password string) string {
		text, err := sign.MarshalPrivateKey(ecKey(t), []byte(password))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	sec1, err := x509.MarshalECPrivateKey(ecKey(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ file, want string }{
		"PKCS#8":               {pkcs8PEM(t, ecKey(t)), ""},
		"Ed25519":              {pkcs8PEM(t, edKey), ""},
		"RSA":                  {pkcs8PEM(t, rsaKey(2048)), ""},
		"SEC 1":                {string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: sec1})), ""},
		"rigger, no password":  {cosign(""), ""},
		"rigger with password": {cosign("secret"), "protected with a password"},
		"small RSA":            {pkcs8PEM(t, rsaKey(1024)), "at least 2048 bits"},
		"public key":           {publicPEM(t, ecKey(t).Public()), "no private key that Norca reads"},
		"broken":               {"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n", "no private key that Norca reads"},
		"no PEM":               {"hunter2", "no private key that Norca reads"},
	} {
		plan, store := backupSigningFixture(t, map[string]string{"keys/backup.pem": tc.file})
		_, err := resolveBackupSigning(plan, store)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "backup.signing.key_file: ") {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
			continue
		}
		for line := range strings.SplitSeq(strings.TrimSpace(tc.file), "\n") {
			if strings.Contains(err.Error(), line) {
				t.Errorf("%s: the error has a line of the file", name)
			}
		}
	}
	plan, store := backupSigningFixture(t, map[string]string{"keys/backup.pem": ""})
	if _, err := resolveBackupSigning(plan, store); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing: %v", err)
	}
}

// Every public key of the files is an element of trusted_keys as the agent
// reads it, and only public keys get there.
func TestBackupTrustedKeys(t *testing.T) {
	one, two, three := publicPEM(t, ecKey(t).Public()), publicPEM(t, ecKey(t).Public()), publicPEM(t, ecKey(t).Public())
	plan, store := backupSigningFixture(t, map[string]string{
		"keys/one.pub": "the key of the old region\r\n" + strings.ReplaceAll(one, "\n", "\r\n"), "keys/two.pub": two + "\n" + three,
	})
	signing, err := resolveBackupSigning(plan, store)
	if err != nil {
		t.Fatal(err)
	}
	m := &plan.Inventory.Masters[0]
	cfg := GenerateNorcaConfig(m, plan, storage.ResolveNodePaths(m, plan), true, GenOptions{BackupTrustedKeys: signing.trustedKeys})
	var got struct {
		Server struct {
			Backup struct {
				Signing struct {
					KeyFile     string   `hcl:"key_file"`
					TrustedKeys []string `hcl:"trusted_keys"`
				} `hcl:"signing"`
			} `hcl:"backup"`
		} `hcl:"server"`
	}
	if err := hcl.Decode(&got, cfg); err != nil {
		t.Fatalf("no HCL: %v\n%s", err, cfg)
	}
	if want := []string{one, two, three}; !reflect.DeepEqual(got.Server.Backup.Signing.TrustedKeys, want) {
		t.Errorf("trusted_keys = %q, want %q", got.Server.Backup.Signing.TrustedKeys, want)
	}

	private := pkcs8PEM(t, ecKey(t))
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ file, want string }{
		"private key": {private, "holds a PRIVATE KEY block; only public keys belong there"},
		"both":        {one + private, "holds a PRIVATE KEY block; only public keys belong there"},
		"no key":      {"nothing\n", "holds no public key"},
		"small RSA":   {publicPEM(t, small.Public()), "at least 2048 bits"},
		"missing":     {"", "two.pub"},
	} {
		plan, store := backupSigningFixture(t, map[string]string{"keys/two.pub": tc.file})
		if _, err := resolveBackupSigning(plan, store); err == nil || !strings.Contains(err.Error(), tc.want) ||
			!strings.HasPrefix(err.Error(), "backup.signing.trusted_keys: ") || strings.Contains(err.Error(), "BEGIN") {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

// Without a key there is no upload, no key_file and, without trusted keys, no
// block; the key of a former plan is removed from the server.
func TestBackupSigningUnset(t *testing.T) {
	for name, mutate := range map[string]func(p *config.DeploymentPlan){
		"no backup":   func(p *config.DeploymentPlan) { p.Backup = nil },
		"disabled":    func(p *config.DeploymentPlan) { p.Backup.Enabled = false },
		"no signing":  func(p *config.DeploymentPlan) { p.Backup.Signing = nil },
		"empty block": func(p *config.DeploymentPlan) { p.Backup.Signing = &config.BackupSigningConfig{} },
	} {
		plan, store := backupSigningFixture(t, nil)
		mutate(plan)
		signing, err := resolveBackupSigning(plan, store)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		m := &plan.Inventory.Masters[0]
		paths := storage.ResolveNodePaths(m, plan)
		conn := connector.NewFakeConnector()
		if changed, err := syncBackupSigningKey(conn, paths, signing); err != nil || changed || len(conn.Files) != 0 {
			t.Errorf("%s: changed %v, %v, files %d", name, changed, err, len(conn.Files))
		}
		cfg := GenerateNorcaConfig(m, plan, paths, true, GenOptions{BackupTrustedKeys: signing.trustedKeys})
		if strings.Contains(cfg, "signing") {
			t.Errorf("%s: norca.hcl has a signing block:\n%s", name, cfg)
		}
		if err := removeBackupSigningKey(conn, paths, signing); err != nil {
			t.Fatal(err)
		}
		if want := []string{"rm -f '" + paths.TLSDir + "/backup-signing-key.pem'"}; !reflect.DeepEqual(conn.Commands, want) {
			t.Errorf("%s: commands %q, want %q", name, conn.Commands, want)
		}
	}
	// The key of the plan stays.
	plan, store := backupSigningFixture(t, nil)
	signing, err := resolveBackupSigning(plan, store)
	if err != nil {
		t.Fatal(err)
	}
	conn := connector.NewFakeConnector()
	if err := removeBackupSigningKey(conn, storage.ResolveNodePaths(&plan.Inventory.Masters[0], plan), signing); err != nil || len(conn.Commands) != 0 {
		t.Errorf("the key of the plan: %v, commands %q", err, conn.Commands)
	}
}

// The uninstall removes the key on both platforms.
func TestUninstallRemovesBackupSigningKey(t *testing.T) {
	linux := linuxUninstallScript(&storage.ResolvedPaths{Platform: "linux", TLSDir: "/etc/norca.d/tls"}, false, "", nil)
	windows := windowsUninstallScript(&storage.ResolvedPaths{Platform: "windows", TLSDir: `C:\norca\tls`}, false)
	if !strings.Contains(linux, "'/etc/norca.d/tls/backup-signing-key.pem'") {
		t.Errorf("Linux: %s", linux)
	}
	if !strings.Contains(windows, `'C:\norca\tls\backup-signing-key.pem'`) {
		t.Errorf("Windows: %s", windows)
	}
}

// apply reads the keys before it connects to a node, and leaves every server
// with the key, or without one that the plan no longer has.
func TestApplyChecksBackupSigningFirst(t *testing.T) {
	plan, _ := backupSigningFixture(t, map[string]string{"keys/backup.pem": "no key"})
	r := NewRunner(plan, nil)
	r.connect = func(*config.NodeConfig) (connector.Connector, error) {
		t.Error("a node was connected")
		return connector.NewFakeConnector(), nil
	}
	if err := r.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), "backup.signing.key_file") {
		t.Errorf("apply = %v, want the error of the key", err)
	}
}

// A server of a plan with a key gets it before its configuration, a client
// does not, and the first apply without it removes it after the configuration
// that no longer names it. Each of the two changes restarts the agent.
func TestPrepareNodeBackupSigning(t *testing.T) {
	plan, store := backupSigningFixture(t, map[string]string{"plan.yaml": strings.Replace(backupSigningPlan,
		"release: {version: v0.2.0}\n", strings.TrimPrefix(officialRelease, "\n")+"\n", 1) + "  clients:\n    - {host: 10.0.0.2, hostname: c1}\n"})
	equivArtifacts(t, plan)
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	prepare := func(h *equivHost, tg *target) *target {
		t.Helper()
		r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
		var err error
		if r.backupSigning, err = resolveBackupSigning(plan, store); err != nil {
			t.Fatal(err)
		}
		h.events = nil
		fresh := &target{node: tg.node, isMaster: tg.isMaster, paths: tg.paths}
		if err := r.prepareNode(fresh); err != nil {
			t.Fatal(err)
		}
		return fresh
	}
	host := func() *equivHost {
		return &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, probe: debianProbe, fresh: true}
	}
	event := func(h *equivHost, part string) int {
		return slices.IndexFunc(h.events, func(e string) bool { return strings.Contains(e, part) })
	}
	const key, conf = "backup-signing-key.pem", "/etc/norca.d/norca.hcl"

	client := host()
	prepare(client, r.targets(plan.Inventory.Clients, false)[0])
	if event(client, key) >= 0 {
		t.Errorf("the client got the key: %q", client.events)
	}

	server, tg := host(), r.targets(plan.Inventory.Masters, true)[0]
	prepared := prepare(server, tg)
	if k, c := event(server, key), event(server, conf); k < 0 || c < k {
		t.Errorf("the key is event %d, norca.hcl %d: %q", k, c, server.events)
	}
	if cfg := string(server.files[conf]); strings.Count(cfg, "BEGIN PUBLIC KEY") != 2 {
		t.Errorf("norca.hcl has not the two trusted keys:\n%s", cfg)
	}
	r.restartDone(prepared)

	plan.Backup.Signing = nil
	server.fresh = false
	after := prepare(server, tg)
	if k, c := event(server, "rm -f '/etc/norca.d/tls/"+key), event(server, conf); c < 0 || k < c {
		t.Errorf("the removal of the key is event %d, norca.hcl %d: %q", k, c, server.events)
	}
	if !after.changed {
		t.Error("the agent is not restarted without its key")
	}
}
