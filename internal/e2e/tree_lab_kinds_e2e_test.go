// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// Lab test of the release kinds of the workbook against a cluster of three
// servers with ACLs, TLS and the system bus, the case workbook-kinds of
// norca-lab:
//
//	NORCA_E2E_KINDS=1 NORCA_E2E_REGION=work/workbook-kinds/region.hcl \
//	NORCA_E2E_HOOK="labctl chaos -dir work/workbook-kinds" \
//	NORCA_E2E_DEPLOYER=bin/norca-deployer go test -tags e2e -timeout 60m -run TestLabKinds ./internal/e2e/
//
// NORCA_E2E_REGION is a file with the region block of the cluster (its
// address, token, CA and placement) and the proxy blocks it names; the test
// adds a values block (APP_*, NORCA_AUTH_*, NORCA_VOLUME_*) and a limits
// block. NORCA_E2E_HOOK is a command whose last arguments say what to do:
//
//	api PATH               GET PATH of the API: the status code on the first
//	                       line, the body after it
//	api-write METHOD PATH  METHOD PATH of the API with the body read from
//	                       stdin; the same answer
//	kv-put KEY             writes the value read from stdin to KEY of the
//	                       built-in Consul KV through the Consul-compatible
//	                       API of a client; the same answer
//
// The test changes the cluster only through the deployer and the hook. The
// cluster runs the CSI node plugin labcsi (the case starts it before the
// test); NORCA_E2E_SKIP_CSI=1 leaves the volume out, with a line in the log,
// for a cluster without the plugin (a development agent). NORCA_E2E_DEPLOYER
// is a built norca-deployer; without it the test builds one.
// NORCA_E2E_EXAMPLE is the directory examples/workbook/cluster-config of the
// deployer, for a compiled test that runs outside internal/e2e (the lab
// runs it from its bin directory); without it the path is relative to the
// package.
//
// The workbook is the example (examples/workbook/cluster-config) with its job
// on raw_exec, the region of the run in place of global, and a CSI volume of
// labcsi whose secret is a value form. The test walks four steps:
//
//	apply   validate, a plan that installs every stack with a change of every
//	        kind, the apply, a plan in sync; one object of every kind read
//	        back with its content
//	drift   objects of six kinds changed by hand are the drift of their
//	        releases in the plan; the apply sets them back
//	import  the releases uninstalled with their objects kept (propagation
//	        orphan) are imported into a new workbook whose plan changes
//	        nothing but the owner marks; its apply takes them over, and the
//	        example takes them back the same way
//	remove  the files removed: blocked without --prune, --prune-jobs and
//	        --prune-data, then the objects go and the scheduler and autopilot
//	        configuration keep their values
//
// A difference from the documentation is an error of the test that starts
// with "finding:".
package e2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	kindsVolumeID     = "kinds-data"
	kindsDBPassword   = "kinds-db-s3cret"
	kindsOIDCSecret   = "kinds-oidc-s3cret"
	kindsVolumeSecret = "kinds-volume-s3cret"
	kindsByHand       = "changed by hand"
	kindsKVSpace      = "/v1/consul-kv?namespace=default&path=consul/kv&backend=auto"
)

// kindsJob is the job of the example on raw_exec: the lab has no registry
// of the example's image. Its meta is the selector of the network policy.
// The network policies of apps are required (their default), and a
// required policy can't be enforced in the network mode host, the default
// of a group: the scheduler leaves no node for it. The example runs its job
// in bridge mode; this one runs in the mode none (a network namespace with
// loopback only), which needs no port and no CNI plugin.
const kindsJob = `# The job of the example on raw_exec (TestLabKinds).
job "api" {
  type        = "service"
  datacenters = ["*"]

  meta {
    app = "api"
  }

  group "api" {
    count = 1

    network {
      mode = "none"
    }

    task "api" {
      driver = "raw_exec"

      config {
        command = "/bin/sleep"
        args    = ["3600"]
      }

      resources {
        cpu    = 50
        memory = 32
      }
    }
  }
}
`

// kindsVolume is a CSI volume of the lab node plugin labcsi, registered
// (never created), whose secret comes from the environment.
const kindsVolume = `# A volume of the lab node plugin labcsi (TestLabKinds).
volume "` + kindsVolumeID + `" {
  type        = "csi"
  plugin_id   = "labcsi"
  external_id = "kinds-data-ext"

  capability {
    access_mode     = "single-node-writer"
    attachment_mode = "file-system"
  }

  secrets {
    token = "!env:APP_VOLUME_TOKEN"
  }
}
`

// kindsHook runs the hook of the lab: the reads and writes of the API and
// the writes of the Consul KV, on a node of the cluster.
type kindsHook struct {
	t    *testing.T
	args []string
}

// call runs the hook with args, stdin as its input, and returns the status
// code of the answer and its body.
func (h *kindsHook) call(stdin []byte, args ...string) (int, []byte) {
	h.t.Helper()

	ctx, cancel := context.WithTimeout(h.t.Context(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, h.args[0], append(slices.Clone(h.args[1:]), args...)...)
	cmd.Stdin = bytes.NewReader(stdin)

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		h.t.Fatalf("hook %s: %v\n%s%s", strings.Join(args, " "), err, stdout.Bytes(), stderr.Bytes())
	}

	first, body, _ := bytes.Cut(stdout.Bytes(), []byte("\n"))
	code, err := strconv.Atoi(strings.TrimSpace(string(first)))
	if err != nil {
		h.t.Fatalf("hook %s: no status code: %s%s", strings.Join(args, " "), stdout.Bytes(), stderr.Bytes())
	}

	return code, bytes.TrimSpace(body)
}

// get returns the status code and the body of GET path.
func (h *kindsHook) get(path string) (int, []byte) {
	h.t.Helper()
	return h.call(nil, "api", path)
}

// read decodes the answer of GET path into out; false when it is 404.
func (h *kindsHook) read(path string, out any) bool {
	h.t.Helper()

	code, body := h.get(path)
	switch code {
	case http.StatusOK:
	case http.StatusNotFound:
		return false
	default:
		h.t.Fatalf("GET %s: %d %s", path, code, body)
	}

	if err := json.Unmarshal(body, out); err != nil {
		h.t.Fatalf("GET %s: %v\n%s", path, err, body)
	}

	return true
}

// write sends body (nil: none) as JSON with method to path and fails the
// test unless the API takes it.
func (h *kindsHook) write(method, path string, body any) {
	h.t.Helper()

	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			h.t.Fatal(err)
		}
	}

	if code, out := h.call(data, "api-write", method, path); code != http.StatusOK {
		h.t.Fatalf("%s %s: %d %s", method, path, code, out)
	}
}

// kvPut writes a key of the built-in Consul KV by hand, as an application
// would.
func (h *kindsHook) kvPut(key, value string) {
	h.t.Helper()

	if code, out := h.call([]byte(value), "kv-put", key); code != http.StatusOK || string(out) != "true" {
		h.t.Fatalf("PUT the key %s: %d %s", key, code, out)
	}
}

// kv is the key space of the workbook: the backend it resolved to and the
// value of each key.
func (h *kindsHook) kv() (string, map[string]string) {
	h.t.Helper()

	var l struct {
		Backend string
		Entries []struct {
			Key   string
			Value []byte
		}
	}
	if !h.read(kindsKVSpace, &l) {
		h.t.Fatal("GET the Consul KV: 404")
	}

	keys := map[string]string{}
	for _, e := range l.Entries {
		keys[e.Key] = string(e.Value)
	}

	return l.Backend, keys
}

// kindsCLI runs the workbook commands of a norca-deployer.
type kindsCLI struct {
	t      *testing.T
	bin    string
	config string
	env    []string
}

// cliResult is what a command wrote and its exit code.
type cliResult struct {
	stdout, stderr string
	code           int
}

func (r cliResult) output() string { return r.stdout + r.stderr }

// run runs norca-deployer workbook args on the workbook in dir.
func (c *kindsCLI) run(dir string, args ...string) cliResult {
	c.t.Helper()

	ctx, cancel := context.WithTimeout(c.t.Context(), 15*time.Minute)
	defer cancel()

	all := append(append([]string{"workbook"}, args...), "-d", dir, "--config", c.config)
	cmd := exec.CommandContext(ctx, c.bin, all...)
	cmd.Env = c.env

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()

	res := cliResult{stdout: stdout.String(), stderr: stderr.String()}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		c.t.Fatalf("workbook %s: %v\n%s", strings.Join(args, " "), ctx.Err(), res.output())
	case err == nil:
	case errors.As(err, &exit):
		res.code = exit.ExitCode()
	default:
		c.t.Fatalf("workbook %s: %v", strings.Join(args, " "), err)
	}

	return res
}

// want runs a command and fails the test unless it exits with code.
func (c *kindsCLI) want(code int, dir string, args ...string) cliResult {
	c.t.Helper()

	res := c.run(dir, args...)
	if res.code != code {
		c.t.Logf("workbook %s:\n%s", strings.Join(args, " "), res.output())
		c.t.Fatalf("workbook %s: exit code %d, want %d", strings.Join(args, " "), res.code, code)
	}

	return res
}

// plan runs plan --detailed-exitcode --format json and fails the test
// unless it exits with code.
func (c *kindsCLI) plan(code int, dir string, args ...string) *kindsPlan {
	c.t.Helper()

	res := c.want(code, dir, append([]string{"plan", "--detailed-exitcode", "--format", "json"}, args...)...)

	var p kindsPlan
	if err := json.Unmarshal([]byte(res.stdout), &p); err != nil {
		c.t.Fatalf("the plan: %v\n%s", err, res.output())
	}
	p.raw = res.output()

	return &p
}

// kindsPlan is the JSON of a plan (norca.io/workbook/plan/v1), as far as the
// test reads it.
type kindsPlan struct {
	Stacks []struct {
		Stack     string `json:"stack"`
		Namespace string `json:"namespace"`
		Blocked   string `json:"blocked"`
		Plan      *struct {
			Releases []struct {
				Release struct {
					Namespace string `json:"namespace"`
					Name      string `json:"name"`
				} `json:"release"`
				Action  string `json:"action"`
				Changes []struct {
					Kind   string   `json:"kind"`
					Name   string   `json:"name"`
					Action string   `json:"action"`
					Error  string   `json:"error"`
					Diff   []string `json:"diff"`
				} `json:"changes"`
				Drift []struct {
					Kind   string `json:"kind"`
					Name   string `json:"name"`
					Detail string `json:"detail"`
				} `json:"drift"`
			} `json:"releases"`
		} `json:"plan"`
	} `json:"stacks"`
	Blocked string `json:"blocked"`

	raw string
}

// stackRef names a stack.
type stackRef struct{ namespace, name string }

// stacks are the stacks of the plan.
func (p *kindsPlan) stacks() []stackRef {
	refs := make([]stackRef, 0, len(p.Stacks))
	for _, s := range p.Stacks {
		refs = append(refs, stackRef{namespace: s.Namespace, name: s.Stack})
	}

	return refs
}

// drift is the drifted resources of each release: release, kind, names.
func (p *kindsPlan) drift() map[string]map[string][]string {
	out := map[string]map[string][]string{}
	for _, s := range p.Stacks {
		if s.Plan == nil {
			continue
		}

		for _, r := range s.Plan.Releases {
			for _, d := range r.Drift {
				if out[r.Release.Name] == nil {
					out[r.Release.Name] = map[string][]string{}
				}
				out[r.Release.Name][d.Kind] = append(out[r.Release.Name][d.Kind], d.Name)
			}
		}
	}

	return out
}

// at is the value below keys of a decoded JSON object; nil when one is
// missing.
func at(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}

	return v
}

// kindsWant is what the cluster holds of the workbook between the steps.
type kindsWant struct {
	// darkMode is the value of the create-only key feature/dark-mode,
	// changed by hand in the drift step.
	darkMode string
	volume   bool
}

// kindsChecker reads the objects of the workbook through the hook, each
// path once.
type kindsChecker struct {
	t     *testing.T
	h     *kindsHook
	cache map[string]any
}

// obj is the decoded answer of GET path; nil and an error of the test when
// it is missing.
func (c *kindsChecker) obj(kind, path string) any {
	c.t.Helper()

	if v, ok := c.cache[path]; ok {
		return v
	}

	var v any
	if !c.h.read(path, &v) {
		c.t.Errorf("%s: %s is missing", kind, path)
	}
	c.cache[path] = v

	return v
}

// eq checks a field of the object at path.
func (c *kindsChecker) eq(kind, path string, want any, keys ...string) {
	c.t.Helper()

	v := c.obj(kind, path)
	if v == nil {
		return
	}

	if got := at(v, keys...); fmt.Sprint(got) != fmt.Sprint(want) {
		c.t.Errorf("%s: %s %s = %v, want %v", kind, path, strings.Join(keys, "."), got, want)
	}
}

// checkKinds checks that one object of every kind of the workbook is on the
// cluster with the content of its file.
func checkKinds(t *testing.T, h *kindsHook, want kindsWant, example string) {
	t.Helper()

	c := &kindsChecker{t: t, h: h, cache: map[string]any{}}

	c.eq("namespace", "/v1/namespace/apps", "The applications of the example workbook", "Description")
	c.eq("namespace", "/v1/namespace/web", "The settings the written stack web-settings keeps", "Description")
	c.eq("quota", "/v1/quota/apps-quota", "The resources of the namespace apps", "Description")
	c.eq("node-pool", "/v1/node/pool/apps", "apps", "Meta", "team")
	c.eq("acl-policy", "/v1/acl/policy/apps-developer", "Developers of the namespace apps", "Description")
	if rules, _ := at(c.obj("acl-policy", "/v1/acl/policy/apps-developer"), "Rules").(string); !strings.Contains(rules, `"apps"`) {
		t.Errorf("acl-policy: the rules of apps-developer: %q", rules)
	}

	const role = "/v1/acl/role/name/apps-developer"
	c.eq("acl-role", role, "Developers of the namespace apps", "Description")
	if policies, _ := at(c.obj("acl-role", role), "Policies").([]any); len(policies) != 1 || at(policies[0], "Name") != "apps-developer" {
		t.Errorf("acl-role: the policies of apps-developer: %v", policies)
	}

	const method = "/v1/acl/auth-method/sso"
	c.eq("acl-auth-method", method, "OIDC", "Type")
	c.eq("acl-auth-method", method, "norca", "Config", "OIDCClientID")
	c.eq("acl-auth-method", method, kindsOIDCSecret, "Config", "OIDCClientSecret")

	var rules []map[string]any
	if !h.read("/v1/acl/binding-rules", &rules) {
		t.Error("acl-binding-rule: /v1/acl/binding-rules is missing")
	}
	// The list has stubs; the rule itself has its bind type, name and
	// selector.
	found := 0
	for _, stub := range rules {
		var r map[string]any
		if stub["AuthMethod"] != "sso" || !h.read("/v1/acl/binding-rule/"+fmt.Sprint(stub["ID"]), &r) {
			continue
		}
		if r["BindType"] == "role" && r["BindName"] == "apps-developer" && r["Selector"] == `"developers" in list.groups` &&
			r["Description"] == "Developers sign in with the role apps-developer" {
			found++
		}
	}
	if found != 1 {
		t.Errorf("acl-binding-rule: %d rules sso -> apps-developer, want 1: %v", found, rules)
	}

	c.eq("admin-network-policy", "/v1/admin-network-policy/no-metadata", 10, "Priority")
	c.eq("network-policy", "/v1/network-policy/api-ingress?namespace=apps", "Connections to the api only on its HTTP port", "Description")
	c.eq("service-intention", "/v1/service-intention?namespace=apps&source_namespace=web&source=site&destination=api", "allow", "Action")
	c.eq("admission-policy", "/v1/admission-policy/apps-baseline", "warn", "Action")
	c.eq("object-kind", "/v1/object-kind/example.com/Database", "A database a team asks for", "Description")
	c.eq("object", "/v1/object/example.com/Database/orders-db?namespace=apps", "postgres", "Spec", "engine")

	var services []map[string]any
	if !h.read("/v1/service/billing?namespace=apps", &services) || len(services) != 1 ||
		services[0]["Address"] != "10.0.0.5" || fmt.Sprint(services[0]["Port"]) != "8443" {
		t.Errorf("external-service: billing: %v", services)
	}

	c.eq("variable", "/v1/var/apps/api/config?namespace=apps", "info", "Items", "log_level")
	c.eq("secret", "/v1/secret/api/db?namespace=apps", "api", "Items", "user")
	c.eq("secret", "/v1/secret/api/db?namespace=apps", kindsDBPassword, "Items", "password")
	if token, _ := at(c.obj("secret", "/v1/secret/api/db?namespace=apps"), "Items", "token").(string); token == "" {
		t.Error("secret: api/db has no generated token")
	}
	c.eq("job", "/v1/job/api?namespace=apps", "api", "Meta", "app")
	c.eq("job", "/v1/job/api?namespace=apps", "running", "Status")

	checkOperator(t, h)

	backend, keys := h.kv()
	if backend != "bus" {
		t.Errorf("kv-entry: the key space resolved to the backend %q, want bus (the servers run the system bus)", backend)
	}
	data, err := os.ReadFile(filepath.Join(example, "kv", "app", "db.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := keys["app/db.json"], strings.TrimSuffix(string(data), "\n"); got != want {
		t.Errorf("kv-entry: app/db.json = %q, want %q", got, want)
	}
	if got := keys["feature/dark-mode"]; got != want.darkMode {
		t.Errorf("kv-entry: feature/dark-mode = %q, want %q", got, want.darkMode)
	}

	c.eq("written stack", "/v1/var/web/settings?namespace=web", "green", "Items", "color")
	c.eq("written stack", "/v1/var/web/settings?namespace=web", "1", "Items", "replicas")

	if want.volume {
		const vol = "/v1/volume/csi/" + kindsVolumeID + "?namespace=apps"
		c.eq("volume", vol, "labcsi", "PluginID")
		c.eq("volume", vol, "kinds-data-ext", "ExternalID")
		// The API answers no secrets of a volume (Secrets null); that the
		// servers keep the secret is seen in the drift step, where a secret
		// changed by hand is drift.
		if v := c.obj("volume", vol); v != nil && at(v, "Secrets") != nil {
			if strings.Contains(fmt.Sprint(at(v, "Secrets")), kindsVolumeSecret) {
				t.Error("volume: the API shows the secret of the volume")
			} else {
				t.Logf("volume: the API shows the secrets as %v", at(v, "Secrets"))
			}
		}
	}
}

// checkOperator checks the fields of the scheduler and the autopilot
// configuration the workbook owns (example: spread, preemption of service
// jobs, 500ms; the defaults are binpack, no preemption, 200ms).
func checkOperator(t *testing.T, h *kindsHook) {
	t.Helper()

	var sched any
	if !h.read("/v1/operator/scheduler/configuration", &sched) {
		t.Fatal("scheduler-config: missing")
	}
	if got := at(sched, "SchedulerConfig", "SchedulerAlgorithm"); got != "spread" {
		t.Errorf("scheduler-config: the algorithm is %v, want spread", got)
	}
	if got := at(sched, "SchedulerConfig", "PreemptionConfig", "ServiceSchedulerEnabled"); got != true {
		t.Errorf("scheduler-config: the preemption of service jobs is %v, want true", got)
	}

	var auto any
	if !h.read("/v1/operator/autopilot/configuration", &auto) {
		t.Fatal("autopilot-config: missing")
	}
	if got := at(auto, "CleanupDeadServers"); got != true {
		t.Errorf("autopilot-config: CleanupDeadServers is %v, want true", got)
	}
	switch got := at(auto, "LastContactThreshold").(type) {
	case string:
		if d, err := time.ParseDuration(got); err != nil || d != 500*time.Millisecond {
			t.Errorf("autopilot-config: LastContactThreshold is %q, want 500ms", got)
		}
	case float64:
		if time.Duration(got) != 500*time.Millisecond {
			t.Errorf("autopilot-config: LastContactThreshold is %v ns, want 500ms", got)
		}
	default:
		t.Errorf("autopilot-config: LastContactThreshold is %v, want 500ms", got)
	}
}

// orphan uninstalls the releases of the stacks and keeps their objects
// (propagation orphan): a platform of objects that no release owns, as a
// cluster is before a workbook takes it over.
func orphan(t *testing.T, h *kindsHook, stacks []stackRef) {
	t.Helper()

	var releases []struct {
		Name      string
		Namespace string
		Spec      *struct {
			Owner *struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"owner"`
		}
	}
	h.read("/v1/releases?namespace=*", &releases)

	n := 0
	for _, r := range releases {
		if r.Spec == nil || r.Spec.Owner == nil ||
			!slices.Contains(stacks, stackRef{namespace: r.Spec.Owner.Namespace, name: r.Spec.Owner.Name}) {
			continue
		}

		path := "/v1/release/" + r.Name + "?namespace=" + r.Namespace
		h.write(http.MethodDelete, path+"&propagation=orphan", nil)
		waitFor(t, 2*time.Minute, "the release "+r.Namespace+"/"+r.Name+" uninstalled", func() bool {
			code, _ := h.get(path)
			return code == http.StatusNotFound
		})
		t.Logf("the release %s/%s is uninstalled, its objects kept", r.Namespace, r.Name)
		n++
	}

	if n == 0 {
		t.Fatalf("no release of the stacks %v to uninstall", stacks)
	}
}

// writeFile writes a file below root.
func writeFile(t *testing.T, root, name, data string) {
	t.Helper()

	p := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// kindsTree is the example workbook in a temporary directory, with the job
// on raw_exec, the region of the run in place of global, and the volume.
func kindsTree(t *testing.T, example, region string, volume bool) string {
	t.Helper()

	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(example)); err != nil {
		t.Fatal(err)
	}

	regionAttr := regexp.MustCompile(`(region\s*=\s*)"global"`)
	for _, name := range []string{"stacks/web-settings/stack.hcl", "cluster/quotas/apps-quota.quota.hcl"} {
		p := filepath.Join(root, filepath.FromSlash(name))
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !regionAttr.Match(data) {
			t.Fatalf("%s names no region global", name)
		}
		if err := os.WriteFile(p, regionAttr.ReplaceAll(data, []byte(`${1}"`+region+`"`)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(t, root, "namespaces/apps/jobs/api.norca.hcl", kindsJob)
	if volume {
		writeFile(t, root, "namespaces/apps/volumes/"+kindsVolumeID+".volume.hcl", kindsVolume)
	}

	return root
}

// noSecrets fails the test when out holds a secret of the workbook.
func noSecrets(t *testing.T, what, out string) {
	t.Helper()

	for _, s := range []string{kindsDBPassword, kindsOIDCSecret, kindsVolumeSecret} {
		if strings.Contains(out, s) {
			t.Errorf("%s shows a secret of the workbook", what)
		}
	}
}

// ownerMarksOnly reports whether the diff of a job changes only the owner
// marks a release writes into its meta: each line is one of them
// (Meta[norca.owner...], Meta[pack.release...]).
func ownerMarksOnly(diff []string) bool {
	marks := 0
	for _, line := range diff {
		l := strings.TrimSpace(line)
		switch {
		case l == "":
		case strings.HasPrefix(l, "Meta[norca.owner") || strings.HasPrefix(l, "Meta[pack.release"):
			marks++
		default:
			return false
		}
	}

	return marks > 0
}

func TestLabKinds(t *testing.T) {
	if os.Getenv("NORCA_E2E_KINDS") == "" {
		t.Skip("NORCA_E2E_KINDS is not set")
	}

	need := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is not set", name)
		}
		return v
	}

	regionFile, err := os.ReadFile(need("NORCA_E2E_REGION"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*region\s+"([^"]+)"`).FindSubmatch(regionFile)
	if m == nil {
		t.Fatal("NORCA_E2E_REGION has no region block")
	}
	region := string(m[1])

	h := &kindsHook{t: t, args: strings.Fields(need("NORCA_E2E_HOOK"))}
	bin := os.Getenv("NORCA_E2E_DEPLOYER")
	if bin == "" {
		bin = buildDeployer(t)
	}

	volume := os.Getenv("NORCA_E2E_SKIP_CSI") == ""
	if volume {
		// The volume is only registered: its plugin must run before the
		// plan, or the plan fails.
		waitFor(t, 3*time.Minute, "the CSI plugin labcsi healthy", func() bool {
			var p struct{ NodesHealthy int }
			return h.read("/v1/plugin/csi/labcsi", &p) && p.NodesHealthy > 0
		})
	} else {
		t.Log("NORCA_E2E_SKIP_CSI is set: the CSI volume is left out of the workbook")
	}

	example := cmp.Or(os.Getenv("NORCA_E2E_EXAMPLE"), filepath.Join("..", "..", "examples", "workbook", "cluster-config"))
	root := kindsTree(t, example, region, volume)

	config := filepath.Join(t.TempDir(), "norca-workbook.hcl")
	body := string(regionFile) + `
values {
  env = ["APP_*", "NORCA_AUTH_*", "NORCA_VOLUME_*"]
}

limits {
  max_changes = 200
}
`
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	cli := &kindsCLI{t: t, bin: bin, config: config, env: append(os.Environ(),
		"APP_DB_PASSWORD="+kindsDBPassword,
		"APP_OIDC_CLIENT_SECRET="+kindsOIDCSecret,
		"APP_VOLUME_TOKEN="+kindsVolumeSecret,
		// The value forms of the imported workbook (import names them).
		"NORCA_AUTH_SSO_CLIENT_SECRET="+kindsOIDCSecret,
		"NORCA_VOLUME_APPS_KINDS_DATA_TOKEN="+kindsVolumeSecret,
	)}

	var (
		stacks  []stackRef
		applied bool
	)

	// A. The workbook is valid, its plan installs every stack with a change
	// of every kind, the apply makes them, and the next plan is in sync.
	// The steps after it need the applied workbook; a check of an object
	// that fails is reported and they run.
	t.Run("apply", func(t *testing.T) {
		cli.t = t
		h.t = t

		res := cli.want(0, root, "validate", "--format", "json")
		var v struct {
			Valid    bool     `json:"valid"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal([]byte(res.stdout), &v); err != nil || !v.Valid {
			t.Fatalf("validate: %v\n%s", err, res.output())
		}
		for _, w := range v.Warnings {
			t.Logf("validate warns: %s", w)
		}

		p := cli.plan(2, root)
		noSecrets(t, "the plan", p.raw)
		stacks = p.stacks()
		kinds := map[string]bool{}
		for _, s := range p.Stacks {
			if s.Plan == nil {
				t.Fatalf("the stack %s has no plan:\n%s", s.Stack, p.raw)
			}
			for _, r := range s.Plan.Releases {
				if r.Action != "install" {
					t.Errorf("the release %s/%s is planned as %s on a cluster without the workbook", r.Release.Namespace, r.Release.Name, r.Action)
				}
				for _, ch := range r.Changes {
					kinds[ch.Kind] = true
					if ch.Error != "" {
						t.Errorf("stack %s: the servers refuse the %s %s: %s", s.Stack, ch.Kind, ch.Name, ch.Error)
					}
				}
			}
		}
		if got := fmt.Sprint(stacks); !strings.Contains(got, "workbook-cluster") || !strings.Contains(got, "workbook-ns-apps") ||
			!strings.Contains(got, "web-settings") {
			t.Fatalf("the stacks of the plan: %s", got)
		}
		want := []string{
			"namespace", "quota", "node-pool", "acl-policy", "acl-role", "acl-auth-method", "acl-binding-rule",
			"admin-network-policy", "network-policy", "service-intention", "admission-policy", "object-kind", "object",
			"external-service", "variable", "job", "scheduler-config", "autopilot-config", "kv-entry",
		}
		if volume {
			want = append(want, "volume")
		}
		for _, k := range want {
			if !kinds[k] {
				t.Errorf("the plan has no %s change", k)
			}
		}
		if t.Failed() {
			t.Fatalf("the plan:\n%s", p.raw)
		}

		res = cli.want(0, root, "apply", "--yes")
		noSecrets(t, "the apply", res.output())
		cli.plan(0, root)
		applied = true
		checkKinds(t, h, kindsWant{darkMode: "false", volume: volume}, example)
	})
	if !applied {
		return
	}

	// B. Objects changed by hand: the plan reports the drift of each
	// release, an apply sets them back, and the next plan is in sync. A
	// create-only key changed by hand is no drift.
	t.Run("drift", func(t *testing.T) {
		cli.t = t
		h.t = t

		var role map[string]any
		if !h.read("/v1/acl/role/name/apps-developer", &role) {
			t.Fatal("the role apps-developer is missing")
		}
		role["Description"] = kindsByHand
		h.write(http.MethodPost, "/v1/acl/role/"+fmt.Sprint(role["ID"]), role)

		var method map[string]any
		if !h.read("/v1/acl/auth-method/sso", &method) {
			t.Fatal("the auth method sso is missing")
		}
		cfg, ok := method["Config"].(map[string]any)
		if !ok {
			t.Fatalf("the auth method sso has no config: %v", method)
		}
		cfg["OIDCClientSecret"] = "secret-" + strings.ReplaceAll(kindsByHand, " ", "-")
		h.write(http.MethodPost, "/v1/acl/auth-method/sso", method)

		var sched struct{ SchedulerConfig map[string]any }
		if !h.read("/v1/operator/scheduler/configuration", &sched) {
			t.Fatal("the scheduler configuration is missing")
		}
		sched.SchedulerConfig["SchedulerAlgorithm"] = "binpack"
		h.write(http.MethodPut, "/v1/operator/scheduler/configuration", sched.SchedulerConfig)

		const policy = "/v1/network-policy/api-ingress?namespace=apps"
		var np map[string]any
		if !h.read(policy, &np) {
			t.Fatal("the network policy api-ingress is missing")
		}
		np["Description"] = kindsByHand
		h.write(http.MethodPut, policy, np)

		h.kvPut("app/db.json", `{"pool_size": 99}`)
		h.kvPut("feature/dark-mode", "true")

		if volume {
			const path = "/v1/volume/csi/" + kindsVolumeID + "?namespace=apps"
			var vol map[string]any
			if !h.read(path, &vol) {
				t.Fatal("the volume is missing")
			}
			// Registered again with another secret, as an operator would.
			h.write(http.MethodPut, path, map[string]any{"Volumes": []map[string]any{{
				"ID": vol["ID"], "Name": vol["Name"], "Namespace": vol["Namespace"], "PluginID": vol["PluginID"],
				"ExternalID": vol["ExternalID"], "RequestedCapabilities": vol["RequestedCapabilities"],
				"Secrets": map[string]string{"token": "token-" + strings.ReplaceAll(kindsByHand, " ", "-")},
			}}})
		}

		if res := cli.run(root, "diff", "--detailed-exitcode"); res.code != 2 {
			t.Errorf("diff after the changes by hand: exit code %d, want 2\n%s", res.code, res.output())
		}

		// A stack whose files did not change is not sent, drifted or not:
		// the plan shows drift with --full only, and so the apply that sets
		// it back needs --full too.
		if res := cli.run(root, "plan", "--detailed-exitcode"); res.code != 0 {
			t.Errorf("the plan without --full after the changes by hand: exit code %d, want 0 (nothing sent)\n%s", res.code, res.output())
		}
		p := cli.plan(2, root, "--full")
		drift := p.drift()
		t.Logf("the drift of the plan: %v", drift)
		want := map[string][]string{
			"workbook-cluster": {"acl-role", "acl-auth-method", "scheduler-config", "kv-entry"},
			"workbook-apps":    {"network-policy"},
		}
		if volume {
			want["workbook-apps"] = append(want["workbook-apps"], "volume")
		}
		for release, kinds := range want {
			for _, k := range kinds {
				if len(drift[release][k]) == 0 {
					t.Errorf("the plan reports no drift of the %s of the release %s", k, release)
				}
			}
		}
		for release, kinds := range drift {
			for k, names := range kinds {
				if !slices.Contains(want[release], k) {
					t.Errorf("the plan reports drift of the %s %v of the release %s, which nothing changed", k, names, release)
				}
			}
		}
		if slices.ContainsFunc(drift["workbook-cluster"]["kv-entry"], func(n string) bool { return strings.Contains(n, "dark-mode") }) {
			t.Error("a create-only key changed by hand is drift")
		}
		if t.Failed() {
			t.Logf("the plan:\n%s", p.raw)
		}

		res := cli.want(0, root, "apply", "--yes", "--full")
		noSecrets(t, "the apply", res.output())
		cli.plan(0, root, "--full")
		checkKinds(t, h, kindsWant{darkMode: "true", volume: volume}, example)
	})

	// C. Import: the releases are uninstalled with their objects kept, the
	// import writes them into a new workbook, whose plan changes nothing but
	// the owner marks of the job; its apply takes them over unchanged. Then
	// the example workbook takes them back the same way.
	t.Run("import", func(t *testing.T) {
		cli.t = t
		h.t = t

		orphan(t, h, stacks)

		imported := t.TempDir()
		writeFile(t, imported, "workbook.hcl", "workbook {\n  name    = \"kinds-import\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")
		var log strings.Builder
		for _, args := range [][]string{
			{"import"},
			{"import", "--kind", "variable"},
			{"import", "--kind", "scheduler-config,autopilot-config"},
			{"import", "--kind", "kv-entry"},
		} {
			res := cli.want(0, imported, args...)
			fmt.Fprintf(&log, "$ workbook %s\n%s", strings.Join(args, " "), res.output())
		}
		t.Logf("the import:\n%s", log.String())
		noSecrets(t, "the import", log.String())
		if !strings.Contains(log.String(), "NORCA_AUTH_SSO_CLIENT_SECRET") {
			t.Error("finding: the import does not name the variable NORCA_AUTH_SSO_CLIENT_SECRET of the client secret of sso")
		}
		// doc/workbook.md: the servers never return the secrets of a
		// volume; it is written without them, with a warning that names
		// the variables a secrets block would read.
		if volume && !strings.Contains(log.String(), "NORCA_VOLUME_APPS_KINDS_DATA_<KEY>") {
			t.Error("finding: the import does not warn that the volume is written without its secrets " +
				"(no NORCA_VOLUME_APPS_KINDS_DATA_<KEY> in its output)")
		}
		// doc/workbook.md: a job a release of Rigger installed has no HCL
		// source on the servers; the import lists it and leaves it.
		if !strings.Contains(log.String(), "job apps/api: the servers keep no HCL source of it") {
			t.Error("finding: the import does not list the job apps/api, which a Rigger release installed, as left without source")
		}

		patterns := []string{
			"cluster/namespaces/apps.namespace.hcl", "cluster/namespaces/web.namespace.hcl",
			"cluster/quotas/apps-quota.quota.hcl", "cluster/node-pools/apps.pool.hcl",
			"cluster/acl/policies/apps-developer.acl.hcl", "cluster/acl/roles/apps-developer.role.hcl",
			"cluster/acl/auth-methods/sso.auth.hcl", "cluster/acl/binding-rules/*.binding.hcl",
			"cluster/network-policies/no-metadata.admin-network.hcl", "cluster/admission-policies/apps-baseline.admission.hcl",
			"cluster/object-kinds/database-example-com.kind.hcl",
			"cluster/operator/default.scheduler.hcl", "cluster/operator/default.autopilot.hcl",
			"namespaces/apps/variables/*.var.hcl",
			"namespaces/apps/objects/orders-db.object.hcl", "namespaces/apps/services/billing.external.hcl",
			"namespaces/apps/network-policies/api-ingress.network.hcl", "namespaces/apps/intentions/*.intention.hcl",
			"namespaces/web/variables/*.var.hcl",
			"kv/_kv.hcl", "kv/app/db.json", "kv/feature/dark-mode",
		}
		if volume {
			patterns = append(patterns, "namespaces/apps/volumes/"+kindsVolumeID+".volume.hcl")
		}
		for _, p := range patterns {
			if matches, _ := filepath.Glob(filepath.Join(imported, filepath.FromSlash(p))); len(matches) == 0 {
				t.Errorf("finding: the import wrote no %s", p)
			}
		}
		// A job whose HCL source the servers do not keep is left for a
		// person to write (a job a Rigger release registered has none): its
		// file is taken from the example, as the import says, so that the
		// rest of the step has every kind.
		if _, err := os.Stat(filepath.Join(imported, "namespaces", "apps", "jobs", "api.norca.hcl")); err != nil {
			writeFile(t, imported, "namespaces/apps/jobs/api.norca.hcl", kindsJob)
		}
		files := map[string]string{}
		if err := filepath.WalkDir(imported, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(imported, p)
			files[filepath.ToSlash(rel)] = string(data)
			noSecrets(t, rel, string(data))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		names := slices.Sorted(maps.Keys(files))
		t.Logf("the imported files: %s", strings.Join(names, " "))
		// The files of a finding, to read with it.
		showFiles := func(t *testing.T, part string) {
			t.Helper()
			for _, n := range names {
				if strings.Contains(n, part) {
					t.Logf("%s:\n%s", n, files[n])
				}
			}
		}
		if volume {
			showFiles(t, "/volumes/")
		}

		cli.want(0, imported, "validate")

		// The plan of the imported workbook takes over every object as it is:
		// a difference is a finding of the release engine or the import.
		res := cli.run(imported, "plan", "--detailed-exitcode", "--format", "json")
		if res.code != 0 && res.code != 2 {
			t.Fatalf("the plan of the imported workbook: exit code %d\n%s", res.code, res.output())
		}
		var p kindsPlan
		if err := json.Unmarshal([]byte(res.stdout), &p); err != nil {
			t.Fatalf("the plan of the imported workbook: %v\n%s", err, res.output())
		}
		// An object the plan updates without a diff: read before the apply,
		// compared after it.
		type objectUpdate struct {
			path, release string
			before        map[string]any
		}
		var objects []objectUpdate
		for _, s := range p.Stacks {
			if s.Plan == nil {
				t.Errorf("finding: the imported stack %s has no plan (%s)", s.Stack, s.Blocked)
				continue
			}
			for _, r := range s.Plan.Releases {
				for _, ch := range r.Changes {
					switch {
					case ch.Error != "":
						t.Errorf("finding: the servers refuse the takeover of the %s %s: %s", ch.Kind, ch.Name, ch.Error)
					case ch.Action == "unchanged" || ch.Action == "adopt":
					case ch.Kind == "job" && ch.Action == "update" && ownerMarksOnly(ch.Diff):
						t.Logf("the job %s gets the owner marks: %s", ch.Name, strings.Join(ch.Diff, " | "))
					case ch.Kind == "object" && ch.Action == "update" && len(ch.Diff) == 0:
						// The plan shows no diff of an object: what the apply
						// changes is compared below.
						u := objectUpdate{path: "/v1/object/" + ch.Name + "?namespace=" + r.Release.Namespace, release: r.Release.Name}
						h.read(u.path, &u.before)
						objects = append(objects, u)
					default:
						t.Errorf("finding: the plan of the imported workbook would %s the %s %s of the release %s/%s: %s",
							ch.Action, ch.Kind, ch.Name, r.Release.Namespace, r.Release.Name, strings.Join(ch.Diff, " | "))
						showFiles(t, ch.Name[strings.LastIndex(ch.Name, "/")+1:])
					}
				}
			}
		}
		if t.Failed() {
			t.Logf("the plan of the imported workbook:\n%s", res.output())
		}

		// The objects belong to no release: the servers refuse to take them
		// over unless the run asks for it.
		if res := cli.run(imported, "apply", "--yes"); res.code == 0 || !strings.Contains(res.output(), "--adopt") {
			t.Errorf("the apply of the imported workbook without --adopt: exit code %d, want a refusal that names --adopt\n%s", res.code, res.output())
		}
		cli.want(0, imported, "apply", "--yes", "--adopt")
		// An object the plan updated may only have got the owner reference
		// of its release (the owner marks of a job, for an object).
		for _, u := range objects {
			var after map[string]any
			h.read(u.path, &after)
			owners := fmt.Sprint(after["Owners"])
			same := true
			for _, k := range []string{"Labels", "Spec", "Status", "Generation", "ManagedBy", "Finalizers"} {
				same = same && fmt.Sprint(after[k]) == fmt.Sprint(u.before[k])
			}
			if !same || u.before["Owners"] != nil || !strings.Contains(owners, "rigger.norca.io/Release") ||
				!strings.Contains(owners, u.release) {
				t.Errorf("finding: the takeover updated %s beyond the owner reference of its release:\nbefore %v\nafter  %v",
					u.path, u.before, after)
				continue
			}
			t.Logf("%s: the plan shows an update without a diff; the apply only added the owner reference %s", u.path, owners)
		}
		if res := cli.run(imported, "plan", "--detailed-exitcode"); res.code != 0 {
			t.Errorf("finding: the plan after the takeover of the imported workbook: exit code %d\n%s", res.code, res.output())
		}
		checkKinds(t, h, kindsWant{darkMode: "true", volume: volume}, example)

		// The example workbook takes the platform back.
		orphan(t, h, cli.plan(0, imported).stacks())
		cli.want(0, root, "apply", "--yes", "--adopt")
		if res := cli.run(root, "plan", "--detailed-exitcode"); res.code != 0 {
			t.Errorf("finding: the plan after the takeover by the example workbook: exit code %d\n%s", res.code, res.output())
		}
		checkKinds(t, h, kindsWant{darkMode: "true", volume: volume}, example)
	})

	// D. Removal: the files of every kind go (the written stack and its
	// namespace stay). Without --prune the run is blocked and nothing goes;
	// --prune alone is blocked by the job, the Variables, the volume and the
	// keys; with --prune-jobs and --prune-data the objects go, the volume is
	// deregistered, and the scheduler and autopilot configuration keep their
	// values.
	t.Run("remove", func(t *testing.T) {
		cli.t = t
		h.t = t

		// The example workbook owns the platform (also when the import
		// stopped half way, which leaves objects no release owns).
		cli.want(0, root, "apply", "--yes", "--adopt")
		cli.plan(0, root)

		for _, dir := range []string{"cluster", "namespaces/apps", "kv"} {
			if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(dir))); err != nil {
				t.Fatal(err)
			}
		}
		writeFile(t, root, "cluster/namespaces/web.namespace.hcl", "namespace \"web\" {\n  description = \"The settings the written stack web-settings keeps\"\n}\n")
		// The stack order names only stacks of the workbook: the one of the
		// removed namespace goes from it.
		writeFile(t, root, "workbook.hcl", "workbook {\n  name        = \"example\"\n  version     = \"norca.io/workbook/v1alpha1\"\n  environment = \"dev\"\n}\n")

		still := func(what string) {
			t.Helper()
			for _, path := range []string{"/v1/acl/role/name/apps-developer", "/v1/job/api?namespace=apps", "/v1/var/apps/api/config?namespace=apps"} {
				if code, body := h.get(path); code != http.StatusOK {
					t.Fatalf("%s removed %s: %d %s", what, path, code, body)
				}
			}
			if _, keys := h.kv(); keys["app/db.json"] == "" {
				t.Fatalf("%s removed the key app/db.json", what)
			}
			if volume {
				if code, body := h.get("/v1/volume/csi/" + kindsVolumeID + "?namespace=apps"); code != http.StatusOK {
					t.Fatalf("%s deregistered the volume: %d %s", what, code, body)
				}
			}
		}

		if res := cli.run(root, "plan", "--detailed-exitcode"); res.code != 3 || !strings.Contains(res.output(), "--prune") {
			t.Errorf("the plan of the removal without --prune: exit code %d, want 3 and the flag named\n%s", res.code, res.output())
		}
		if res := cli.run(root, "apply", "--yes"); res.code != 3 || !strings.Contains(res.output(), "needs --prune") {
			t.Errorf("the apply of the removal without --prune: exit code %d, want 3\n%s", res.code, res.output())
		}
		still("an apply without --prune")
		res := cli.run(root, "apply", "--yes", "--prune")
		if out := res.output(); res.code != 3 || !strings.Contains(out, "--prune-data") || !strings.Contains(out, "--prune-jobs") {
			t.Errorf("the apply of the removal with --prune only: exit code %d, want 3 with --prune-data and --prune-jobs named\n%s", res.code, out)
		}
		still("an apply with --prune only")

		res = cli.want(0, root, "apply", "--yes", "--prune", "--prune-jobs", "--prune-data")
		t.Logf("the removal:\n%s", tail(res.output()))

		for _, path := range []string{
			"/v1/namespace/apps", "/v1/quota/apps-quota", "/v1/node/pool/apps", "/v1/acl/policy/apps-developer",
			"/v1/acl/role/name/apps-developer", "/v1/acl/auth-method/sso", "/v1/admin-network-policy/no-metadata",
			"/v1/admission-policy/apps-baseline", "/v1/object-kind/example.com/Database",
		} {
			if code, body := h.get(path); code != http.StatusNotFound {
				t.Errorf("%s is still there after the removal: %d %s", path, code, body)
			}
		}
		var rules []map[string]any
		h.read("/v1/acl/binding-rules", &rules)
		for _, r := range rules {
			if r["AuthMethod"] == "sso" {
				t.Errorf("the binding rule of sso is still there: %v", r)
			}
		}
		var volumes []map[string]any
		h.read("/v1/volumes?namespace=*&type=csi", &volumes)
		for _, v := range volumes {
			if v["ID"] == kindsVolumeID {
				t.Errorf("the volume is still registered: %v", v)
			}
		}
		if _, keys := h.kv(); len(keys) != 0 {
			t.Errorf("keys of the workbook are still there: %v", keys)
		}
		if code, _ := h.get("/v1/var/web/settings?namespace=web"); code != http.StatusOK {
			t.Error("the Variable of the written stack went too")
		}
		// The removed files leave the values of the operator configuration.
		checkOperator(t, h)

		cli.plan(0, root)
	})
}
