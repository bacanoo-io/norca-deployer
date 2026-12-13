// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fedRegionPlan is a plan of the regional mode for the region us, whose
// origin is eu, with an ACL policy of its own and a client.
const fedRegionPlan = `
metadata: {name: prod, region: us}
release: {version: v0.2.0}
security:
  tls_enabled: true
  acl:
    enabled: true
    auto_bootstrap: true
    policies:
      - name: audit
        rules_file: bridge.hcl
  pki:
    spiffe: {enabled: true, trust_domain: fed.example.com}
federation:
  origin: eu
  regions: [eu, us]
  cidrs: [10.9.0.0/16]
tuning:
  apply_firewall_rules: true
  firewall:
    cluster_cidrs: [10.8.0.0/24]
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - {host: 10.0.0.2, hostname: c1}
`

// The servers open RPC, Serf (tcp and udp) and the bus leaf port to
// federation.cidrs; the clients open nothing to them, and a plan outside
// the mode opens nothing to them either.
func TestFederationFirewallRules(t *testing.T) {
	r, server, _ := bootstrapRunner(t, fedRegionPlan)
	c := &r.plan.Inventory.Clients[0]
	client := &target{node: c, paths: storage.ResolveNodePaths(c, r.plan)}

	federationRules := func(tg *target) []string {
		var out []string
		for _, rule := range r.firewallSpec(tg).Rules() {
			if rule.Source == "10.9.0.0/16" {
				out = append(out, rule.ID())
			}
		}
		return out
	}
	want := []string{
		"norca:4647/tcp:10.9.0.0/16",
		"norca:4648/tcp:10.9.0.0/16",
		"norca:4648/udp:10.9.0.0/16",
		"norca:4652/tcp:10.9.0.0/16",
	}
	if got := federationRules(server); !slices.Equal(got, want) {
		t.Fatalf("server rules for the federation: %v, want %v", got, want)
	}
	if got := federationRules(client); len(got) != 0 {
		t.Fatalf("client rules for the federation: %v", got)
	}
	// cluster_cidrs keeps its own rules, and gets no leaf port.
	var cluster []string
	for _, rule := range r.firewallSpec(server).Rules() {
		if rule.Source == "10.8.0.0/24" {
			cluster = append(cluster, rule.ID())
		}
	}
	if !slices.Contains(cluster, "norca:4647/tcp:10.8.0.0/24") || slices.Contains(cluster, "norca:4652/tcp:10.8.0.0/24") {
		t.Fatalf("cluster rules %v", cluster)
	}

	// Outside the mode, cidrs alone opens nothing.
	r.plan.Federation.Origin = ""
	if got := federationRules(server); len(got) != 0 {
		t.Fatalf("server rules outside the mode: %v", got)
	}
}

// fedSecretPath is the secret of the binding's token, as the API is asked:
// norca-system/gitops/federation/token, below the secrets of the Binding
// federation.
const fedSecretPath = "/v1/secret/gitops/federation/token?namespace=norca-system"

// fedBindingPath is the Binding object federation of norca-system, as the
// API is asked.
const fedBindingPath = "/v1/object/gitops.norca.io/Binding/federation"

// fedCluster answers the first server of a region of the regional mode: the
// ACL bootstrap, the token check, the ACL policies and tokens, the secret of
// the binding's token and the Binding object federation.
type fedCluster struct {
	conn   *connector.FakeConnector
	calls  []string
	bodies map[string]string
	// valid are the tokens the cluster accepts, by secret, with their
	// accessor ("" for the management token).
	valid map[string]string
	// secret holds the items of norca-system/gitops/federation/token; nil:
	// none.
	secret map[string]string
	// failSecretWrite answers the write of the secret with an error that
	// echoes the request.
	failSecretWrite bool
	created         int

	// binding is the Binding object federation of norca-system as stored
	// (nil: none), at the modify index bindingIndex.
	binding      map[string]any
	bindingIndex uint64
	// bindingRaces is the number of Binding writes that lose the
	// check-and-set to a writer of the spec, who adds a label.
	bindingRaces int
	// noBindingKind answers the Binding writes as a cluster where the kind
	// is not registered.
	noBindingKind bool
}

// answerBinding answers the read and the check-and-set write of the Binding
// object federation of norca-system.
func (c *fedCluster) answerBinding(method, path, body string) string {
	u, err := url.Parse(path)
	if err != nil || u.Query().Get("namespace") != "norca-system" {
		return "< HTTP/1.1 404 Not Found\nobject not found"
	}
	switch method {
	case "GET":
		if c.binding == nil {
			return "< HTTP/1.1 404 Not Found\nobject not found"
		}
		data, _ := json.Marshal(c.binding)
		return "< HTTP/1.1 200 OK\n" + string(data)
	case "PUT":
		if c.noBindingKind {
			return "< HTTP/1.1 404 Not Found\nobject kind \"gitops.norca.io/Binding\" not found"
		}
		if u.Query().Get("cas") != fmt.Sprint(c.bindingIndex) {
			return "< HTTP/1.1 409 Conflict\nCAS mismatch"
		}
		if c.bindingRaces > 0 {
			c.bindingRaces--
			c.bindingIndex++
			c.binding["ModifyIndex"] = c.bindingIndex
			c.binding["Labels"] = map[string]any{"team": "ops"}
			return "< HTTP/1.1 409 Conflict\nCAS mismatch"
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(body), &obj); err != nil {
			return "< HTTP/1.1 400 Bad Request\n" + err.Error()
		}
		delete(obj, "Status") // a write of the spec leaves the status
		if c.binding != nil {
			obj["Status"] = c.binding["Status"]
		}
		c.bindingIndex++
		obj["ModifyIndex"] = c.bindingIndex
		c.binding = obj
		data, _ := json.Marshal(obj)
		return "< HTTP/1.1 200 OK\n" + string(data)
	}
	return "< HTTP/1.1 405 Method Not Allowed\n"
}

func newFedCluster() *fedCluster {
	c := &fedCluster{bodies: map[string]string{}, valid: map[string]string{}}
	c.conn = connector.NewFakeConnector()
	c.conn.Handler = c.answer
	return c
}

func (c *fedCluster) answer(cmd string) (string, error, bool) {
	body := string(c.conn.Files[cliStateDir+"/cli.body"])
	switch {
	case strings.Contains(cmd, "'acl' 'bootstrap'"):
		c.calls = append(c.calls, "acl bootstrap")
		secret := strings.TrimSpace(body)
		c.valid[secret] = ""
		return fmt.Sprintf(`{"AccessorID": "mgmt", "SecretID": %q}`, secret), nil, true
	case strings.Contains(cmd, "'acl' 'token' 'self'"):
		env := string(c.conn.Files[cliStateDir+"/cli.env"])
		for token := range c.valid {
			if strings.Contains(env, "NORCA_TOKEN='"+token+"'") {
				return `{"Type": "management"}`, nil, true
			}
		}
		return "Error: ACL token not found", errors.New("exit 1"), true
	}
	m := apiCallRe.FindStringSubmatch(cmd)
	if m == nil {
		return "", nil, true
	}
	call := m[1] + " " + m[2]
	c.calls = append(c.calls, call)
	c.bodies[call] = body
	switch {
	case m[1] == "GET" && strings.HasPrefix(m[2], "/v1/namespace/"):
		return "< HTTP/1.1 404 Not Found\nnamespace not found", nil, true
	case strings.HasPrefix(m[2], fedBindingPath+"?"):
		return c.answerBinding(m[1], m[2], body), nil, true
	case call == "GET "+fedSecretPath:
		if c.secret == nil {
			return "< HTTP/1.1 404 Not Found\nsecret not found", nil, true
		}
		data, _ := json.Marshal(map[string]any{"Secret": map[string]any{"Path": "gitops/federation/token"}, "Version": 1, "Items": c.secret})
		return "< HTTP/1.1 200 OK\n" + string(data), nil, true
	case call == "POST /v1/acl/token":
		c.created++
		secret := fmt.Sprintf("00000000-0000-4000-8000-%012d", c.created)
		accessor := fmt.Sprintf("acc-%d", c.created)
		c.valid[secret] = accessor
		return fmt.Sprintf("< HTTP/1.1 200 OK\n{\"AccessorID\": %q, \"SecretID\": %q, \"Type\": \"management\"}", accessor, secret), nil, true
	case call == "PUT "+fedSecretPath:
		if c.failSecretWrite {
			return "< HTTP/1.1 500 Internal Server Error\ncan't write " + body, nil, true
		}
		var b struct{ Items map[string]string }
		_ = json.Unmarshal([]byte(body), &b) // a body that is no secret leaves no items
		if len(b.Items) == 0 {
			return "< HTTP/1.1 400 Bad Request\nsecret write requires Items or Meta", nil, true
		}
		c.secret = b.Items
	case m[1] == "DELETE" && strings.HasPrefix(m[2], "/v1/acl/token/"):
		accessor := strings.TrimPrefix(m[2], "/v1/acl/token/")
		for secret, acc := range c.valid {
			if acc == accessor {
				delete(c.valid, secret)
			}
		}
	}
	return "< HTTP/1.1 200 OK\n{}", nil, true
}

// count counts the calls that start with prefix.
func (c *fedCluster) count(prefix string) int {
	n := 0
	for _, call := range c.calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

// fedRunner is bootstrapRunner of fedRegionPlan on a fedCluster whose
// management token is mgmt.
func fedRunner(t *testing.T) (*Runner, *target, *fedCluster) {
	t.Helper()
	r, first, _ := bootstrapRunner(t, fedRegionPlan)
	cluster := newFedCluster()
	cluster.valid[mgmtToken] = ""
	first.conn = cluster.conn
	return r, first, cluster
}

const mgmtToken = "11111111-1111-4111-8111-111111111111"

// The first apply creates the policy, a management token named
// federation-binding and the secret norca-system/gitops/federation/token
// with it; the next apply creates none of them while the cluster accepts the
// stored token, and no token reaches the output.
func TestFederationBindingTokenCreatedOnce(t *testing.T) {
	r, first, cluster := fedRunner(t)
	out := captureStdout(t, func() {
		if err := r.applyFederationBinding(first, mgmtToken); err != nil {
			t.Fatal(err)
		}
	})

	var policy struct{ Name, Description, Rules string }
	if err := json.Unmarshal([]byte(cluster.bodies["POST /v1/acl/policy/federation-binding"]), &policy); err != nil {
		t.Fatalf("policy body: %v (calls %q)", err, cluster.calls)
	}
	if policy.Name != "federation-binding" {
		t.Fatalf("policy name %q", policy.Name)
	}
	for _, rule := range []string{
		"federation {\n  policy = \"read\"\n}",
		"namespace \"*\" {\n  policy = \"write\"\n}",
		"node_pool \"*\" {\n  policy = \"write\"\n}",
		"operator {\n  policy = \"write\"\n}",
		"quota {\n  policy = \"write\"\n}",
	} {
		if !strings.Contains(policy.Rules, rule) {
			t.Errorf("the policy lacks %q:\n%s", rule, policy.Rules)
		}
	}

	var token struct {
		Name, Type string
		Policies   []string
	}
	if err := json.Unmarshal([]byte(cluster.bodies["POST /v1/acl/token"]), &token); err != nil {
		t.Fatalf("token body: %v (calls %q)", err, cluster.calls)
	}
	if token.Name != "federation-binding" || token.Type != "management" || len(token.Policies) != 0 {
		t.Fatalf("token request %+v", token)
	}
	stored := cluster.secret[config.SecretTokenItem]
	if stored != "00000000-0000-4000-8000-000000000001" || len(cluster.secret) != 1 {
		t.Fatalf("secret items %v", cluster.secret)
	}
	if strings.Contains(out, stored) {
		t.Fatalf("the token is in the output:\n%s", out)
	}
	wantCalls := []string{
		"POST /v1/acl/policy/federation-binding",
		"GET " + fedSecretPath,
		"POST /v1/acl/token",
		"PUT " + fedSecretPath,
	}
	if !slices.Equal(cluster.calls, wantCalls) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(cluster.calls, "\n"), strings.Join(wantCalls, "\n"))
	}

	// The next apply: the policy is unchanged and the stored token is
	// accepted, so nothing is written.
	cluster.calls = nil
	out = captureStdout(t, func() {
		if err := r.applyFederationBinding(first, mgmtToken); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Equal(cluster.calls, []string{"GET " + fedSecretPath}) {
		t.Fatalf("second apply calls: %q", cluster.calls)
	}
	if cluster.created != 1 || cluster.secret[config.SecretTokenItem] != stored {
		t.Fatalf("second apply made a token: created %d, secret %v", cluster.created, cluster.secret)
	}
	if strings.Contains(out, stored) {
		t.Fatalf("the token is in the output:\n%s", out)
	}
}

// A stored token the cluster no longer accepts (deleted, or a new cluster
// with the same secret store) is replaced: a new token, and the secret is
// overwritten with it.
func TestFederationBindingTokenRejectedIsReplaced(t *testing.T) {
	r, first, cluster := fedRunner(t)
	if err := r.applyFederationBinding(first, mgmtToken); err != nil {
		t.Fatal(err)
	}
	old := cluster.secret[config.SecretTokenItem]
	delete(cluster.valid, old)

	cluster.calls = nil
	if err := r.applyFederationBinding(first, mgmtToken); err != nil {
		t.Fatal(err)
	}
	renewed := cluster.secret[config.SecretTokenItem]
	if cluster.created != 2 || renewed == old || renewed == "" {
		t.Fatalf("created %d, secret %q (old %q)", cluster.created, renewed, old)
	}
	if _, ok := cluster.valid[renewed]; !ok {
		t.Fatalf("the stored token %q is not one the cluster made", renewed)
	}
	if cluster.count("PUT "+fedSecretPath) != 1 || cluster.count("POST /v1/acl/token") != 1 {
		t.Fatalf("calls %q", cluster.calls)
	}

	// A secret without the token item is no stored token either.
	cluster.secret = map[string]string{"other": "x"}
	if err := r.applyFederationBinding(first, mgmtToken); err != nil {
		t.Fatal(err)
	}
	if cluster.created != 3 || cluster.secret[config.SecretTokenItem] == "" {
		t.Fatalf("created %d, secret %v", cluster.created, cluster.secret)
	}
}

// When the secret can't be written the token just made is deleted again, so
// that no unused management token is left, and the error holds no token.
func TestFederationBindingTokenSecretWriteFails(t *testing.T) {
	r, first, cluster := fedRunner(t)
	cluster.failSecretWrite = true
	err := r.applyFederationBinding(first, mgmtToken)
	if err == nil {
		t.Fatal("a failed secret write passed")
	}
	made := "00000000-0000-4000-8000-000000000001"
	if strings.Contains(err.Error(), made) {
		t.Fatalf("the token is in the error: %v", err)
	}
	if _, ok := cluster.valid[made]; ok || cluster.count("DELETE /v1/acl/token/acc-1") != 1 {
		t.Fatalf("the token made was not deleted: calls %q", cluster.calls)
	}
}

// A plan outside the regional mode makes no binding token, and without the
// management token the step only warns.
func TestFederationBindingTokenSkipped(t *testing.T) {
	r, first, cluster := fedRunner(t)
	r.plan.Federation.Origin = ""
	if err := r.applyFederationBinding(first, mgmtToken); err != nil || len(cluster.calls) != 0 {
		t.Fatalf("outside the mode: err %v, calls %q", err, cluster.calls)
	}

	r, first, cluster = fedRunner(t)
	out := captureStdout(t, func() {
		if err := r.applyFederationBinding(first, ""); err != nil {
			t.Fatal(err)
		}
	})
	if len(cluster.calls) != 0 || !strings.Contains(out, "[WARN]") {
		t.Fatalf("without a management token: calls %q, output %q", cluster.calls, out)
	}
}

// fedBindingRunner is fedRunner whose plan trusts the key of keys/fed.pub,
// returned as PEM: apply writes the Binding federation.
func fedBindingRunner(t *testing.T) (*Runner, *target, *fedCluster, string) {
	t.Helper()
	r, first, cluster := fedRunner(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	path := filepath.Join(r.plan.BaseDir(), "keys", "fed.pub")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(keyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	r.plan.Federation.TrustedKeys = []string{"keys/fed.pub"}
	return r, first, cluster, keyPEM
}

// writeBindingObject runs applyFederationBindingObject with the management
// token, its output captured.
func writeBindingObject(t *testing.T, r *Runner, first *target) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() { err = r.applyFederationBindingObject(first.cli(r, mgmtToken)) })
	return out, err
}

// bindingSpecJSON is the spec of the stored Binding as JSON, its keys
// sorted.
func bindingSpecJSON(t *testing.T, c *fedCluster) string {
	t.Helper()
	data, err := json.Marshal(c.binding["Spec"])
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The first apply creates the Binding federation of norca-system with the
// trusted keys of the plan, the mode apply, prune and the token secret the
// deployer stores; an apply that changes nothing writes nothing.
func TestFederationBindingObjectWritten(t *testing.T) {
	r, first, cluster, key := fedBindingRunner(t)
	out, err := writeBindingObject(t, r, first)
	if err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{
		"GET " + fedBindingPath + "?namespace=norca-system",
		"PUT " + fedBindingPath + "?cas=0&namespace=norca-system",
	}
	if !slices.Equal(cluster.calls, wantCalls) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(cluster.calls, "\n"), strings.Join(wantCalls, "\n"))
	}
	for k, v := range map[string]string{"Group": "gitops.norca.io", "Kind": "Binding", "Namespace": "norca-system", "Name": "federation"} {
		if cluster.binding[k] != v {
			t.Errorf("%s %v, want %q", k, cluster.binding[k], v)
		}
	}
	keyJSON, _ := json.Marshal(key)
	want := `{"federation":{"trusted_keys":[` + string(keyJSON) + `]},"policy":{"mode":"apply","prune":true},"tokens":{"default":"gitops/federation/token"}}`
	if got := bindingSpecJSON(t, cluster); got != want {
		t.Fatalf("spec:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(out, "[OK]") || !strings.Contains(out, "norca-system/federation") {
		t.Fatalf("output %q", out)
	}

	// Unchanged: read, not written.
	cluster.calls = nil
	out, err = writeBindingObject(t, r, first)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cluster.calls, wantCalls[:1]) {
		t.Fatalf("second apply calls %q", cluster.calls)
	}
	if !strings.Contains(out, "unchanged") {
		t.Fatalf("second apply output %q", out)
	}
}

// A write sets only the keys of the plan: the trusted keys, the policy mode,
// prune (true over a person's false) and the token secret. The requests
// (sync_request, prune_guarded_request), the other keys of the spec, the
// labels and an adopt = true a person set are kept; the plan's adopt = true
// is written, its false leaves adopt as it is. A Binding the person changed
// only in kept keys is not written.
func TestFederationBindingObjectKeepsTheObject(t *testing.T) {
	r, first, cluster, key := fedBindingRunner(t)
	cluster.bindingIndex = 7
	cluster.binding = map[string]any{
		"Group": "gitops.norca.io", "Kind": "Binding", "Namespace": "norca-system", "Name": "federation",
		"Labels": map[string]any{"owner": "platform"},
		"Spec": map[string]any{
			"federation":            map[string]any{"trusted_keys": []any{"old key"}, "adopt": true},
			"policy":                map[string]any{"mode": "apply", "prune": false, "max_failures": 5},
			"tokens":                map[string]any{"default": "gitops/federation/token"},
			"sync_request":          "2026-12-12T10:00:00Z",
			"prune_guarded_request": "2026-12-12T11:00:00Z",
			"paused":                false,
		},
		"Status":      map[string]any{"phase": "InSync"},
		"ModifyIndex": 7,
	}
	r.plan.Federation.ApplyMode = config.GitOpsModePlanOnly
	if _, err := writeBindingObject(t, r, first); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cluster.calls, []string{
		"GET " + fedBindingPath + "?namespace=norca-system",
		"PUT " + fedBindingPath + "?cas=7&namespace=norca-system",
	}) {
		t.Fatalf("calls %q", cluster.calls)
	}
	keyJSON, _ := json.Marshal(key)
	want := `{"federation":{"adopt":true,"trusted_keys":[` + string(keyJSON) + `]},` +
		`"paused":false,"policy":{"max_failures":5,"mode":"plan-only","prune":true},` +
		`"prune_guarded_request":"2026-12-12T11:00:00Z","sync_request":"2026-12-12T10:00:00Z",` +
		`"tokens":{"default":"gitops/federation/token"}}`
	if got := bindingSpecJSON(t, cluster); got != want {
		t.Fatalf("spec:\n%s\nwant:\n%s", got, want)
	}
	if labels, _ := cluster.binding["Labels"].(map[string]any); labels["owner"] != "platform" {
		t.Fatalf("labels %v", cluster.binding["Labels"])
	}

	// A person sets a new sync_request and turns adopt off: the next apply
	// writes nothing.
	spec := cluster.binding["Spec"].(map[string]any)
	spec["sync_request"] = "2026-12-12T12:00:00Z"
	spec["federation"].(map[string]any)["adopt"] = false
	cluster.calls = nil
	if _, err := writeBindingObject(t, r, first); err != nil {
		t.Fatal(err)
	}
	if len(cluster.calls) != 1 {
		t.Fatalf("calls after a person's change %q", cluster.calls)
	}

	// adopt = true in the plan is written over the person's false.
	r.plan.Federation.Adopt = true
	cluster.calls = nil
	if _, err := writeBindingObject(t, r, first); err != nil {
		t.Fatal(err)
	}
	spec = cluster.binding["Spec"].(map[string]any)
	if adopt := spec["federation"].(map[string]any)["adopt"]; adopt != true || spec["sync_request"] != "2026-12-12T12:00:00Z" || len(cluster.calls) != 2 {
		t.Fatalf("adopt %v, sync_request %v, calls %q", adopt, spec["sync_request"], cluster.calls)
	}
}

// A write that loses the check-and-set reads the object again and writes
// over what the other writer left, up to five writes; when all five lose,
// it is an error.
func TestFederationBindingObjectConflict(t *testing.T) {
	r, first, cluster, _ := fedBindingRunner(t)
	if _, err := writeBindingObject(t, r, first); err != nil {
		t.Fatal(err)
	}
	r.plan.Federation.ApplyMode = config.GitOpsModePlanOnly
	cluster.bindingRaces = 1
	cluster.calls = nil
	if _, err := writeBindingObject(t, r, first); err != nil {
		t.Fatal(err)
	}
	if cluster.count("GET ") != 2 || cluster.count("PUT ") != 2 {
		t.Fatalf("calls %q", cluster.calls)
	}
	labels, _ := cluster.binding["Labels"].(map[string]any)
	policy, _ := cluster.binding["Spec"].(map[string]any)["policy"].(map[string]any)
	if labels["team"] != "ops" || policy["mode"] != "plan-only" {
		t.Fatalf("labels %v, policy %v", labels, policy)
	}

	// Four lost writes: the fifth, after a fresh read, is made.
	r.plan.Federation.ApplyMode = config.GitOpsModeApply
	cluster.bindingRaces = 4
	cluster.calls = nil
	if _, err := writeBindingObject(t, r, first); err != nil {
		t.Fatal(err)
	}
	if cluster.count("GET ") != 5 || cluster.count("PUT ") != 5 {
		t.Fatalf("calls %q", cluster.calls)
	}

	r.plan.Federation.ApplyMode = config.GitOpsModePlanOnly
	cluster.bindingRaces = 5
	cluster.calls = nil
	_, err := writeBindingObject(t, r, first)
	if err == nil || !strings.Contains(err.Error(), "norca-system/federation") || !strings.Contains(err.Error(), "5 times") {
		t.Fatalf("five lost writes: %v", err)
	}
	if cluster.count("GET ") != 5 || cluster.count("PUT ") != 5 {
		t.Fatalf("calls %q", cluster.calls)
	}
}

// Without trusted keys, or outside the regional mode, nothing is read or
// written: the plan leaves the Binding to whoever writes it.
func TestFederationBindingObjectNotWritten(t *testing.T) {
	r, first, cluster, _ := fedBindingRunner(t)
	r.plan.Federation.TrustedKeys = nil
	if _, err := writeBindingObject(t, r, first); err != nil || len(cluster.calls) != 0 {
		t.Fatalf("no trusted keys: err %v, calls %q", err, cluster.calls)
	}
	out := captureStdout(t, func() {
		if err := r.deployFederationBinding(first, ""); err != nil {
			t.Fatal(err)
		}
	})
	if len(cluster.calls) != 0 || out != "" {
		t.Fatalf("no trusted keys, no token: calls %q, output %q", cluster.calls, out)
	}

	r, first, cluster, _ = fedBindingRunner(t)
	r.plan.Federation.Origin = ""
	if _, err := writeBindingObject(t, r, first); err != nil || len(cluster.calls) != 0 {
		t.Fatalf("outside the mode: err %v, calls %q", err, cluster.calls)
	}
	out = captureStdout(t, func() {
		if err := r.deployFederationBinding(first, mgmtToken); err != nil {
			t.Fatal(err)
		}
	})
	if len(cluster.calls) != 0 || out != "" {
		t.Fatalf("outside the mode, the step: calls %q, output %q", cluster.calls, out)
	}

	// Without the management token the step warns.
	r, first, cluster, _ = fedBindingRunner(t)
	out = captureStdout(t, func() {
		if err := r.deployFederationBinding(first, ""); err != nil {
			t.Fatal(err)
		}
	})
	if len(cluster.calls) != 0 || !strings.Contains(out, "[WARN]") {
		t.Fatalf("without a management token: calls %q, output %q", cluster.calls, out)
	}
}

// A plan of the regional mode that names no trusted keys writes no Binding;
// a region that has a federation Binding keeps applying the packages signed
// by the keys of that object, which the plan does not name. The step reads
// the object and, as federation.binding_without_keys says, warns and lets
// the apply go on (the default) or stops it; both name the object, the key
// of the plan and the command that removes the object, and nothing is
// written. A region without the Binding, or with a Binding of that name that
// is no federation binding, passes without a line.
func TestFederationBindingLeftWithoutPlanKeys(t *testing.T) {
	check := func(t *testing.T, mode string, binding map[string]any) (string, error) {
		t.Helper()
		r, first, cluster, _ := fedBindingRunner(t)
		r.plan.Federation.TrustedKeys = nil
		r.plan.Federation.BindingWithoutKeys = mode
		cluster.binding, cluster.bindingIndex = binding, 7
		var err error
		out := captureStdout(t, func() { err = r.checkFederationBindingLeft(first, mgmtToken) })
		if cluster.count("PUT ") != 0 || cluster.count("GET ") != 1 {
			t.Fatalf("calls %q; want one read and no write", cluster.calls)
		}
		// The step that writes the Binding has nothing to do.
		late := captureStdout(t, func() {
			if err := r.deployFederationBinding(first, mgmtToken); err != nil {
				t.Fatal(err)
			}
		})
		if late != "" || cluster.count("GET ") != 1 || cluster.count("PUT ") != 0 {
			t.Fatalf("the writing step: output %q, calls %q", late, cluster.calls)
		}
		return out, err
	}
	object := func(spec map[string]any) map[string]any {
		return map[string]any{"Group": "gitops.norca.io", "Kind": "Binding", "Namespace": "norca-system", "Name": "federation",
			"ModifyIndex": 7, "Spec": spec}
	}
	trusting := func() map[string]any {
		return object(map[string]any{"federation": map[string]any{"trusted_keys": []any{"-----BEGIN PUBLIC KEY-----\nold\n"}}})
	}
	named := []string{"norca-system/federation", "federation.trusted_keys", "1 key",
		"norca object delete -namespace norca-system gitops.norca.io/Binding federation"}

	for _, mode := range []string{"", "warn"} {
		t.Run("a federation Binding is warned of, mode "+mode, func(t *testing.T) {
			out, err := check(t, mode, trusting())
			if err != nil {
				t.Fatalf("the apply does not go on: %v", err)
			}
			for _, want := range append([]string{"[WARN]", `federation.binding_without_keys = "refuse"`}, named...) {
				if !strings.Contains(out, want) {
					t.Fatalf("no %q in: %s", want, out)
				}
			}
			if strings.Contains(out, "BEGIN PUBLIC KEY") {
				t.Fatalf("the warning quotes the keys: %s", out)
			}
		})
	}

	t.Run("a federation Binding is refused", func(t *testing.T) {
		_, err := check(t, "refuse", trusting())
		if err == nil {
			t.Fatal("no error: the region goes on with the keys of the Binding the plan does not name")
		}
		for _, want := range named {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("no %q in: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "BEGIN PUBLIC KEY") {
			t.Fatalf("the error quotes the keys: %v", err)
		}
	})

	t.Run("a federation Binding without keys is refused too", func(t *testing.T) {
		if _, err := check(t, "refuse", object(map[string]any{"federation": map[string]any{}})); err == nil {
			t.Fatal("no error")
		}
	})

	for _, mode := range []string{"warn", "refuse"} {
		t.Run("no Binding, mode "+mode, func(t *testing.T) {
			if out, err := check(t, mode, nil); err != nil || out != "" {
				t.Fatalf("err %v, output %q", err, out)
			}
		})

		t.Run("a Binding of another source, mode "+mode, func(t *testing.T) {
			spec := map[string]any{"published": map[string]any{"source": "norca/nats"}, "federation": nil}
			if out, err := check(t, mode, object(spec)); err != nil || out != "" {
				t.Fatalf("err %v, output %q", err, out)
			}
		})

		// Without the management token the Binding cannot be read: the
		// step says that it did not check, and the apply goes on.
		t.Run("no management token, mode "+mode, func(t *testing.T) {
			r, first, cluster, _ := fedBindingRunner(t)
			r.plan.Federation.TrustedKeys = nil
			r.plan.Federation.BindingWithoutKeys = mode
			cluster.binding, cluster.bindingIndex = trusting(), 7
			var err error
			out := captureStdout(t, func() { err = r.checkFederationBindingLeft(first, "") })
			if err != nil || len(cluster.calls) != 0 || !strings.Contains(out, "[WARN]") || !strings.Contains(out, "not checked") {
				t.Fatalf("err %v, calls %q, output %q", err, cluster.calls, out)
			}
		})
	}

	// A plan with trusted keys, and one outside the regional mode, reads
	// nothing in this step.
	t.Run("not the step of other plans", func(t *testing.T) {
		r, first, cluster, _ := fedBindingRunner(t)
		cluster.binding, cluster.bindingIndex = trusting(), 7
		out := captureStdout(t, func() {
			if err := r.checkFederationBindingLeft(first, mgmtToken); err != nil {
				t.Fatal(err)
			}
		})
		r.plan.Federation.TrustedKeys, r.plan.Federation.Origin = nil, ""
		out += captureStdout(t, func() {
			if err := r.checkFederationBindingLeft(first, mgmtToken); err != nil {
				t.Fatal(err)
			}
		})
		if out != "" || len(cluster.calls) != 0 {
			t.Fatalf("output %q, calls %q", out, cluster.calls)
		}
	})
}

// A cluster without the kind (no release of norca/norca-gitops) is an error
// that names the module; a Binding federation with another source is not
// written (a source key that is null names none), and neither is one read
// without a numeric ModifyIndex.
func TestFederationBindingObjectRefused(t *testing.T) {
	r, first, cluster, _ := fedBindingRunner(t)
	cluster.noBindingKind = true
	if _, err := writeBindingObject(t, r, first); err == nil || !strings.Contains(err.Error(), "norca/norca-gitops") {
		t.Fatalf("no kind: %v", err)
	}

	stored := func(spec map[string]any, index any) map[string]any {
		obj := map[string]any{"Group": "gitops.norca.io", "Kind": "Binding", "Namespace": "norca-system", "Name": "federation", "Spec": spec}
		if index != nil {
			obj["ModifyIndex"] = index
		}
		return obj
	}

	r, first, cluster, _ = fedBindingRunner(t)
	cluster.bindingIndex = 3
	cluster.binding = stored(map[string]any{"repository": map[string]any{"url": "https://git.example.com/ops.git"}}, 3)
	_, err := writeBindingObject(t, r, first)
	if err == nil || !strings.Contains(err.Error(), "repository") || cluster.count("PUT ") != 0 {
		t.Fatalf("another source: err %v, calls %q", err, cluster.calls)
	}

	r, first, cluster, _ = fedBindingRunner(t)
	cluster.bindingIndex = 3
	cluster.binding = stored(map[string]any{"repository": nil, "published": nil}, 3)
	if _, err := writeBindingObject(t, r, first); err != nil || cluster.count("PUT ") != 1 {
		t.Fatalf("null sources: err %v, calls %q", err, cluster.calls)
	}

	for name, index := range map[string]any{"no ModifyIndex": nil, "a string ModifyIndex": "3"} {
		r, first, cluster, _ = fedBindingRunner(t)
		cluster.binding = stored(map[string]any{}, index)
		_, err = writeBindingObject(t, r, first)
		if err == nil || !strings.Contains(err.Error(), "ModifyIndex") || cluster.count("PUT ") != 0 {
			t.Fatalf("%s: err %v, calls %q", name, err, cluster.calls)
		}
	}

	// A key file that went away since validate is an error naming it.
	r, first, _, _ = fedBindingRunner(t)
	r.plan.Federation.TrustedKeys = []string{"keys/gone.pub"}
	if _, err := writeBindingObject(t, r, first); err == nil || !strings.Contains(err.Error(), "keys/gone.pub") {
		t.Fatalf("missing key file: %v", err)
	}
}

// The plans of two regions share one directory, and so the deployer's
// state: each region bootstraps its ACLs with a management token of its own,
// kept in a file of its own (a token is valid in one region only, and one
// region's token must not be root in another), and writes its policies (the
// binding's too), node pools and namespaces into its own cluster, whatever
// the other region wrote before, and a changed rule reaches both.
func TestFederationRegionsShareTheStateDirectory(t *testing.T) {
	dir := t.TempDir()
	plan := strings.Replace(fedRegionPlan, "inventory:",
		"node_pools:\n  - {name: gpu, description: GPU nodes}\nnamespaces:\n  - {name: apps, description: Applications}\ninventory:", 1)
	type region struct {
		r       *Runner
		first   *target
		cluster *fedCluster
		token   string
	}
	regions := map[string]*region{}
	for _, name := range []string{"eu", "us"} {
		r, first, _ := bootstrapRunnerIn(t, dir, name+".yaml", strings.Replace(plan, "region: us", "region: "+name, 1))
		cluster := newFedCluster()
		first.conn = cluster.conn
		var token string
		captureStdout(t, func() {
			var err error
			if token, err = r.aclBootstrap(first); err != nil {
				t.Fatalf("region %s: %v", name, err)
			}
		})
		if token == "" || cluster.count("acl bootstrap") != 1 {
			t.Fatalf("region %s did not bootstrap: token %q, calls %q", name, token, cluster.calls)
		}
		regions[name] = &region{r: r, first: first, cluster: cluster, token: token}
	}
	eu, us := regions["eu"], regions["us"]
	if eu.token == us.token {
		t.Fatal("the regions eu and us bootstrapped with the same management token")
	}
	if _, ok := us.cluster.valid[eu.token]; ok {
		t.Fatal("the cluster of us accepts the management token of eu")
	}
	euPath := eu.r.plan.ResolveLocalPath(eu.r.plan.Security.ACL.ManagementTokenOutput)
	usPath := us.r.plan.ResolveLocalPath(us.r.plan.Security.ACL.ManagementTokenOutput)
	if euPath == usPath || filepath.Dir(euPath) != filepath.Dir(usPath) {
		t.Fatalf("token files %s and %s: want two files in the one state directory", euPath, usPath)
	}
	apply := func(name string) []string {
		t.Helper()
		g := regions[name]
		g.cluster.calls = nil
		for _, step := range []func(*target, string) error{
			g.r.applyACLPolicies, g.r.applyNodePools, g.r.applyNamespaces, g.r.applyFederationBinding,
		} {
			if err := step(g.first, g.token); err != nil {
				t.Fatalf("region %s: %v", name, err)
			}
		}
		return g.cluster.calls
	}
	wants := []string{
		"POST /v1/acl/policy/audit",
		"POST /v1/acl/policy/federation-binding",
		"PUT /v1/node/pools",
		"PUT /v1/namespace/apps?cas=0",
		"PUT /v1/namespace/norca-system?cas=0",
	}
	for _, name := range []string{"eu", "us"} {
		calls := apply(name)
		for _, want := range wants {
			if !slices.Contains(calls, want) {
				t.Fatalf("region %s skipped %q after the other region wrote it: calls %q", name, want, calls)
			}
		}
	}

	// A changed rule: both regions write the policy again.
	if err := os.WriteFile(filepath.Join(dir, "bridge.hcl"), []byte("node { policy = \"write\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"eu", "us"} {
		calls := apply(name)
		if !slices.Contains(calls, "POST /v1/acl/policy/audit") {
			t.Fatalf("region %s skipped the changed policy: calls %q", name, calls)
		}
		if slices.Contains(calls, "POST /v1/acl/policy/federation-binding") || slices.Contains(calls, "PUT /v1/node/pools") {
			t.Fatalf("region %s wrote an unchanged object again: calls %q", name, calls)
		}
	}
}

// Every region of the mode bootstraps its own ACLs and writes its own
// policies, the regions that are not the origin too: none replicates them,
// and no server gets a replication token. The binding's token step runs
// after the namespaces, so that norca-system is there for its secret.
func TestFederationRegionBootstrapsItsOwnACLs(t *testing.T) {
	r, first, cluster := fedRunner(t)
	delete(cluster.valid, mgmtToken)
	if r.plan.IsReplicaRegion() {
		t.Fatal("a region of the regional mode is a replica region")
	}
	// No replication token: the servers start without one, and the
	// bootstrap chooses its own secret.
	if err := r.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	if r.replicationToken != "" || r.bootstrapSecret != "" {
		t.Fatalf("replication token %q, bootstrap secret %q in the regional mode", r.replicationToken, r.bootstrapSecret)
	}
	if hcl := GenerateNorcaConfig(first.node, r.plan, first.paths, true, GenOptions{ReplicationToken: r.replicationToken}); strings.Contains(hcl, "replication_token") {
		t.Fatalf("a replication token in the server configuration:\n%s", hcl)
	}
	if err := r.postClusterTasks(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	index := func(call string) int {
		i := slices.Index(cluster.calls, call)
		if i < 0 {
			t.Fatalf("no call %q in %q", call, cluster.calls)
		}
		return i
	}
	bootstrap := index("acl bootstrap")
	policy := index("POST /v1/acl/policy/audit")
	namespace := index("PUT /v1/namespace/norca-system?cas=0")
	token := index("POST /v1/acl/token")
	if bootstrap >= policy || namespace >= token {
		t.Fatalf("order of the calls: %q", cluster.calls)
	}
	if cluster.secret[config.SecretTokenItem] == "" {
		t.Fatalf("no binding token stored: %v", cluster.secret)
	}
}
