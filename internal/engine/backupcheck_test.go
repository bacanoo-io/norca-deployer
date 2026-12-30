// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const emptyList = `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><KeyCount>0</KeyCount></ListBucketResult>`

func storeFault(code string) string {
	return "<Error><Code>" + code + "</Code><Message>SecretFindMe</Message><AWSAccessKeyId>AKFindMe</AWSAccessKeyId></Error>"
}

// testStore is an S3 store that the nodes of a test reach. It fails the test for everything but a
// read.
type testStore struct {
	srv *httptest.Server

	mu     sync.Mutex
	status int
	body   string
	fault  error    // of the connection
	asked  []string // address of each request
	dialed map[string]int
}

func newTestStore(t *testing.T, secure bool) *testStore {
	t.Helper()
	s := &testStore{status: 200, body: emptyList, dialed: map[string]int{}}
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			t.Errorf("the check sends %s %s, which can change something", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") == "" {
			t.Error("a request without a signature")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.asked = append(s.asked, r.URL.String())
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, s.body)
	}))
	s.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	if secure {
		s.srv.StartTLS()
	} else {
		s.srv.Start()
	}
	t.Cleanup(s.srv.Close)
	return s
}

func (s *testStore) answers(status int, body string, fault error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body, s.fault, s.asked, s.dialed = status, body, fault, nil, map[string]int{}
}

// asks are the requests and the nodes that connected since the last answers.
func (s *testStore) asks() (requests []string, nodes map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked, s.dialed
}

// from is the way of a node to the store.
func (s *testStore) from(host string) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, _ string) (net.Conn, error) {
		s.mu.Lock()
		s.dialed[host]++
		fault := s.fault
		s.mu.Unlock()
		if fault != nil {
			return nil, fault
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", s.srv.Listener.Addr().String())
	}
}

// dialHost is a node that opens connections.
type dialHost struct {
	connector.Connector
	dial func(context.Context, string) (net.Conn, error)
}

func (h dialHost) DialFromNode(ctx context.Context, address string) (net.Conn, error) {
	return h.dial(ctx, address)
}

func applyOnce(t *testing.T, r *Runner) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() { err = r.Apply(t.Context()) })
	return out, err
}

// The check of an apply and of a plan, before the first apply and after it.
func TestBackupStoreCheck(t *testing.T) {
	c, _ := storeCluster(t)
	store := newTestStore(t, false)
	runner := func() *Runner {
		r := c.runner()
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
			return dialHost{c.hosts[n.Host], store.from(n.Host)}, nil
		}
		return r
	}
	plan := func() string {
		t.Helper()
		var p Preview
		var err error
		r := runner()
		if out := captureStdout(t, func() { p, err = r.Preview(t.Context(), "") }); err != nil || out != "" {
			t.Fatalf("%v, printed %q", err, out)
		}
		if strings.Contains(fmt.Sprintf("%+v", p), loginMark) {
			t.Error("a part of the login is in the plan")
		}
		n := r.Notes()
		text := strings.Join(n.Warnings, "\n")
		for _, refusal := range n.Refusals {
			text += "\n" + refusal.Reason
		}
		return text
	}
	written := func() int {
		n := 0
		for _, h := range c.hosts {
			n += h.writes
		}
		return n
	}
	const (
		where = `node [10.0.0.1], [10.0.0.2], [10.0.0.3]: backup destination "minio": the store s3.example:9000: `
		only  = `. The server has this destination already, so an apply goes on`
	)
	down := errors.New("connection refused")
	for _, tc := range []struct {
		name   string
		status int
		body   string
		fault  error
		want   string
	}{
		{"no connection", 0, "", down, where + "no connection: connection refused"},
		{"no bucket", 404, storeFault("NoSuchBucket"), nil, where + `the bucket "backups" does not exist there`},
		{"another key", 403, storeFault("InvalidAccessKeyId"), nil, where + "it does not take the login (InvalidAccessKeyId, status 403)"},
		{"another secret", 403, storeFault("SignatureDoesNotMatch"), nil, where + "it does not take the login (SignatureDoesNotMatch, status 403)"},
	} {
		store.answers(tc.status, tc.body, tc.fault)
		out, err := applyOnce(t, runner())
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was changed") || written() != 0 {
			t.Errorf("%s: apply gave %v and wrote %d times", tc.name, err, written())
		}
		text := plan()
		if !strings.Contains(text, tc.want) {
			t.Errorf("%s: the plan lacks the fault: %s", tc.name, text)
		}
		if err != nil && strings.Contains(out+err.Error()+text, loginMark) {
			t.Errorf("%s: a part of the login is shown", tc.name)
		}
	}

	// A login that may not list can be good for writing.
	store.answers(403, storeFault("AccessDenied"), nil)
	out, err := applyOnce(t, runner())
	if err != nil || strings.Count(out, "the login is wrong, or it may not list the bucket") != 3 {
		t.Fatalf("a login that may not list: %v\n%s", err, out)
	}
	for _, h := range c.hosts {
		h.fresh = false
	}

	// The store is down, and the backups are as before: only a warning.
	store.answers(0, "", down)
	c.plan.Metadata.Datacenter = "dc9"
	if text := plan(); !strings.Contains(text, only) || strings.Contains(text, "nothing was changed") {
		t.Errorf("the plan of another change: %s", text)
	}
	out, err = applyOnce(t, runner())
	if err != nil || strings.Count(out, only) != 3 {
		t.Errorf("another change with a store that is down: %v\n%s", err, out)
	}

	// Another login, bucket, or a new server counts again.
	d := &c.plan.Backup.Destination
	for _, tc := range []struct {
		name         string
		change, back func()
		want         string
	}{
		{"another login", func() { d.Auth.SecretKey = "NewFindMe" }, func() { d.Auth.SecretKey = "SecretFindMe" }, "node [10.0.0.1], [10.0.0.2], [10.0.0.3]: "},
		{"another bucket", func() { d.Bucket = "new" }, func() { d.Bucket = "backups" }, "node [10.0.0.1], [10.0.0.2], [10.0.0.3]: "},
		{"a new server", func() { delete(c.hosts["10.0.0.2"].files, "/etc/norca.d/norca.hcl") }, func() {}, "node [10.0.0.2]: "},
	} {
		tc.change()
		if out, err := applyOnce(t, runner()); err == nil || !strings.Contains(err.Error(), "\n - "+tc.want) || strings.Contains(out+err.Error(), loginMark) {
			t.Errorf("%s: %v", tc.name, err)
		}
		tc.back()
	}

	// All is well: one request from each server, and none from a client.
	store.answers(200, emptyList, nil)
	if out, err := applyOnce(t, runner()); err != nil || strings.Contains(out, "backup destination") {
		t.Errorf("a store that answers: %v\n%s", err, out)
	}
	requests, nodes := store.asks()
	if len(requests) != 3 || len(nodes) != 3 || nodes["10.0.0.4"]+nodes["10.0.0.5"] != 0 {
		t.Errorf("requests %q from %v", requests, nodes)
	}
	if want := "/backups/?list-type=2&max-keys=1&prefix=norca%2Feu%2F"; len(requests) == 0 || requests[0] != want {
		t.Errorf("requests %q, want %q", requests, want)
	}

	// The daemon compares the nodes often, and leaves the store alone.
	store.answers(404, storeFault("NoSuchBucket"), nil)
	often := runner()
	often.check, often.backupStores = &nodeCheckRun{}, backupStores{{name: "minio", login: &loginOfKeys}}
	first := &c.plan.Inventory.Masters[0]
	servers := []*target{{node: first, paths: storage.ResolveNodePaths(first, c.plan), conn: dialHost{c.hosts["10.0.0.1"], store.from("10.0.0.1")}}}
	if err := often.checkBackupStores(t.Context(), servers); err != nil {
		t.Errorf("a check of the daemon: %v", err)
	}
	if requests, _ := store.asks(); len(requests) != 0 {
		t.Errorf("a check of the daemon sent %q", requests)
	}

	// The end of the run is no fault of the store.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	stopped := runner()
	stopped.backupStores = backupStores{{name: "minio", login: &loginOfKeys}}
	if err := stopped.checkBackupStores(ended, servers); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "s3.example") {
		t.Errorf("an interrupted run: %v", err)
	}

	// A limited run asks from its servers only.
	store.answers(200, emptyList, nil)
	r := runner()
	r.Selection = selected(t, c.plan, "s2")
	if _, err := applyOnce(t, r); err != nil {
		t.Error(err)
	}
	if _, nodes := store.asks(); len(nodes) != 1 || nodes["10.0.0.2"] != 1 {
		t.Errorf("a run for one server asked from %v", nodes)
	}
}

// What the check says of a destination, one server at a time.
func TestCheckStore(t *testing.T) {
	plain, secure := newTestStore(t, false), newTestStore(t, true)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.srv.Certificate().Raw})
	other, _ := testCA(t, func(*x509.Certificate) {})
	refused := func(context.Context, string) (net.Conn, error) { return nil, connector.ErrNoForwarding }
	nobody := func(context.Context, string) (net.Conn, error) { return nil, errors.New("nobody is there") }
	login := &loginOfKeys
	s3 := func(endpoint string) config.BackupDestinationConfig {
		return config.BackupDestinationConfig{Name: "a", Endpoint: endpoint, Bucket: "b"}
	}
	for _, tc := range []struct {
		name     string
		platform string
		d        config.BackupDestinationConfig
		s        backupStore
		dial     func(context.Context, string) (net.Conn, error)
		files    map[string]string
		proxy    bool
		want     string // "" for nothing
		warns    bool
	}{
		{name: "a list", d: s3("http://store"), s: backupStore{login: login}, dial: plain.from("a")},
		{name: "no login here", d: s3("http://store"), dial: plain.from("a")},
		{name: "no login, nobody there", d: s3("http://store"), dial: nobody, want: "no connection: nobody is there"},
		{name: "forward refused", d: s3("http://store"), s: backupStore{login: login}, dial: refused, want: "not checked: the store store: ", warns: true},
		{name: "a proxy", d: s3("http://store"), dial: nobody, proxy: true, want: "uses a proxy", warns: true},
		{name: "a proxy of Windows", platform: "windows", d: s3("http://store"), dial: nobody, proxy: true, want: "uses a proxy", warns: true},
		{name: "a proxy, and another CA", d: s3("https://example.com"), s: backupStore{login: login, ca: []byte(other)}, dial: secure.from("a"), proxy: true, want: "not trusted"},
		{name: "the CA of the plan", d: s3("https://example.com"), s: backupStore{login: login, ca: ca}, dial: secure.from("a")},
		{name: "another CA of the plan", d: s3("https://example.com"), s: backupStore{login: login, ca: []byte(other)}, dial: secure.from("a"), want: "not trusted"},
		{name: "the CAs of the server", d: s3("https://example.com"), s: backupStore{login: login}, dial: secure.from("a"), files: map[string]string{rootFiles[1]: string(ca)}},
		{name: "not one of the server", d: s3("example.com"), s: backupStore{login: login}, dial: secure.from("a"), files: map[string]string{rootFiles[0]: other}, want: "not trusted"},
		{name: "the CAs of the server are not known", d: s3("https://example.com"), s: backupStore{login: login}, dial: secure.from("a"), want: "name the CA with ca_file", warns: true},
		{name: "another name", d: s3("https://store.other"), s: backupStore{login: login, ca: ca}, dial: secure.from("a"), want: "not trusted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := connector.NewFakeConnector()
			for name, data := range tc.files {
				conn.Files[name] = []byte(data)
			}
			if tc.proxy {
				conn.Handler = func(string) (string, error, bool) { return "proxy\n", nil, true }
			}
			node := &config.NodeConfig{Host: "10.0.0.1", Platform: tc.platform}
			p := &config.DeploymentPlan{Metadata: config.MetadataConfig{Region: "eu"}}
			target := &target{node: node, conn: dialHost{conn, tc.dial}, paths: storage.ResolveNodePaths(node, p)}
			text, warns := NewRunner(p, nil).checkStore(t.Context(), target, &tc.d, tc.s)
			if warns != tc.warns || !strings.Contains(text, tc.want) || (tc.want == "") != (text == "") {
				t.Errorf("got %q, warns %t", text, warns)
			}
			if len(conn.Modes) != 0 || slices.ContainsFunc(conn.Commands, func(c string) bool { return c != proxyQuestion && c != windowsProxyQuestion }) {
				t.Errorf("the check changes the server: %q, %v", conn.Commands, conn.Modes)
			}
		})
	}
}

// A server has a destination only with the same CA. Without that its backups fail.
func TestHasStore_CA(t *testing.T) {
	d := &config.BackupDestinationConfig{Name: "a", Endpoint: "https://store", Bucket: "b", CAFile: "ca.pem"}
	node := &config.NodeConfig{Host: "10.0.0.1"}
	p := &config.DeploymentPlan{}
	conn := connector.NewFakeConnector()
	server := &target{node: node, conn: conn, paths: storage.ResolveNodePaths(node, p)}
	conf := []byte(backupDestination(d, server.paths))
	s := backupStore{name: "a", ca: []byte("new")}
	r := NewRunner(p, nil)
	file := joinPath(server.paths, server.paths.TLSDir, backupCAFileName("a"))
	if r.hasStore(server, d, s, conf, nil) {
		t.Error("the server has no CA")
	}
	conn.Files[file] = []byte("old")
	if r.hasStore(server, d, s, conf, nil) {
		t.Error("the server has another CA")
	}
	conn.Files[file] = []byte("new")
	if !r.hasStore(server, d, s, conf, nil) {
		t.Error("the server has all of the destination")
	}
}

// The question about a proxy, as the shell of a server runs it. It never prints the address of the
// proxy, which can have a password.
func TestProxyQuestion(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		file := filepath.Join(t.TempDir(), "env file")
		if err := os.WriteFile(file, []byte("https_proxy=http://u:FindMe@proxy\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		posix := shelltest.Path(file)
		for _, tc := range []struct{ name, env, files, want string }{
			{"none", "", "", ""},
			{"others", "NO_HTTPS_PROXY=x HOME=/root", "/not/there (ignore_errors=yes)", ""},
			{"empty", "HTTPS_PROXY=", "", ""},
			{"a variable", "HOME=/root HTTPS_PROXY=http://u:FindMe@proxy", "", "proxy\n"},
			{"a file", "HOME=/root", posix + " (ignore_errors=no)", "proxy\n"},
		} {
			bin := shelltest.Commands(t, map[string]string{
				"systemctl": "case $* in *EnvironmentFiles*) echo '" + tc.files + "' ;; *) echo '" + tc.env + "' ;; esac",
			})
			if got, err := shelltest.Run(t, shell, bin, proxyQuestion); err != nil || got != tc.want {
				t.Errorf("%s: %q, %v, want %q", tc.name, got, err, tc.want)
			}
		}
	})
}

// The file of the service, as the shell of a server reads it. No value leaves the server.
func TestServiceLoginQuestion(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		dir := t.TempDir()
		posix := shelltest.Path(dir)
		writeTestFile(t, filepath.Join(dir, "env"), "AWS_ACCESS_KEY_ID=FindMe\n")
		writeTestFile(t, filepath.Join(dir, "other"), "AWS_REGION=FindMe\n")
		for name, tc := range map[string]struct{ unit, want string }{
			"none":                {"[Service]\nExecStart=/usr/bin/norca\nEnvironment=HOME=/root AWS_REGION=eu\n", ""},
			"a variable":          {"Environment=HOME=/root \"AWS_SECRET_ACCESS_KEY=FindMe\"\n", "login\n"},
			"of another store":    {"Environment=MINIO_ROOT_PASSWORD=FindMe\n", "login\n"},
			"a part of a name":    {"Environment=MY_AWS_PROFILE=FindMe\n", ""},
			"a file":              {"EnvironmentFile=-" + posix + "/env\n", "login\n"},
			"a file without one":  {"EnvironmentFile=" + posix + "/other\n", ""},
			"a file that is gone": {"EnvironmentFile = -" + posix + "/gone\n", ""},
		} {
			writeTestFile(t, filepath.Join(dir, "unit"), tc.unit)
			for from, script := range map[string]string{
				"echo " + posix + "/unit": serviceLoginQuestion,
				"exit 1":                  strings.Replace(serviceLoginQuestion, service.InitScriptPath, posix+"/unit", 1), // OpenRC
			} {
				bin := shelltest.Commands(t, map[string]string{"systemctl": from})
				if got, err := shelltest.Run(t, shell, bin, script); err != nil || got != tc.want {
					t.Errorf("%s: %q, %v, want %q", name, got, err, tc.want)
				}
			}
		}
	})
}

func TestIsLoginVariable(t *testing.T) {
	for name, want := range map[string]bool{"AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true, "AWS_SESSION_TOKEN": true, "AWS_PROFILE": true,
		"AWS_SHARED_CREDENTIALS_FILE": true, "AWS_WEB_IDENTITY_TOKEN_FILE": true, "AWS_ROLE_ARN": true, "MINIO_ROOT_USER": true,
		"AWS_REGION": false, "AWS_DEFAULT_REGION": false, "AWS_EC2_METADATA_DISABLED": false, "NORCA_TOKEN_FILE": false, "MY_AWS_PROFILE": false} {
		if got := IsLoginVariable(name); got != want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

func TestStoresWithLogin(t *testing.T) {
	text := func(server string) string { return "region = \"eu\"\nserver {\n  enabled = true\n" + server + "\n}\n" }
	for name, tc := range map[string]struct {
		conf string
		want []storeWithLogin
	}{
		"none":         {text("backup { destination \"a\" { bucket = \"bkt\" } }"), nil},
		"no block":     {text(""), nil},
		"no HCL":       {"server {", nil},
		"another form": {"server = 1", nil},
		"two of three": {text(`backup {
  destination "a" {
    bucket     = "bkt"
    endpoint   = "https://s3"
    access_key = "k"
  }
  destination "b" { bucket = "bkt" }
  destination "c" { credentials_file = "/f" }
}`), []storeWithLogin{{"a", "https://s3", "bkt"}, {"c", "", ""}}},
		"JSON": {`{"server": {"backup": {"destination": {"a": {"access_key": "k"}}}}}`, []storeWithLogin{{"a", "", ""}}},
	} {
		if got := storesWithLogin([]byte(tc.conf)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

// A server that has a login now and gets none from the plan is a warning, in plan and in apply, and
// only until the apply is done. "type: node" in the plan ends it.
func TestApply_LoginLeaves(t *testing.T) {
	const byHand = "server {\n backup {\n destination \"minio\" { bucket = \"backups\", secret_key = \"FindMe\", access_key = \"FindMe\" }\n }\n}\n"
	node := &config.BackupAuthConfig{Type: config.BackupAuthNode}
	for name, tc := range map[string]struct {
		change func(c *readCluster)
		from   string // "" for no warning
	}{
		"nothing":      {func(*readCluster) {}, ""},
		"the block":    {func(c *readCluster) { c.plan.Backup.Destination.Auth = nil }, "its configuration"},
		"a clear word": {func(c *readCluster) { c.plan.Backup.Destination.Auth = node }, ""},
		"another name": {func(c *readCluster) { c.plan.Backup.Destination.Auth, c.plan.Backup.Destination.Name = nil, "store" }, "its configuration"},
		"another store": {func(c *readCluster) {
			c.plan.Backup.Destination.Auth, c.plan.Backup.Destination.Name, c.plan.Backup.Destination.Bucket = nil, "store", "other"
		}, ""},
		"one more in the same bucket": {func(c *readCluster) {
			more := c.plan.Backup.Destination
			more.Name, more.Auth = "more", nil
			c.plan.Backup.Destinations = append(c.plan.Backup.Destinations, more)
		}, ""},
		"after an import": {func(c *readCluster) {
			c.plan.Backup.Destination.Auth = nil
			for _, h := range c.hosts {
				h.files["/etc/norca.d/norca.hcl"] = []byte("region = \"eu\"\n")
				h.files["/etc/norca.d/server.hcl"] = []byte(byHand)
			}
		}, "its configuration"},
		"variables of the service": {func(c *readCluster) {
			c.plan.Backup.Destination.Auth = nil
			for _, h := range c.hosts {
				h.files["/etc/norca.d/norca.hcl"] = []byte("region = \"eu\"\n")
				applied := false
				answerFirst(h, func(cmd string) (string, error, bool) {
					applied = applied || strings.Contains(cmd, "systemctl restart norca")
					return "login\n", nil, cmd == serviceLoginQuestion && !applied
				})
			}
		}, "the file of its service"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := storeCluster(t)
			store := newTestStore(t, false)
			runner := func() *Runner {
				r := c.runner()
				r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
					return dialHost{c.hosts[n.Host], store.from(n.Host)}, nil
				}
				return r
			}
			for _, h := range c.hosts {
				answerFirst(h, func(cmd string) (string, error, bool) {
					if !strings.HasPrefix(cmd, "for f in '/etc/norca.d'/*.hcl ") {
						return "", nil, false
					}
					return "/etc/norca.d/norca.hcl\n/etc/norca.d/server.hcl\n", nil, true
				})
			}
			if _, err := applyOnce(t, runner()); err != nil {
				t.Fatal(err)
			}
			c.noLongerNew()
			tc.change(c)
			const begin = "the server has a login for it in "
			r := runner()
			captureStdout(t, func() { _, _ = r.Preview(t.Context(), "") })
			warnings := slices.DeleteFunc(r.Notes().Warnings, func(w string) bool { return !strings.Contains(w, begin) })
			out, err := applyOnce(t, runner())
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.from == "" && (len(warnings) != 0 || strings.Contains(out, begin)):
				t.Errorf("a warning: %q\n%s", warnings, out)
			case tc.from != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], begin+tc.from) || !strings.Contains(warnings[0], "s1, s2, s3")):
				t.Errorf("plan warns %q", warnings)
			case tc.from != "" && strings.Count(out, begin+tc.from) != 3:
				t.Errorf("apply does not warn for each server:\n%s", out)
			}
			if out, err := applyOnce(t, runner()); err != nil || strings.Contains(out, begin) {
				t.Errorf("one more apply warns: %v\n%s", err, out)
			}
			if strings.Contains(out, loginMark) {
				t.Errorf("a login is in the output:\n%s", out)
			}
		})
	}
}

// The access key is often a part of the name of the bucket. The error must name the bucket.
func TestBackupStoreCheck_AccessKeyInTheBucket(t *testing.T) {
	c, _ := storeCluster(t)
	d := &c.plan.Backup.Destination
	d.Bucket, d.Auth.AccessKey = "norca-backups", "norca-backup"
	store := newTestStore(t, false)
	store.answers(404, storeFault("NoSuchBucket"), nil)
	r := c.runner()
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		return dialHost{c.hosts[n.Host], store.from(n.Host)}, nil
	}
	captureStdout(t, func() { _, _ = r.Preview(t.Context(), "") })
	if text := fmt.Sprintf("%+v", r.Notes()); !strings.Contains(text, `the bucket "norca-backups" does not exist`) {
		t.Error(text)
	}
	if out := r.redactor().text("the key norca-backup of " + d.Bucket); out != "the key "+notShown+" of norca-backups" {
		t.Error(out)
	}
}

// Stores that are down do not wait for each other, and the findings keep the order of the plan. Each
// connection ends only when all of them began.
func TestCheckStoresFrom_AtOnce(t *testing.T) {
	names := []string{"a", "b", "c"}
	node := &config.NodeConfig{Host: "10.0.0.1"}
	p := &config.DeploymentPlan{Backup: &config.BackupConfig{Enabled: true}}
	for _, name := range names {
		p.Backup.Destinations = append(p.Backup.Destinations, config.BackupDestinationConfig{Name: name, Endpoint: "http://" + name, Bucket: "bkt"})
	}
	var all sync.WaitGroup
	all.Add(len(names))
	dial := func(ctx context.Context, address string) (net.Conn, error) {
		all.Done()
		began := make(chan struct{})
		go func() { all.Wait(); close(began) }()
		select {
		case <-began:
			return nil, errors.New("down")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r := NewRunner(p, nil)
	r.backupStores = make(backupStores, len(names))
	found := r.checkStoresFrom(t.Context(), &target{node: node, conn: dialHost{connector.NewFakeConnector(), dial}, paths: storage.ResolveNodePaths(node, p)})
	var got []string
	for _, f := range found {
		if !strings.Contains(f.text, "down") {
			t.Errorf("%s: %s", f.destination, f.text)
		}
		got = append(got, f.destination)
	}
	if !slices.Equal(got, names) {
		t.Errorf("found %q, want %q", got, names)
	}
}
