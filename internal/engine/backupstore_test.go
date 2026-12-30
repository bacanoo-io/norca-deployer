// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// loginMark is in each value of a login of these tests, and must be in no text that somebody
// sees.
const loginMark = "FindMe"

// The logins of backupStorePlan.
var (
	loginOfKeys = backupstore.Login{AccessKey: "AK" + loginMark, SecretKey: "Secret/" + loginMark + "+#1", SessionToken: "Token" + loginMark}
	loginOfFile = backupstore.Login{AccessKey: "AF" + loginMark, SecretKey: "File/" + loginMark}
)

// backupStorePlan has a destination of each kind. ENC(x) is x encrypted with the master key.
const backupStorePlan = `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
backup:
  enabled: true
  schedule: "0 * * * *"
  destinations:
    - name: minio
      endpoint: https://s3.example:9000
      bucket: backups
      ca_file: keys/s3.pem
      auth: {type: keys, access_key: AKFindMe, secret_key: "ENC(Secret/FindMe+#1)", session_token: "ENC(TokenFindMe)"}
    - name: far
      bucket: other
      auth: {type: file, file: keys/aws, profile: norca}
    - {name: role, bucket: third}
    - {name: nas, type: directory, path: /srv}
  encryption: {recipients: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
    - {host: 10.0.0.2, hostname: s2}
  clients:
    - {host: 10.0.0.4, hostname: c1}
`

const awsFile = "[default]\naws_access_key_id = other\naws_secret_access_key = other\n" +
	"[norca]\naws_access_key_id = AFFindMe\naws_secret_access_key = File/FindMe\n"

// encrypted puts the values of ENC(...) into a text.
func encrypted(t *testing.T, vault *crypto.Vault, text string) string {
	t.Helper()
	for {
		before, rest, ok := strings.Cut(text, "ENC(")
		if !ok {
			return text
		}
		value, after, _ := strings.Cut(rest, ")")
		enc, err := vault.Encrypt(value)
		if err != nil {
			t.Fatal(err)
		}
		text = before + enc + after
	}
}

// storeFixture writes a plan with its files beside it. A file that begins with encryptedFile is
// encrypted.
func storeFixture(t *testing.T, plan string, files map[string]string) (*config.DeploymentPlan, *state.Store, *crypto.Vault) {
	t.Helper()
	dir, vault := t.TempDir(), testVault(t)
	ca, _ := testCA(t, func(*x509.Certificate) {})
	all := map[string]string{"plan.yaml": encrypted(t, vault, plan), "keys/aws": encryptedFile + awsFile, "keys/s3.pem": ca}
	maps.Copy(all, files)
	for name, data := range all {
		if text, ok := strings.CutPrefix(data, encryptedFile); ok {
			var err error
			if data, err = vault.Encrypt(text); err != nil {
				t.Fatal(err)
			}
		}
		if data == "" {
			delete(all, name)
			continue
		}
		all[name] = data
	}
	writeFiles(t, dir, all)
	p := loadPlanFile(t, filepath.Join(dir, "plan.yaml"))
	store, err := state.Open(p, vault)
	if err != nil {
		t.Fatal(err)
	}
	return p, store, vault
}

func TestResolveBackupStores(t *testing.T) {
	for name, aws := range map[string]string{"encrypted file": encryptedFile + awsFile, "plain file": awsFile} {
		t.Run(name, func(t *testing.T) {
			plan, store, vault := storeFixture(t, backupStorePlan, map[string]string{"keys/aws": aws})
			got, err := resolveBackupStores(plan, store, vault)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 4 || got[0].login == nil || *got[0].login != loginOfKeys || got[1].login == nil || *got[1].login != loginOfFile ||
				got[2].login != nil || got[3].login != nil || got[0].ca == nil || got[1].ca != nil {
				t.Errorf("%d destinations, or another login", len(got))
			}
			plan.Backup.Enabled = false
			if got, err := resolveBackupStores(plan, store, vault); err != nil || got != nil {
				t.Errorf("backups that are off: %v, %v", got, err)
			}
		})
	}
}

// An import can take a CA file that the deployer wrote. The servers must not get another file for that,
// because each server would restart.
func TestResolveBackupStores_CAOfTheDeployer(t *testing.T) {
	ca, _ := testCA(t, func(*x509.Certificate) {})
	for name, file := range map[string]string{"of the user": ca, "of the deployer": backupCAHead + ca} {
		plan, store, vault := storeFixture(t, backupStorePlan, map[string]string{"keys/s3.pem": file})
		got, err := resolveBackupStores(plan, store, vault)
		if err != nil {
			t.Fatal(err)
		}
		if string(got[0].ca) != backupCAHead+ca {
			t.Errorf("%s: the servers get\n%s", name, got[0].ca)
		}
	}
}

// A login that cannot be read is an error with the key of the plan, and without a part of the
// login.
func TestResolveBackupStores_Errors(t *testing.T) {
	const keys, file = "backup.destinations[minio].", "backup.destinations[far].auth.file: "
	for _, tc := range []struct {
		name  string
		plan  []string // old and new
		files map[string]string
		blind bool // without the master key
		want  string
	}{
		{"no master key", nil, nil, true, keys + "auth.secret_key: an encrypted secret is configured but no master key"},
		{"damaged", []string{"ENC(Secret/FindMe+#1)", "!enc:v1:aes-gcm:FindMe"}, nil, false, keys + "auth.secret_key: "},
		{"another form", []string{"ENC(Secret/FindMe+#1)", "!enc:v9:FindMe"}, nil, false, keys + "auth.secret_key: an encrypted value is not in the form"},
		{"a line in it", []string{"ENC(Secret/FindMe+#1)", "ENC(FindMe\nx)"}, nil, false, keys + "auth.type keys: the secret key has a line break"},
		{"no file", nil, map[string]string{"keys/aws": ""}, false, file},
		{"no profile", nil, map[string]string{"keys/aws": "[other]\naws_secret_access_key = FindMe\n"}, false, file},
		{"half a profile", nil, map[string]string{"keys/aws": "[norca]\naws_secret_access_key = FindMe\n"}, false, file},
		{"no credentials file", nil, map[string]string{"keys/aws": "FindMe"}, false, file},
		{"no CA", nil, map[string]string{"keys/s3.pem": "FindMe"}, false, keys + "ca_file: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := backupStorePlan
			if tc.plan != nil {
				text = strings.NewReplacer(tc.plan...).Replace(text)
			}
			plan, store, vault := storeFixture(t, text, tc.files)
			if tc.blind {
				vault = nil
			}
			_, err := resolveBackupStores(plan, store, vault)
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) || strings.Contains(err.Error(), loginMark) {
				t.Errorf("got %v, want %s", err, tc.want)
			}

			r := NewRunner(plan, vault)
			r.connect = func(*config.NodeConfig) (connector.Connector, error) {
				t.Error("a node was connected")
				return connector.NewFakeConnector(), nil
			}
			var applied error
			out := captureStdout(t, func() { applied = r.Apply(t.Context()) })
			if applied == nil || strings.Contains(out+applied.Error(), loginMark) {
				t.Errorf("apply: %v\n%s", applied, out)
			}
		})
	}
}

// What a server of each system gets: the files, their rights, and what norca.hcl has of them. No
// login is in norca.hcl, and a client gets nothing.
func TestBackupStoreFiles(t *testing.T) {
	plan, store, vault := storeFixture(t, backupStorePlan, nil)
	stores, err := resolveBackupStores(plan, store, vault)
	if err != nil {
		t.Fatal(err)
	}
	plan.Inventory.Masters[1].Platform = "windows"
	for i := range plan.Inventory.Masters {
		node := &plan.Inventory.Masters[i]
		paths := storage.ResolveNodePaths(node, plan)
		t.Run(paths.Platform, func(t *testing.T) {
			conn := connector.NewFakeConnector()
			if changed, err := syncBackupStores(conn, paths, stores, func(string) {}); err != nil || !changed {
				t.Fatalf("changed %v, %v", changed, err)
			}
			file := func(name string) string { return joinPath(paths, paths.TLSDir, name) }
			credentials, ca := file("backup-credentials"), file("backup-minio-ca.pem")
			for profile, want := range map[string]backupstore.Login{"minio": loginOfKeys, "far": loginOfFile} {
				if got, err := backupstore.ReadProfile(conn.Files[credentials], profile); err != nil || got != want {
					t.Errorf("the profile %s: %v", profile, err)
				}
			}
			if len(conn.Files) != 2 || conn.Modes[credentials] != 0o600 || conn.Modes[ca] != 0o644 || string(conn.Files[ca]) != string(stores[0].ca) {
				t.Errorf("files %q with the modes %v", slices.Sorted(maps.Keys(conn.Files)), conn.Modes)
			}
			if changed, err := syncBackupStores(conn, paths, stores, func(string) {}); err != nil || changed {
				t.Errorf("the second time: changed %v, %v", changed, err)
			}
			conn.Files[ca] = []byte("the CA before")
			if changed, err := syncBackupStores(conn, paths, stores, func(string) {}); err != nil || !changed || string(conn.Files[ca]) != string(stores[0].ca) {
				t.Errorf("another CA: changed %v, %v", changed, err)
			}

			hcl := GenerateNorcaConfig(node, plan, paths, true, GenOptions{})
			minio := fmt.Sprintf("    destination \"minio\" {\n"+
				"      type             = \"\"\n"+
				"      endpoint         = \"https://s3.example:9000\"\n"+
				"      bucket           = \"backups\"\n"+
				"      force_path_style = false\n"+
				"      ca_file          = %q\n"+
				"      credentials_file = %q\n"+
				"      profile          = \"minio\"\n"+
				"    }\n", ca, credentials)
			far := fmt.Sprintf("      credentials_file = %q\n      profile          = \"far\"\n", credentials)
			role := "    destination \"role\" {\n      type             = \"\"\n      bucket           = \"third\"\n      force_path_style = false\n    }\n"
			for _, want := range []string{minio, far, role} {
				if !strings.Contains(hcl, want) {
					t.Errorf("norca.hcl lacks\n%s\nit is\n%s", want, hcl)
				}
			}
			if strings.Contains(hcl, loginMark) || strings.Contains(hcl, crypto.EncryptedPrefix) {
				t.Error("norca.hcl has a login")
			}
		})
	}
	client := &plan.Inventory.Clients[0]
	if hcl := GenerateNorcaConfig(client, plan, storage.ResolveNodePaths(client, plan), false, GenOptions{}); strings.Contains(hcl, "backup") {
		t.Errorf("a client has a backup block:\n%s", hcl)
	}
}

// What the plan no longer has goes, when the deployer wrote it and norca.hcl does not name it.
func TestEndBackupStores(t *testing.T) {
	const dir = "/etc/norca.d/tls/"
	login := func(key string) *backupstore.Login { return &backupstore.Login{AccessKey: key, SecretKey: "s"} }
	file := func(names ...string) string {
		var s backupStores
		for _, name := range names {
			s = append(s, backupStore{name: name, login: login(name)})
		}
		return string(backupstore.CredentialsFile(s.profiles()))
	}
	const ca = backupCAHead + "a CA"
	for _, tc := range []struct {
		name   string
		files  map[string]string
		conf   string
		stores backupStores
		want   map[string]string
		gone   []string
	}{
		{name: "all of the deployer", files: map[string]string{"backup-credentials": file("a"), "backup-a-ca.pem": ca},
			gone: []string{dir + "backup-a-ca.pem", dir + "backup-credentials"}},
		{name: "files of others", files: map[string]string{"backup-credentials": "[default]\n", "backup-a-ca.pem": "a CA"},
			want: map[string]string{"backup-credentials": "[default]\n", "backup-a-ca.pem": "a CA"}},
		{name: "named by an extra", files: map[string]string{"backup-credentials": file("a"), "backup-a-ca.pem": ca, "backup-b-ca.pem": ca},
			conf: "credentials_file = \"" + dir + "backup-credentials\"\nca_file = \"" + dir + "Backup-A-ca.pem\"",
			want: map[string]string{"backup-credentials": file("a"), "backup-a-ca.pem": ca}, gone: []string{dir + "backup-b-ca.pem"}},
		{name: "one of two logins", files: map[string]string{"backup-credentials": file("a", "b"), "backup-a-ca.pem": ca, "backup-b-ca.pem": ca},
			stores: backupStores{{name: "a", login: login("a"), ca: []byte(ca)}},
			want:   map[string]string{"backup-credentials": file("a"), "backup-a-ca.pem": ca},
			gone:   []string{"the logins of former backup destinations in " + dir + "backup-credentials", dir + "backup-b-ca.pem"}},
		{name: "nothing to do", files: map[string]string{"backup-credentials": file("a")}, stores: backupStores{{name: "a", login: login("a")}},
			want: map[string]string{"backup-credentials": file("a")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newPreviewHost(&config.DeploymentPlan{}, "amd64", "")
			for name, text := range tc.files {
				host.files[dir+name], host.modes[dir+name] = []byte(text), 0o600
			}
			gone, err := endBackupStores(host, &storage.ResolvedPaths{Platform: "linux", TLSDir: "/etc/norca.d/tls"}, tc.stores, tc.conf)
			if err != nil || !slices.Equal(gone, tc.gone) {
				t.Errorf("removed %q, %v, want %q", gone, err, tc.gone)
			}
			got := map[string]string{}
			for path, text := range host.files {
				got[strings.TrimPrefix(path, dir)] = string(text)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("the files %q, want %q", got, tc.want)
			}
		})
	}
}

// The first line decides, and no name. The uninstall asks in the same way.
func TestLinuxBackupFiles(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		dir := filepath.Join(t.TempDir(), "it's tls")
		if err := os.MkdirAll(filepath.Join(dir, "backup-dir-ca.pem"), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{
			"backup-credentials": string(backupstore.CredentialsFile(nil)), "backup-a-ca.pem": backupCAHead + "x",
			"backup-user-ca.pem": "x\n" + backupCAHead, "backup-empty-ca.pem": "", "ca.pem": backupCAHead, "backup-credentials.before-deployer": backupCAHead, "backup-a-ca.pem.before-deployer.1": backupCAHead,
		} {
			writeTestFile(t, filepath.Join(dir, name), text)
		}
		conn := connector.NewFakeConnector()
		conn.Handler = func(cmd string) (string, error, bool) {
			out, err := shelltest.Run(t, shell, "", cmd)
			return out, err, true
		}
		paths := &storage.ResolvedPaths{Platform: "linux", TLSDir: shelltest.Path(dir)}
		got, err := writtenBackupFiles(conn, paths)
		if want := []string{"backup-credentials", "backup-a-ca.pem"}; err != nil || !slices.Equal(got, want) {
			t.Errorf("got %q, %v, want %q", got, err, want)
		}
		if got, err := writtenBackupFiles(conn, &storage.ResolvedPaths{Platform: "linux", TLSDir: "/not-there"}); err != nil || len(got) != 0 {
			t.Errorf("without the directory: %q, %v", got, err)
		}
	})
}

func TestUninstall_BackupFiles(t *testing.T) {
	linux := &storage.ResolvedPaths{Platform: "linux", TLSDir: "/etc/norca.d/tls"}
	for name, script := range map[string]string{"uninstall": linuxUninstallScript(linux, false, ""), "preview": linuxUninstallPreview(linux, false, false)} {
		if strings.Contains(strings.ReplaceAll(script, linuxBackupFiles(linux), ""), "backup-credentials") || !strings.Contains(script, linuxBackupFiles(linux)) {
			t.Errorf("%s of Linux: %s", name, script)
		}
	}
	windows := &storage.ResolvedPaths{Platform: "windows", TLSDir: `C:\norca\tls`}
	for name, script := range map[string]string{"uninstall": windowsUninstallScript(windows, false), "preview": windowsUninstallPreview(windows, false)} {
		if strings.Contains(strings.ReplaceAll(script, windowsBackupFiles(windows), ""), "backup-credentials") || !strings.Contains(script, windowsBackupFiles(windows)) {
			t.Errorf("%s of Windows: %s", name, script)
		}
	}
}

// storeCluster are the three servers and two clients of threeServersPlan, with a backup to one
// store, and each command that restarts an agent.
func storeCluster(t *testing.T) (c *readCluster, restarts func() []string) {
	t.Helper()
	c, f := newThreeServers(t, threeServersPlan+`backup:
  enabled: true
  schedule: "0 * * * *"
  destination:
    name: minio
    endpoint: http://s3.example:9000
    bucket: backups
    auth: {type: keys, access_key: AKFindMe, secret_key: SecretFindMe}
  encryption: {recipients: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]}
`)
	f.applies = true
	var mu sync.Mutex
	var all []string
	for host, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, "systemctl restart norca") {
				mu.Lock()
				all = append(all, host)
				mu.Unlock()
			}
			return "", nil, false
		})
	}
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		res := all
		all = nil
		return res
	}
}

const (
	nodeLogins  = "/etc/norca.d/tls/backup-credentials"
	loginReason = "the login of a backup store or its CA changes"
)

// The servers restart for another login, one after the other, although norca.hcl is the same. The
// same login changes nothing, and one that the plan has no longer goes after the restart.
func TestApply_BackupLogin(t *testing.T) {
	c, restarts := storeCluster(t)
	apply := func() string {
		t.Helper()
		for _, h := range c.hosts {
			h.events = nil
		}
		return c.applyKeep(t)
	}
	servers := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	out := apply()
	for host, h := range c.hosts {
		h.fresh = false
		if _, ok := h.files[nodeLogins]; ok != slices.Contains(servers, host) {
			t.Errorf("%s has the login: %t", host, ok)
		}
	}
	restarts()
	out += apply()
	if got := restarts(); len(got) != 0 {
		t.Errorf("the second apply restarts %q", got)
	}

	conf := string(c.hosts["10.0.0.2"].files["/etc/norca.d/norca.hcl"])
	c.plan.Backup.Destination.Auth.SecretKey = "NewFindMe"
	out += apply()
	if got := restarts(); !slices.Equal(slices.Sorted(slices.Values(got)), servers) {
		t.Errorf("another login restarts %q, want the servers", got)
	}
	if got := string(c.hosts["10.0.0.2"].files["/etc/norca.d/norca.hcl"]); got != conf {
		t.Error("another login changes norca.hcl")
	}
	if !strings.Contains(string(c.hosts["10.0.0.3"].files[nodeLogins]), "NewFindMe") {
		t.Error("the new login is not there")
	}

	c.plan.Backup.Destination.Auth = nil
	out += apply()
	if got := restarts(); len(got) != 3 {
		t.Errorf("without a login: %q restart", got)
	}
	for _, host := range servers {
		events := c.hosts[host].events
		restart := slices.IndexFunc(events, func(e string) bool { return strings.Contains(e, "systemctl restart norca") })
		removed := slices.IndexFunc(events, func(e string) bool { return strings.Contains(e, "rm -f '"+nodeLogins) })
		if restart < 0 || removed < restart {
			t.Errorf("%s: the restart is event %d, the removal %d", host, restart, removed)
		}
	}
	if strings.Contains(out, loginMark) {
		t.Errorf("a login is in the output:\n%s", out)
	}
	for path, entry := range filesBelow(t, filepath.Join(c.plan.BaseDir(), config.StateDirName)) {
		if strings.Contains(entry, loginMark) {
			t.Errorf("%s has a login", path)
		}
	}
}

func filesBelow(t *testing.T, dir string) map[string]string {
	t.Helper()
	res := map[string]string{}
	for path := range dirTree(t, dir) {
		if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			res[path] = string(data)
		}
	}
	return res
}

// plan names the restart and the file, and nothing of the login.
func TestPreview_BackupLogin(t *testing.T) {
	c, _ := storeCluster(t)
	c.apply(t)
	for _, n := range c.preview(t) {
		if text := fmt.Sprintf("%+v", n); strings.Contains(text, "backup") || n.Restart {
			t.Errorf("%s: a plan after the apply has %s", n.Host, text)
		}
	}
	for _, tc := range []struct {
		change func()
		reason string
	}{
		{func() { c.plan.Backup.Destination.Auth.SecretKey = "NewFindMe" }, loginReason},
		{func() { c.plan.Backup.Destination.Auth = nil }, "the configuration changes"},
	} {
		tc.change()
		for _, n := range c.preview(t) {
			text := fmt.Sprintf("%+v", n)
			server := n.Role == "master"
			if strings.Contains(text, nodeLogins) != server || n.Restart != server || server && n.Reason != tc.reason || strings.Contains(text, loginMark) {
				t.Errorf("%s: %s", n.Host, text)
			}
		}
	}
}

// backupExtra names files of the user with the names that the deployer would give them.
const backupExtra = `backup {
  enabled = true
  destination "minio" {
    bucket           = "bkt"
    ca_file          = "/etc/norca.d/tls/backup-minio-ca.pem"
    credentials_file = "/etc/norca.d/tls/backup-credentials"
  }
  encryption { recipients = ["age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"] }
}
`

// A plan without the section backup can have it in an extra. The files that it names stay.
func TestApply_BackupFilesOfAnExtra(t *testing.T) {
	c, f := newThreeServers(t, threeServersPlan)
	f.applies = true
	for i := range c.plan.Inventory.Masters {
		c.plan.Inventory.Masters[i].ServerSettings = &config.ServerSettings{Extra: backupExtra}
	}
	c.apply(t)
	c.noLongerNew()
	user := map[string]string{ // the extra names the first two, which an earlier plan wrote
		"/etc/norca.d/tls/backup-minio-ca.pem": backupCAHead + "a CA",
		nodeLogins:                             string(backupstore.CredentialsFile([]backupstore.Profile{{Name: "minio", Login: loginOfFile}})),
		"/etc/norca.d/tls/backup-old-ca.pem":   "a CA of the user",
	}
	for _, m := range c.plan.Inventory.Masters {
		for path, text := range user {
			c.hosts[m.Host].files[path] = []byte(text)
		}
	}
	for _, n := range c.preview(t) {
		if text := fmt.Sprintf("%+v", n); strings.Contains(text, "tls/backup-") {
			t.Errorf("plan: %s", text)
		}
	}
	c.applyKeep(t)
	for _, m := range c.plan.Inventory.Masters {
		for path, text := range user {
			if got := string(c.hosts[m.Host].files[path]); got != text {
				t.Errorf("%s: %s is %q", m.Host, path, got)
			}
		}
	}
}

// The agents that still run ask for the login under its old name, so it stays until all servers are
// restarted, also over an apply that stops. The next one ends that without another restart.
func TestApply_RenamedDestination(t *testing.T) {
	c, restarts := storeCluster(t)
	c.apply(t)
	c.noLongerNew()
	restarts()
	profiles := func(host string) []string { return backupstore.ProfileNames(c.hosts[host].files[nodeLogins]) }
	servers := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	c.plan.Backup.Destination.Name = "store"
	fails := true
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		if fails && strings.Contains(cmd, "systemctl restart norca") {
			return "", errors.New("the restart fails"), true
		}
		return "", nil, false
	})
	var err error
	captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
	if err == nil {
		t.Fatal("the restart did not fail")
	}
	for _, host := range servers {
		if got := profiles(host); !slices.Equal(got, []string{"store", "minio"}) {
			t.Errorf("%s after the stop: the profiles %q", host, got)
		}
	}
	fails = false
	restarts()
	out := c.applyKeep(t)
	for _, host := range servers {
		if got := profiles(host); !slices.Equal(got, []string{"store"}) {
			t.Errorf("%s at the end: the profiles %q", host, got)
		}
		if want := "[" + host + "] removed: the logins of former backup destinations in " + nodeLogins; !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	restarts()
	if out := c.applyKeep(t); strings.Contains(out, "removed: ") || len(restarts()) != 0 {
		t.Errorf("one more apply changes something:\n%s", out)
	}
}

// The logins of an apply that stopped before its last step go, and no agent restarts for that. The
// plan says it before.
func TestApply_FormerLogin(t *testing.T) {
	c, restarts := storeCluster(t)
	c.apply(t)
	c.noLongerNew()
	restarts()
	h := c.hosts["10.0.0.1"]
	good := string(h.files[nodeLogins])
	h.files[nodeLogins] = append(h.files[nodeLogins], "\n"+(backupstore.Profile{Name: "old", Login: loginOfFile}).Section()...)
	for _, n := range c.preview(t) {
		text := fmt.Sprintf("%+v", n)
		if strings.Contains(text, nodeLogins) != (n.Host == "10.0.0.1") || n.Restart || strings.Contains(text, loginMark) {
			t.Errorf("%s: %s", n.Host, text)
		}
	}
	c.applyKeep(t)
	if string(h.files[nodeLogins]) != good {
		t.Errorf("the file has the profiles %q", backupstore.ProfileNames(h.files[nodeLogins]))
	}
	if got := restarts(); len(got) != 0 {
		t.Errorf("%q restart", got)
	}
}

// A client that was a server before keeps no login. A file of somebody else stays.
func TestApply_LoginOnClient(t *testing.T) {
	c, _ := storeCluster(t)
	c.apply(t)
	c.noLongerNew()
	const ca = "/etc/norca.d/tls/backup-minio-ca.pem"
	client := c.hosts[c.plan.Inventory.Clients[0].Host]
	client.files[nodeLogins], client.files[ca] = slices.Clone(c.hosts["10.0.0.1"].files[nodeLogins]), []byte("of the user")
	planned := false
	for _, n := range c.preview(t) {
		planned = planned || strings.Contains(fmt.Sprintf("%+v", n), nodeLogins)
	}
	out := c.applyKeep(t)
	if _, there := client.files[nodeLogins]; there || !planned || !strings.Contains(out, "removed: "+nodeLogins) {
		t.Errorf("the login is there: %t, in the plan: %t\n%s", there, planned, out)
	}
	if string(client.files[ca]) != "of the user" {
		t.Error("the file of the user is gone")
	}
}

// Nothing of a user is overwritten without a copy. The plan says it, the apply names both files, and the
// next one does nothing more.
func TestApply_FilesOfTheUser(t *testing.T) {
	c, _ := storeCluster(t)
	c.apply(t)
	c.noLongerNew()
	const (
		ca     = "/etc/norca.d/tls/backup-minio-ca.pem"
		aside  = nodeLogins + ".before-deployer"
		logins = "[old]\naws_access_key_id = AFFindMe\naws_secret_access_key = File/FindMe\n"
	)
	pem, _ := testCA(t, func(*x509.Certificate) {})
	writeFiles(t, c.plan.ResolveLocalPath("."), map[string]string{"s3.pem": pem})
	c.plan.Backup.Destination.CAFile = "s3.pem"
	set := func(host, path, text string, mode os.FileMode) {
		c.hosts[host].files[path], c.hosts[host].modes[path] = []byte(text), mode
	}
	set("10.0.0.1", nodeLogins, logins, 0o644)
	set("10.0.0.1", ca, pem, 0o644) // the same, as after an import
	set("10.0.0.2", nodeLogins, logins, 0o644)
	set("10.0.0.2", aside, "another one", 0o600)
	set("10.0.0.2", ca, "another CA", 0o640)
	set("10.0.0.3", nodeLogins, logins, 0o644)
	set("10.0.0.3", aside, logins, 0o644) // of an apply that stopped behind the copy
	want := map[string][]string{
		"10.0.0.1": {nodeLogins + " to " + aside},
		"10.0.0.2": {nodeLogins + " to " + aside + ".1", ca + " to " + ca + ".before-deployer"},
		"10.0.0.3": {nodeLogins + " to " + aside},
	}
	planned := map[string]string{}
	for _, n := range c.preview(t) {
		planned[n.Host] = fmt.Sprintf("%+v", n)
	}
	out := c.applyKeep(t)
	for host, moves := range want {
		for _, move := range moves {
			if text := "a file that norca-deployer did not write goes from " + move; !strings.Contains(planned[host], text) || !strings.Contains(out, "["+host+"] "+text) {
				t.Errorf("%s: %q is not in the plan or not in the output:\n%s\n%s", host, text, planned[host], out)
			}
		}
		if got := strings.Count(planned[host], "did not write goes from"); got != len(moves) {
			t.Errorf("%s: the plan has %d files", host, got)
		}
		h := c.hosts[host]
		if got := backupstore.ProfileNames(h.files[nodeLogins]); !slices.Equal(got, []string{"minio"}) {
			t.Errorf("%s has the profiles %q", host, got)
		}
		if string(h.files[ca]) != backupCAHead+pem {
			t.Errorf("%s has another CA", host)
		}
		at := strings.Fields(moves[0])[2]
		if string(h.files[at]) != logins || h.modes[at] != 0o600 {
			t.Errorf("%s: %s is not the file of the user with the mode 0600, but with %o", host, at, h.modes[at])
		}
	}
	h := c.hosts["10.0.0.2"]
	if string(h.files[aside]) != "another one" || string(h.files[ca+".before-deployer"]) != "another CA" || h.modes[ca+".before-deployer"] != 0o640 {
		t.Error("a file of the user on 10.0.0.2 is another one")
	}
	if strings.Contains(out+fmt.Sprint(planned), loginMark) {
		t.Error("a login is shown")
	}
	if out := c.applyKeep(t); strings.Contains(out, "did not write") {
		t.Errorf("one more apply moves a file:\n%s", out)
	}
}

// The agent has the CA already, so the mark alone is no reason for a restart.
func TestSyncBackupStores_OnlyTheMark(t *testing.T) {
	conn := connector.NewFakeConnector()
	paths := &storage.ResolvedPaths{Platform: "linux", TLSDir: "/t"}
	conn.Files["/t/backup-a-ca.pem"] = []byte("a CA\n")
	stores := backupStores{{name: "a", ca: []byte(backupCAHead + "a CA")}}
	changed, err := syncBackupStores(conn, paths, stores, func(text string) { t.Error(text) })
	if err != nil || changed || string(conn.Files["/t/backup-a-ca.pem"]) != string(stores[0].ca) {
		t.Errorf("changed %t, %v, the file is %q", changed, err, conn.Files["/t/backup-a-ca.pem"])
	}
}

func TestPutAside_Linux(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		dir := filepath.Join(t.TempDir(), "it's tls")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		from, to := filepath.Join(dir, "a"), filepath.Join(dir, "a.before-deployer")
		writeTestFile(t, from, "the first")
		run := func() {
			t.Helper()
			if out, err := shelltest.Run(t, shell, "", putAsideLinux(shelltest.Path(from), shelltest.Path(to), true)); err != nil || out != "" {
				t.Fatalf("%v: %s", err, out)
			}
		}
		run()
		for path, want := range map[string]string{from: "the first", to: "the first"} { // no moment without the file
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Errorf("%s: %q, %v", path, got, err)
			}
		}
		writeTestFile(t, from, "the second")
		run()
		if got, err := os.ReadFile(to); err != nil || string(got) != "the first" {
			t.Errorf("a file that is there is written again: %q, %v", got, err)
		}
	})
}
