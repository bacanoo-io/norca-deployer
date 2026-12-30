// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

var foundLogin = backupstore.Login{AccessKey: "AKmarker-1", SecretKey: "marker-2+/", SessionToken: ""}

// backupServer is a server with destinations of its backups, whose settings are lines.
func backupServer(name string, destinations map[string]string) Node {
	var b strings.Builder
	b.WriteString("server {\n enabled = true\n bootstrap_expect = 1\n backup {\n  enabled = true\n  schedule = \"@daily\"\n  require_approval = true\n")
	for _, d := range slices.Sorted(maps.Keys(destinations)) {
		fmt.Fprintf(&b, "  destination %q {\n   type = \"s3\"\n   bucket = \"bkt\"\n%s\n  }\n", d, destinations[d])
	}
	b.WriteString("  encryption { recipients = [\"age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p\"] }\n }\n}\n")
	return aNode(name, RoleServer, "10.0.0.1"+name[1:], b.String())
}

const keysInConfig = "access_key = \"AKmarker-1\"\nsecret_key = \"marker-2+/\""

// Each place of a login on a server, and what is said when it is not read.
func TestMachine_BackupStores(t *testing.T) {
	const file = "[default]\naws_access_key_id = x\naws_secret_access_key = y\n[p]\naws_access_key_id = AKmarker-1\naws_secret_access_key = marker-2+/\n"
	for _, tc := range []struct {
		name     string
		config   string
		env      []string
		environ  string
		files    map[string]string
		windows  bool
		want     *backupstore.Login
		problem  string // what it has
		ca, note string
	}{
		{name: "in the configuration", config: keysInConfig + "\ncredentials_file = \"/etc/aws\"", want: &foundLogin},
		{name: "in a file", config: "credentials_file = \"/etc/aws\"\nprofile = \"p\"", files: map[string]string{"/etc/aws": file}, want: &foundLogin},
		{name: "in a file below the directory of the agent", config: "credentials_file = \"aws\"\nprofile = \"p\"", files: map[string]string{"/aws": file}, want: &foundLogin},
		{name: "no file", config: "credentials_file = \"/etc/aws\"", problem: "the credentials file /etc/aws: "},
		{name: "no profile", config: "credentials_file = \"/etc/aws\"\nprofile = \"q\"", files: map[string]string{"/etc/aws": file}, problem: "it does not have the profile"},
		{name: "in the variables", env: []string{"AWS_ACCESS_KEY_ID", "AWS_REGION", "AWS_SECRET_ACCESS_KEY"},
			environ: "AWS_ACCESS_KEY_ID=AKmarker-1\nAWS_SECRET_ACCESS_KEY=marker-2+/\nnorca-end\n", want: &foundLogin},
		{name: "in the variables of Windows", windows: true, env: []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"},
			environ: "AWS_ACCESS_KEY_ID=a\r\nAWS_SECRET_ACCESS_KEY=b=c\r\nAWS_SESSION_TOKEN=marker-3\r\nnorca-end\r\n", want: &backupstore.Login{AccessKey: "a", SecretKey: "b=c", SessionToken: "marker-3"}},
		{name: "a cut answer", env: []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"}, environ: "AWS_ACCESS_KEY_ID=marker-1\n", problem: "the answer of the machine has no end"},
		{name: "an empty variable", env: []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"}, environ: "AWS_ACCESS_KEY_ID=marker-1\nnorca-end\n", problem: "the secret key is empty"},
		{name: "other variables", env: []string{"AWS_REGION", "AWS_ROLE_ARN"}, problem: "the service has AWS_ROLE_ARN, and"},
		{name: "a usual file", config: "profile = \"p\"", problem: "a profile of the usual credentials file"},
		{name: "a line break", config: "access_key = \"marker-1\"\nsecret_key = \"a\\nb\"", problem: "the secret key has a line break"},
		{name: "nothing", env: []string{"AWS_REGION", "AWS_EC2_METADATA_DISABLED", "NORCA_TOKEN_FILE"}},
		{name: "a CA", config: "ca_file = \"/etc/ca.pem\"", files: map[string]string{"/etc/ca.pem": "PEM"}, ca: "PEM"},
		{name: "no CA", config: "ca_file = \"/etc/ca.pem\"", note: "the CA of the backup destination far was not read on s1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := backupServer("s1", map[string]string{"far": tc.config})
			tree, err := ParseAgentConfig(n.Config)
			if err != nil {
				t.Fatal(err)
			}
			conn := connector.NewFakeConnector()
			for name, data := range tc.files {
				conn.Files[name] = []byte(data)
			}
			conn.Handler = func(string) (string, error, bool) { return tc.environ, nil, true }
			n.Service.Env, n.Service.pid = tc.env, "77"
			m := &machine{Node: n, conn: conn, tree: tree, windows: tc.windows}
			m.backupStores()
			got := m.BackupStores["far"]
			if got == nil {
				t.Fatal("the destination is missing")
			}
			if (got.Login == nil) != (tc.want == nil) || tc.want != nil && *got.Login != *tc.want {
				t.Errorf("another login, or none: %q", got.problem)
			}
			if (got.problem == "") != (tc.problem == "") || !strings.Contains(got.problem, tc.problem) || strings.Contains(got.problem, "marker") {
				t.Errorf("the problem is %q, want %q", got.problem, tc.problem)
			}
			if notes := strings.Join(m.notes, "\n"); got.CA != tc.ca || (notes == "") != (tc.note == "") || !strings.Contains(notes, tc.note) {
				t.Errorf("the CA is %q, notes %q", got.CA, notes)
			}
			if tc.environ == "" && len(conn.Commands) > 0 {
				t.Errorf("it asked %q", conn.Commands)
			}
			if s := fmt.Sprintf("%v %+v %#v", m.BackupStores, *got, *got); strings.Contains(s, "marker") {
				t.Errorf("it is shown: %s", s)
			}
		})
	}

	// The error of a command can have its output.
	m := &machine{Service: Service{pid: "77"}, conn: connector.NewFakeConnector()}
	m.conn.(*connector.FakeConnector).Handler = func(string) (string, error, bool) { return "", errors.New("exit status 1 (output: marker)"), true }
	if _, err := m.envLogin(); err == nil || strings.Contains(err.Error(), "marker") {
		t.Errorf("got %v", err)
	}

	// Backups that are off, a client, and a directory need no login.
	for name, text := range map[string]string{
		"off":       "server {\n enabled = true\n backup {\n enabled = false\n destination \"far\" { type = \"s3\" }\n }\n}\n",
		"client":    "server {\n enabled = false\n backup {\n enabled = true\n destination \"far\" { type = \"s3\" }\n }\n}\n",
		"directory": "server {\n enabled = true\n backup {\n enabled = true\n destination \"far\" {\n type = \"directory\"\n path = \"/srv\"\n }\n }\n}\n",
	} {
		n := aNode("s1", RoleServer, "10.0.0.11", text)
		if readStores(t, &n, nil); len(n.BackupStores) != 0 {
			t.Errorf("%s: %v", name, n.BackupStores)
		}
	}
}

// The question for the variables of the process, as a shell of Linux runs it.
func TestEnvLoginLinux(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "77", "environ"), "HOME=/\x00AWS_ACCESS_KEY_ID=a\x00MY_AWS_ACCESS_KEY_ID=x\x00AWS_SECRET_ACCESS_KEY=b=c d\x00AWS_SESSION_TOKEN=\x00AWS_REGION=eu\x00")
		question := strings.ReplaceAll(fmt.Sprintf(envLoginLinux, "77"), "/proc/", shelltest.Path(dir)+"/")
		out, err := shelltest.Run(t, shell, shelltest.Commands(t, nil), question)
		if want := "AWS_ACCESS_KEY_ID=a\nAWS_SECRET_ACCESS_KEY=b=c d\nAWS_SESSION_TOKEN=\nnorca-end\n"; err != nil || out != want {
			t.Errorf("got %q, %v, want %q", out, err, want)
		}
	})
}

// The plan gets a login that all servers have, and none when they differ.
func TestMap_BackupLogin(t *testing.T) {
	other := strings.Replace(keysInConfig, "marker-2", "marker-9", 1)
	for _, tc := range []struct {
		name    string
		configs []string // of the destination on each server
		dest    string
		auth    bool
		problem string
	}{
		{name: "one", configs: []string{keysInConfig, keysInConfig}, auth: true},
		{name: "in two forms", configs: []string{keysInConfig, "credentials_file = \"/etc/aws\"", keysInConfig}, auth: true},
		{name: "two", configs: []string{keysInConfig, keysInConfig, other}, problem: "the servers have different logins"},
		{name: "one without", configs: []string{keysInConfig, ""}, problem: "the servers have different logins"},
		{name: "one not read", configs: []string{keysInConfig, "credentials_file = \"/gone\""}, problem: "it was not read on s2, because the credentials file /gone: "},
		{name: "a profile not read", configs: []string{keysInConfig, "credentials_file = \"/etc/aws\"\nprofile = \"q\""}, problem: "it was not read on s2, because the credentials file /etc/aws: "},
		{name: "none", configs: []string{"", ""}},
		{name: "a name that no file can have", dest: "to s3", configs: []string{keysInConfig}, problem: "the name of the destination cannot be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := tc.dest
			if dest == "" {
				dest = "far.away"
			}
			var nodes []Node
			for i, text := range tc.configs {
				n := backupServer(fmt.Sprintf("s%d", i+1), map[string]string{dest: text})
				readStores(t, &n, map[string]string{"/etc/aws": "[default]\naws_access_key_id = AKmarker-1\naws_secret_access_key = marker-2+/\n"})
				nodes = append(nodes, n)
			}
			c := &Cluster{Region: "eu", Nodes: nodes}
			p, rest, err := Map(c)
			if err != nil {
				t.Fatal(err)
			}
			d := p.Backup.Destination
			if d.Name != dest || (d.Auth != nil) != tc.auth || tc.auth && (d.Auth.Type != config.BackupAuthKeys || d.Auth.AccessKey != foundLogin.AccessKey || d.Auth.SecretKey != foundLogin.SecretKey) {
				t.Errorf("%s has a login: %t", d.Name, d.Auth != nil)
			}
			left := 0
			for _, r := range rest {
				if strings.HasPrefix(r.Key, "server.backup.") {
					left++
				}
				if strings.Contains(r.String(), "marker") {
					t.Errorf("it is shown: %s", r)
				}
			}
			if asked := strings.Join(tc.configs, "") != ""; (left > 0) != (asked && !tc.auth) {
				t.Errorf("%d keys of the backup are in the rest: %s", left, restOf(rest))
			}
			w := &writer{cluster: c, plan: p, rest: rest, res: &Written{}}
			there, problems := w.backupLogins()
			if (len(there) == 1) != tc.auth || !strings.HasPrefix(problems[dest], tc.problem) || (tc.problem == "") != (len(problems) == 0) {
				t.Errorf("the plan has the login of %q, and the problems are %q", there, problems)
			}
			if text := w.report(); strings.Contains(text, "marker") || strings.Contains(text, "The plan does not have the login of the backup") != (tc.problem != "") {
				t.Errorf("the report:\n%s", text)
			}
		})
	}
}

// A block that has to go into an extra has no place for the login, and the report says so.
func TestMap_BackupLoginInExtra(t *testing.T) {
	n := backupServer("s1", map[string]string{"far": keysInConfig})
	n.Config[0].Data = []byte(strings.Replace(string(n.Config[0].Data), "schedule =", "new_setting = true\n  schedule =", 1))
	readStores(t, &n, nil)
	c := &Cluster{Region: "eu", Nodes: []Node{n}}
	p, rest, err := Map(c)
	if err != nil {
		t.Fatal(err)
	}
	w := &writer{cluster: c, plan: p, rest: rest, res: &Written{}}
	if _, problems := w.backupLogins(); p.Backup != nil || !strings.Contains(problems["far"], "is in an `extra`") {
		t.Errorf("backup %v, problems %q", p.Backup, problems)
	}

	n.BackupStores["far"] = &BackupStore{inEnv: true, problem: "not read"}
	if _, problems := (&writer{cluster: &Cluster{Nodes: []Node{n}}, plan: p}).backupLogins(); !strings.Contains(problems["far"], "is in an `extra`") {
		t.Errorf("variables that were not read: problems %q", problems)
	}
}

// An extra names a credentials file as before, and no apply deletes that. So the backups go on
// with a login that the plan cannot have.
func TestMap_CredentialsFileInExtra(t *testing.T) {
	const files = "[p]\naws_access_key_id = AKmarker-1\naws_secret_access_key = marker-2+/\n[q]\naws_access_key_id = AKmarker-3\naws_secret_access_key = marker-4\n[r]\nrole_arn = x\n"
	for name, tc := range map[string]struct {
		setting  string // of the block
		profiles []string
	}{
		"an unknown setting": {"new_setting = true", []string{"p"}},
		"two logins":         {"", []string{"p", "q"}},
		"a role":             {"", []string{"r", "r"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Cluster{Region: "eu"}
			for i, profile := range tc.profiles {
				n := backupServer(fmt.Sprintf("s%d", i+1), map[string]string{"far": "credentials_file = \"/etc/aws\"\nprofile = \"" + profile + "\""})
				n.Config[0].Data = []byte(strings.Replace(string(n.Config[0].Data), "schedule =", tc.setting+"\n  schedule =", 1))
				readStores(t, &n, map[string]string{"/etc/aws": files})
				c.Nodes = append(c.Nodes, n)
			}
			p, rest, err := Map(c)
			if err != nil {
				t.Fatal(err)
			}
			w := &writer{cluster: c, plan: p, rest: rest, res: &Written{}}
			if there, problems := w.backupLogins(); p.Backup != nil || len(there)+len(problems) != 0 {
				t.Errorf("logins %q, problems %q, backup %v", there, problems, p.Backup)
			}
			for i, profile := range tc.profiles {
				extra := p.Inventory.Masters[i].ServerSettings.Extra
				if !strings.Contains(extra, "credentials_file = \"/etc/aws\"") || !strings.Contains(extra, "profile = \""+profile+"\"") {
					t.Errorf("the extra of the server %d is\n%s", i+1, extra)
				}
			}
			if text := w.report(); strings.Contains(text, "marker") || strings.Contains(text, "The plan does not have the login of the backup") {
				t.Errorf("the report:\n%s", text)
			}
		})
	}
}

// The plan has one CA for a destination, and none when the servers have different ones.
func TestCluster_PlanStoresCA(t *testing.T) {
	c := &Cluster{}
	for _, ca := range []string{"one", "one"} {
		c.Nodes = append(c.Nodes, Node{Role: RoleServer, BackupStores: map[string]*BackupStore{"far": {CA: ca}}})
	}
	if s := c.planStores()["far"]; s.ca != "one" {
		t.Errorf("got %q", s.ca)
	}
	c.Nodes[1].BackupStores["far"].CA = "two"
	if s := c.planStores()["far"]; s.ca != "" {
		t.Errorf("got %q for two CAs", s.ca)
	}
}

// The logins of two destinations and the CA of one are in the new directory. No file has a login
// in clear, and an apply of the plan writes the same configuration and the same logins again.
func TestWrite_BackupLogin(t *testing.T) {
	ca := string(testCA(t).CertPEM)
	const env = "AWS_ACCESS_KEY_ID=AKmarker-env\nAWS_SECRET_ACCESS_KEY=marker-env\nAWS_SESSION_TOKEN=marker-token\nnorca-end\n"
	text := map[string]string{
		"far":  "endpoint = \"https://s3.example\"\nregion = \"r1\"\nprefix = \"p\"\nforce_path_style = true\nsse = \"aws:kms\"\nkms_key = \"k\"\nprune = false\nca_file = \"/etc/s3.pem\"\n" + keysInConfig,
		"near": "",
	}
	var nodes []Node
	for i := range 2 {
		n := backupServer(fmt.Sprintf("s%d", i+1), text)
		tree, err := ParseAgentConfig(n.Config)
		if err != nil {
			t.Fatal(err)
		}
		conn := connector.NewFakeConnector()
		conn.Files["/etc/s3.pem"] = []byte(ca)
		conn.Handler = func(string) (string, error, bool) { return env, nil, true }
		n.Service.Env = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"}
		m := &machine{Node: n, conn: conn, tree: tree}
		m.backupStores()
		nodes = append(nodes, m.Node)
	}
	o := WriteOptions{Dir: filepath.Join(t.TempDir(), "cluster"), Vault: testVault(t)}
	if _, err := Write(&Cluster{Region: "eu", Nodes: nodes, Connection: config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHAgent: true}}, o); err != nil {
		t.Fatal(err)
	}
	files := filesOf(t, o.Dir)
	for name, data := range files {
		if strings.Contains(data, "marker") {
			t.Errorf("%s has a login", name)
		}
	}
	if strings.Contains(files["IMPORT.md"], "ca_file") {
		t.Errorf("the report says that the CA goes:\n%s", files["IMPORT.md"])
	}
	if files["certs/backup-far-ca.pem"] != ca {
		t.Error("the CA of the store is not there")
	}
	for _, want := range []string{"The plan also has the login of the backups, encrypted with the same key: far, near.", "The backups do not need `AWS_ACCESS_KEY_ID`"} {
		if !strings.Contains(files[ReportFile], want) {
			t.Errorf("the report lacks %q:\n%s", want, files[ReportFile])
		}
	}

	p, err := config.LoadFromFile(filepath.Join(o.Dir, PlanFile))
	if err != nil {
		t.Fatalf("%v\n%s", err, files[PlanFile])
	}
	logins := map[string]backupstore.Login{}
	for _, d := range p.Backup.AllDestinations() {
		var got backupstore.Login
		for from, into := range map[string]*string{d.Auth.AccessKey: &got.AccessKey, d.Auth.SecretKey: &got.SecretKey, d.Auth.SessionToken: &got.SessionToken} {
			if from == "" {
				continue
			}
			if !strings.HasPrefix(from, "!enc:") {
				t.Errorf("a value of %s is in clear", d.Name)
			}
			if *into, err = o.Vault.ResolveSecret(from); err != nil {
				t.Fatal(err)
			}
		}
		logins[d.Name] = got
	}
	if want := map[string]backupstore.Login{"far": foundLogin, "near": {AccessKey: "AKmarker-env", SecretKey: "marker-env", SessionToken: "marker-token"}}; !maps.Equal(logins, want) {
		t.Error("the plan has other logins")
	}
	if far := p.Backup.AllDestinations()[0]; far.CAFile != "certs/backup-far-ca.pem" || far.Region != "r1" || far.Prefix != "p" || !far.ForcePathStyle || far.SSE != "aws:kms" || far.KMSKey != "k" || far.Prune == nil || *far.Prune {
		t.Errorf("another destination: %+v", far)
	}

	// What an apply wrote comes back too.
	for i := range p.Backup.Destinations {
		a, l := p.Backup.Destinations[i].Auth, logins[p.Backup.Destinations[i].Name]
		a.AccessKey, a.SecretKey, a.SessionToken = l.AccessKey, l.SecretKey, l.SessionToken
	}
	again := clusterOf(t, p)
	second, rest, err := Map(again)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rest {
		if strings.HasPrefix(r.Key, "server.backup.") {
			t.Errorf("the second import has %s", r)
		}
	}
	if a, b := fmt.Sprint(storeFiles(p, "/t")), fmt.Sprint(storeFiles(second, "/t")); a != b {
		t.Error("the second import has other logins")
	}
}

// The login comes over the connection to the machine, from the variables of the process on one
// server and from a file on the other. No path of a command has it.
func TestRead_BackupLogin(t *testing.T) {
	c := startCluster(t, 2, 0)
	const backup = "bootstrap_expect = 2\n backup {\n enabled = true\n destination \"far\" {\n type = \"s3\"\n bucket = \"bkt\"\n %s\n }\n encryption { recipients = [\"age1\"] }\n }\n"
	add := func(h *fakeNode, line string) {
		const file = "/etc/norca.d/norca.hcl"
		h.files[file] = strings.Replace(h.files[file], "bootstrap_expect = 1", fmt.Sprintf(backup, line), 1)
	}
	add(c.nodes[0], "")
	c.nodes[0].login = "AWS_ACCESS_KEY_ID=AKmarker-1\nAWS_SECRET_ACCESS_KEY=marker-2+/\n"
	add(c.nodes[1], "credentials_file = \"/etc/aws\"")
	c.nodes[1].files["/etc/aws"] = "[default]\naws_access_key_id = AKmarker-1\naws_secret_access_key = marker-2+/\n"
	got := readCluster(t, c, c.options())
	for _, name := range []string{"server-1", "server-2"} {
		n := nodeNamed(t, got, name)
		if s := n.BackupStores["far"]; n.Error != "" || s == nil || s.Login == nil || *s.Login != foundLogin {
			t.Errorf("%s: %q, or no login", name, n.Error)
		}
	}
	if s := got.planStores()["far"]; s == nil || s.login == nil || !s.inEnv || s.inConfig {
		t.Errorf("the two servers do not have one login")
	}
	for _, h := range c.nodes {
		if s := strings.Join(h.commands, "\n"); strings.Contains(s, "marker") {
			t.Errorf("a command has the login: %s", s)
		}
	}
}
