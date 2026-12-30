// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// c1 has the credentials of the defaults, c2 its own, c3 none, and c4 no
// Docker. The server m2 runs a client too.
const dockerAuthPlan = `
metadata: {name: prod, region: eu, datacenter: dc1}
client_defaults:
  drivers: [docker]
  driver_options:
    docker: {auth: {config_file: keys/one.json}}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: m1}
    - {host: 10.0.0.2, hostname: m2, client_settings: {node_pool: servers}}
  clients:
    - {host: 10.0.1.1, hostname: c1}
    - {host: 10.0.1.2, hostname: c2, client_settings: {driver_options: {docker: {auth: {config_file: keys/two.json}}}}}
    - {host: 10.0.1.3, hostname: c3, client_settings: {driver_options: {docker: {}}}}
    - {host: 10.0.1.4, hostname: c4, client_settings: {drivers: [exec]}}
`

// dockerConfig is a config.json with a password for one registry.
func dockerConfig(password string) string {
	return `{"auths": {"registry.example": {"auth": "` + base64.StdEncoding.EncodeToString([]byte("robot:"+password)) + `"}}}`
}

// dockerAuthFixture writes files next to the plan text, those with
// encryptedFile encrypted.
func dockerAuthFixture(t *testing.T, plan string, files map[string]string) (*config.DeploymentPlan, *state.Store) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	vault := testVault(t)
	files["plan.yaml"] = plan
	for name, data := range files {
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
	p := loadPlanFile(t, filepath.Join(dir, "plan.yaml"))
	store, err := state.Open(p, vault)
	if err != nil {
		t.Fatal(err)
	}
	return p, store
}

// Each node with a client that runs Docker gets the credentials of its own
// settings, decrypted and readable for root only; the others get none.
func TestDockerAuthOfTheNodes(t *testing.T) {
	one, two := dockerConfig("one"), dockerConfig("two")
	plan, store := dockerAuthFixture(t, dockerAuthPlan, map[string]string{"keys/one.json": one, "keys/two.json": encryptedFile + two + "\n"})
	files, err := resolveDockerAuth(plan, store)
	if err != nil {
		t.Fatal(err)
	}
	nodes := append(slices.Clone(plan.Inventory.Masters), plan.Inventory.Clients...)
	for i, want := range []string{"", one, one, two, "", ""} {
		n := &nodes[i]
		paths := storage.ResolveNodePaths(n, plan)
		conn := connector.NewFakeConnector()
		if _, err := syncDockerAuth(conn, paths, n, files); err != nil {
			t.Fatalf("%s: %v", n.Hostname, err)
		}
		path := paths.TLSDir + "/docker-auth.json"
		if got := strings.TrimSpace(string(conn.Files[path])); got != want || want != "" && conn.Modes[path] != 0o600 {
			t.Errorf("%s: %s has the mode %04o, or not its credentials", n.Hostname, path, conn.Modes[path])
		}
		cfg := generateFor(plan, n, i < 2)
		if got := strings.Contains(cfg, `config = "`+path+`"`); got != (want != "") {
			t.Errorf("%s: norca.hcl names the file: %v\n%s", n.Hostname, got, cfg)
		}
		if err := removeDockerAuth(conn, paths, n); err != nil {
			t.Fatal(err)
		}
		if removed := slices.Contains(conn.Commands, "rm -f '"+path+"'"); removed != (want == "") {
			t.Errorf("%s: commands %q", n.Hostname, conn.Commands)
		}
	}
}

// Docker reads the whole file for each image, so a file that it cannot read
// fails every pull of the node: it is an error before a node is changed, and
// the error has nothing of the content.
func TestDockerAuthKinds(t *testing.T) {
	auths := func(entry string) string { return `{"auths": {"registry.example": ` + entry + `}}` }
	for name, tc := range map[string]struct{ file, want string }{
		"password":       {dockerConfig("tops3cret"), ""},
		"user name":      {auths(`{"username": "robot", "password": "tops3cret"}`), ""},
		"token":          {auths(`{"identitytoken": "tops3cret"}`), ""},
		"helpers":        {`{"credHelpers": {"registry.example": "ecr-login"}}`, ""},
		"store":          {`{"auths": {"registry.example": {}}, "credsStore": "pass", "HttpHeaders": {"a": "b"}}`, ""},
		"no JSON":        {"tops3cret", "not the JSON"},
		"other JSON":     {`{"auths": "tops3cret"}`, "not the JSON"},
		"a number":       {auths(`{"auth": 8675309123}`), "not the JSON"},
		"no base64":      {auths(`{"auth": "tops3cret!"}`), "an auth in its auths is not the base64"},
		"no user":        {auths(`{"auth": "` + base64.StdEncoding.EncodeToString([]byte("tops3cret")) + `"}`), "an auth in its auths is not the base64"},
		"no credentials": {auths(`{}`), "has no credentials"},
		"empty object":   {`{}`, "has no credentials"},
		"empty":          {"", "not the JSON"},
	} {
		plan, store := dockerAuthFixture(t, dockerAuthPlan, map[string]string{"keys/one.json": tc.file, "keys/two.json": dockerConfig("two")})
		_, err := resolveDockerAuth(plan, store)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "driver_options.docker.auth.config_file: ") {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), "ps3cret") || strings.Contains(err.Error(), "8675309123") {
			t.Errorf("%s: the error has a part of the file: %v", name, err)
		}
	}
	plan, store := dockerAuthFixture(t, dockerAuthPlan, map[string]string{"keys/one.json": dockerConfig("one")})
	if _, err := resolveDockerAuth(plan, store); err == nil || !strings.Contains(err.Error(), "two.json not found") {
		t.Errorf("missing: %v", err)
	}
}

func TestUninstallRemovesDockerAuth(t *testing.T) {
	linux := linuxUninstallScript(&storage.ResolvedPaths{Platform: "linux", TLSDir: "/etc/norca.d/tls"}, false, "", nil)
	windows := windowsUninstallScript(&storage.ResolvedPaths{Platform: "windows", TLSDir: `C:\norca\tls`}, false)
	if !strings.Contains(linux, "'/etc/norca.d/tls/docker-auth.json'") {
		t.Errorf("Linux: %s", linux)
	}
	if !strings.Contains(windows, `'C:\norca\tls\docker-auth.json'`) {
		t.Errorf("Windows: %s", windows)
	}
}

func TestApplyChecksDockerAuthFirst(t *testing.T) {
	plan, _ := dockerAuthFixture(t, dockerAuthPlan, map[string]string{"keys/one.json": "no credentials", "keys/two.json": dockerConfig("two")})
	r := NewRunner(plan, nil)
	r.connect = func(*config.NodeConfig) (connector.Connector, error) {
		t.Error("a node was connected")
		return connector.NewFakeConnector(), nil
	}
	if err := r.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), "docker.auth.config_file") {
		t.Errorf("apply = %v, want the error of the file", err)
	}
}

// The file is there before the configuration that names it. Docker reads it
// for each image, so other credentials need no restart of the agent, and the
// file goes only when the agent that names it no longer runs.
func TestPrepareNodeDockerAuth(t *testing.T) {
	plan, store := dockerAuthFixture(t, strings.TrimPrefix(officialRelease, "\n")+dockerAuthPlan,
		map[string]string{"keys/one.json": dockerConfig("one"), "keys/two.json": dockerConfig("two")})
	equivArtifacts(t, plan)
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, probe: debianProbe, fresh: true}
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
	event := func(part string) int {
		return slices.IndexFunc(h.events, func(e string) bool { return strings.Contains(e, part) })
	}
	prepare := func() *target {
		t.Helper()
		var err error
		if r.dockerAuth, err = resolveDockerAuth(plan, store); err != nil {
			t.Fatal(err)
		}
		h.events = nil
		tg := r.targets(plan.Inventory.Clients, false)[0]
		if err := r.prepareNode(tg); err != nil {
			t.Fatal(err)
		}
		return tg
	}
	const file, conf = "/etc/norca.d/tls/docker-auth.json", "/etc/norca.d/norca.hcl"
	const rm = "rm -f '" + file

	tg := prepare()
	if f, c := event(file), event(conf); f < 0 || c < f || h.modes[file] != 0o600 {
		t.Errorf("the file is event %d with the mode %04o, norca.hcl %d: %q", f, h.modes[file], c, h.events)
	}
	r.restartDone(tg)
	h.fresh = false

	if err := os.WriteFile(plan.ResolveLocalPath("keys/one.json"), []byte(dockerConfig("new")), 0o600); err != nil {
		t.Fatal(err)
	}
	if tg = prepare(); tg.changed || strings.TrimSpace(string(h.files[file])) != dockerConfig("new") {
		t.Errorf("other credentials: restart %v, or the file is the old one", tg.changed)
	}

	plan.Inventory.Clients[0].ClientSettings.DriverOptions = nil
	if tg = prepare(); !tg.changed || event(rm) >= 0 {
		t.Errorf("without the file: restart %v, removed before it: %q", tg.changed, h.events)
	}
	r.restartDone(tg)
	if event(rm) < 0 {
		t.Errorf("the file stays after the restart: %q", h.events)
	}
	// What a stopped apply left goes with the next one.
	if tg = prepare(); tg.changed || event(rm) < 0 {
		t.Errorf("an unchanged node: restart %v, events %q", tg.changed, h.events)
	}
}
