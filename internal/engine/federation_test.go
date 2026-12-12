// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// fedCluster answers the first server of a region of the regional mode: the
// ACL bootstrap, the token check, the ACL policies and tokens, and the
// secret of the binding's token.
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
