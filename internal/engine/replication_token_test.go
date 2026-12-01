// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// authoritativePlan is bootstrapPlan as the authoritative region of a
// federation.
var authoritativePlan = strings.Replace(bootstrapPlan, "release:", "federation: {authoritative_region: eu}\nrelease:", 1)

// aclCLI answers the acl commands of the first server: bootstrap (with the
// secret it reads from the body file, or a token of its own) and token self.
type aclCLI struct {
	conn          *connector.FakeConnector
	bootstrapped  string // the management token once bootstrapped
	bootstrapArgs []string
}

func newACLCLI() *aclCLI {
	a := &aclCLI{}
	a.conn = connector.NewFakeConnector()
	a.conn.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "'acl' 'bootstrap'"):
			a.bootstrapArgs = append(a.bootstrapArgs, cmd)
			if a.bootstrapped != "" {
				return "Error bootstrapping: Unexpected response code: 400 (ACL bootstrap already done (reset index: 7))", errors.New("exit 1"), true
			}
			a.bootstrapped = "00000000-0000-4000-8000-000000000001"
			if strings.Contains(cmd, "'-json' '/var/lib/norca-deployer/cli.body'") {
				a.bootstrapped = strings.TrimSpace(string(a.conn.Files["/var/lib/norca-deployer/cli.body"]))
			}
			return fmt.Sprintf(`{"AccessorID": "a", "SecretID": %q}`, a.bootstrapped), nil, true
		case strings.Contains(cmd, "'acl' 'token' 'self'"):
			// As Norca's command: client flags only, so -json is refused.
			if strings.Contains(cmd, "'-json'") {
				return "flag provided but not defined: -json Usage: norca acl token self [options]", errors.New("exit 1"), true
			}
			env := string(a.conn.Files["/var/lib/norca-deployer/cli.env"])
			if a.bootstrapped != "" && strings.Contains(env, "NORCA_TOKEN='"+a.bootstrapped+"'") {
				return `{"Type": "management"}`, nil, true
			}
			return "Error: ACL token not found", errors.New("exit 1"), true
		}
		return "", nil, true
	}
	return a
}

func TestReplicationTokenAuthoritativeFirstApply(t *testing.T) {
	r, first, _ := bootstrapRunner(t, authoritativePlan)
	cli := newACLCLI()
	first.conn = cli.conn

	if err := r.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	secret := r.replicationToken
	if !uuidRe.MatchString(secret) || r.bootstrapSecret != secret {
		t.Fatalf("replication token %q, bootstrap secret %q", secret, r.bootstrapSecret)
	}
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("management token stored before the bootstrap: %v", err)
	}

	// The servers start with the chosen secret as their replication token.
	hcl := GenerateNorcaConfig(first.node, r.plan, first.paths, true, GenOptions{ReplicationToken: r.replicationToken})
	if !strings.Contains(hcl, fmt.Sprintf("replication_token = %q", secret)) {
		t.Fatalf("no replication token in the server config:\n%s", hcl)
	}

	// The bootstrap makes the secret the management token.
	token, err := r.aclBootstrap(first)
	if err != nil {
		t.Fatal(err)
	}
	if token != secret || cli.bootstrapped != secret {
		t.Fatalf("token %q, bootstrapped %q, want %q", token, cli.bootstrapped, secret)
	}
	if stored, ok, err := r.store.ReadSecret(tokenPath); err != nil || !ok || stored != secret {
		t.Fatalf("stored %q %v %v", stored, ok, err)
	}
	if _, err := os.Stat(tokenPath + ".pending"); !os.IsNotExist(err) {
		t.Fatalf("pending secret left: %v", err)
	}

	// The next apply reads the stored token and bootstraps nothing.
	r2, first2, _ := bootstrapRunner(t, authoritativePlan)
	r2.plan = r.plan
	r2.store = r.store
	first2.conn = cli.conn
	if err := r2.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	if r2.replicationToken != secret || r2.bootstrapSecret != "" {
		t.Fatalf("second apply: replication token %q, bootstrap secret %q", r2.replicationToken, r2.bootstrapSecret)
	}
	if token, err := r2.aclBootstrap(first2); err != nil || token != secret || len(cli.bootstrapArgs) != 1 {
		t.Fatalf("token %q, err %v, bootstraps %d", token, err, len(cli.bootstrapArgs))
	}
}

// An apply that stopped after the bootstrap, before it stored the token,
// finds the pending secret again and stores it once the cluster accepts it.
func TestReplicationTokenBootstrapDoneBeforeStored(t *testing.T) {
	r, first, _ := bootstrapRunner(t, authoritativePlan)
	cli := newACLCLI()
	first.conn = cli.conn
	if err := r.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	secret := r.replicationToken
	cli.bootstrapped = secret // bootstrapped by the earlier apply

	r2, first2, _ := bootstrapRunner(t, authoritativePlan)
	r2.plan, r2.store = r.plan, r.store
	first2.conn = cli.conn
	if err := r2.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	if r2.replicationToken != secret {
		t.Fatalf("pending secret not reused: %q, want %q", r2.replicationToken, secret)
	}
	token, err := r2.aclBootstrap(first2)
	if err != nil || token != secret {
		t.Fatalf("token %q, err %v", token, err)
	}
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	if stored, ok, _ := r.store.ReadSecret(tokenPath); !ok || stored != secret {
		t.Fatalf("stored %q", stored)
	}
}

// Bootstrapped by someone else: the chosen secret is not the management
// token, nothing is stored.
func TestReplicationTokenBootstrappedByOthers(t *testing.T) {
	r, first, _ := bootstrapRunner(t, authoritativePlan)
	cli := newACLCLI()
	cli.bootstrapped = "00000000-0000-4000-8000-000000000099"
	first.conn = cli.conn
	if err := r.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	token, err := r.aclBootstrap(first)
	if err != nil || token != "" {
		t.Fatalf("token %q, err %v", token, err)
	}
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	if _, ok, _ := r.store.ReadSecret(tokenPath); ok {
		t.Fatal("a token was stored")
	}
}

func TestReplicationTokenOtherPlans(t *testing.T) {
	for name, tc := range map[string]struct {
		plan         string
		replicaToken bool // the replica region's token file exists
		wantToken    string
	}{
		"single region": {plan: bootstrapPlan},
		"replica region": {
			plan:         strings.Replace(bootstrapPlan, "release:", "federation: {authoritative_region: us, replication_token_file: repl.token}\nrelease:", 1),
			replicaToken: true,
			wantToken:    "repl-secret",
		},
		"authoritative without auto bootstrap": {
			plan: strings.Replace(authoritativePlan, "auto_bootstrap: true", "auto_bootstrap: false", 1),
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := bootstrapRunner(t, tc.plan)
			if tc.replicaToken {
				if err := os.WriteFile(filepath.Join(r.plan.BaseDir(), "repl.token"), []byte("repl-secret\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.resolveReplicationToken(); err != nil {
				t.Fatal(err)
			}
			if r.replicationToken != tc.wantToken || r.bootstrapSecret != "" {
				t.Fatalf("replication token %q, bootstrap secret %q", r.replicationToken, r.bootstrapSecret)
			}
		})
	}
}

// Without federation too the bootstrap uses a secret chosen and kept before:
// when the management token cannot be stored after the bootstrap (a full
// disk, a directory that cannot be written, a killed run), the next apply
// finds the pending secret, sees that the cluster accepts it and stores it,
// instead of skipping every step that needs the token.
func TestManagementTokenSurvivesAFailedWrite(t *testing.T) {
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	cli := newACLCLI()
	first.conn = cli.conn
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	// Right after the bootstrap the token file becomes a directory: the
	// token cannot be written.
	inner := cli.conn.Handler
	cli.conn.Handler = func(cmd string) (string, error, bool) {
		out, err, ok := inner(cmd)
		if strings.Contains(cmd, "'acl' 'bootstrap'") {
			_ = os.MkdirAll(tokenPath, 0o700)
		}
		return out, err, ok
	}
	if err := r.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.aclBootstrap(first); err == nil {
		t.Fatal("the failed write of the token was not reported")
	}
	if cli.bootstrapped == "" {
		t.Fatal("the cluster was not bootstrapped")
	}
	cli.conn.Handler = inner
	if err := os.Remove(tokenPath); err != nil {
		t.Fatal(err)
	}

	r2, first2, _ := bootstrapRunner(t, bootstrapPlan)
	r2.plan, r2.store = r.plan, r.store
	first2.conn = cli.conn
	if err := r2.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	token, err := r2.aclBootstrap(first2)
	if err != nil || token == "" || token != cli.bootstrapped {
		t.Fatalf("second apply: token %q, err %v, want the bootstrapped %q", token, err, cli.bootstrapped)
	}
	if stored, ok, _ := r.store.ReadSecret(tokenPath); !ok || stored != cli.bootstrapped {
		t.Fatalf("stored %q", stored)
	}
}

// withACL makes the first server answer the acl commands with cli and the
// API calls with the recorder of bootstrapRunner.
func withACL(first *target, cli *aclCLI) {
	apiConn := first.conn.(*connector.FakeConnector)
	acl := cli.conn.Handler
	cli.conn.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "'acl' ") {
			return acl(cmd)
		}
		return apiConn.Handler(cmd)
	}
	first.conn = cli.conn
}

// The nodes were set up anew with the state directory of an earlier cluster,
// and an apply started the servers and stopped before the post-cluster phase
// (a server missed its health check, or the user interrupted): the next apply
// finds the servers running. The new cluster refuses the stored management
// token because its ACLs were never bootstrapped; it is bootstrapped with
// that token as the secret, so the token stays valid (as the replication
// token the servers carry too), and the digests of the earlier cluster are
// set aside, so the policy is written to the new one (review of
// fix/review-2026-12-01, item A1, scenario A).
func TestNewClusterIsBootstrappedWithTheStoredToken(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan)
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	const stored = "00000000-0000-4000-8000-0000000000aa"
	if _, err := r.store.WriteSecret(tokenPath, stored); err != nil {
		t.Fatal(err)
	}
	if err := r.applyACLPolicies(first, "old"); err != nil { // the digest of the earlier cluster
		t.Fatal(err)
	}
	api.calls = nil
	cli := newACLCLI() // a new cluster: not bootstrapped
	withACL(first, cli)

	token, err := r.aclBootstrap(first)
	if err != nil || token != stored || cli.bootstrapped != stored {
		t.Fatalf("token %q, err %v, bootstrapped with %q: want the stored %q", token, err, cli.bootstrapped, stored)
	}
	if got, ok, _ := r.store.ReadSecret(tokenPath); !ok || got != stored {
		t.Fatalf("the stored token changed: %q", got)
	}
	if aside, _ := filepath.Glob(tokenPath + ".before-*"); len(aside) != 0 {
		t.Fatalf("the token was set aside: %v", aside)
	}
	if err := r.applyACLPolicies(first, token); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(api.calls, "POST /v1/acl/policy/audit") {
		t.Fatalf("the policy of the new cluster was skipped: %v", api.calls)
	}
}

// The token file was deleted, the digests of an earlier cluster stayed: a
// bootstrap that succeeds shows a new cluster, and the digests are set aside
// so that nothing is skipped as unchanged on it (review of
// fix/review-2026-12-01, item A1, scenario A).
func TestBootstrapSetsAsideTheRecordsOfAnEarlierCluster(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan)
	if err := r.applyACLPolicies(first, "old"); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	cli := newACLCLI()
	withACL(first, cli)

	token, err := r.aclBootstrap(first)
	if err != nil || token == "" || token != cli.bootstrapped {
		t.Fatalf("token %q, err %v, want a new bootstrap (%q)", token, err, cli.bootstrapped)
	}
	if err := r.applyACLPolicies(first, token); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(api.calls, "POST /v1/acl/policy/audit") {
		t.Fatalf("the policy of the new cluster was skipped: %v", api.calls)
	}
	if aside, _ := filepath.Glob(r.store.Path("acl-policies") + ".before-*"); len(aside) != 1 {
		t.Fatalf("the digests of the earlier cluster were not set aside: %v", aside)
	}
}

// A cluster that could not answer (no leader yet, a connection error) has
// not refused the token: it is asked again, the valid token is kept, and the
// ACLs are not bootstrapped (review of fix/review-2026-12-01, item A1,
// scenario B: an existing cluster whose servers were all stopped).
func TestTransientErrorKeepsTheToken(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	const stored = "00000000-0000-4000-8000-0000000000aa"
	if _, err := r.store.WriteSecret(tokenPath, stored); err != nil {
		t.Fatal(err)
	}
	cli := newACLCLI()
	cli.bootstrapped = stored
	inner := cli.conn.Handler
	failures := 2
	cli.conn.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "'acl' 'token' 'self'") && failures > 0 {
			failures--
			return "Error fetching self token: Unexpected response code: 500 (No cluster leader)", errors.New("exit 1"), true
		}
		return inner(cmd)
	}
	first.conn = cli.conn

	token, err := r.aclBootstrap(first)
	if err != nil || token != stored {
		t.Fatalf("token %q, err %v, want the stored one", token, err)
	}
	if len(cli.bootstrapArgs) != 0 {
		t.Fatalf("bootstrapped a running cluster: %v", cli.bootstrapArgs)
	}
	if got, ok, _ := r.store.ReadSecret(tokenPath); !ok || got != stored {
		t.Fatalf("the stored token changed: %q", got)
	}
	if aside, _ := filepath.Glob(tokenPath + ".before-*"); len(aside) != 0 {
		t.Fatalf("the token was set aside: %v", aside)
	}
}

// A cluster that never answers is an error, not a refusal: nothing is set
// aside and nothing is bootstrapped.
func TestUnansweredTokenCheckIsAnError(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	r.plan.Upgrade.HealthTimeout = 1
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	if _, err := r.store.WriteSecret(tokenPath, "00000000-0000-4000-8000-0000000000aa"); err != nil {
		t.Fatal(err)
	}
	cli := newACLCLI()
	cli.conn.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "'acl' 'bootstrap'") {
			cli.bootstrapArgs = append(cli.bootstrapArgs, cmd)
		}
		return "Error: dial tcp 127.0.0.1:4646: connect: connection refused", errors.New("exit 1"), true
	}
	first.conn = cli.conn

	if _, err := r.aclBootstrap(first); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v, want the failed check named", err)
	}
	if len(cli.bootstrapArgs) != 0 {
		t.Fatal("bootstrapped although the token was not refused")
	}
	if aside, _ := filepath.Glob(tokenPath + ".before-*"); len(aside) != 0 {
		t.Fatalf("the token was set aside: %v", aside)
	}
}

// An authoritative region whose nodes were set up anew: the servers start
// with the stored token as their acl.replication_token, and the bootstrap
// makes that token the management token, so the servers' replication token
// and the one the replica regions hold stay valid (review of
// fix/review-2026-12-01, item A1, scenario C).
func TestNewAuthoritativeClusterKeepsTheReplicationToken(t *testing.T) {
	r, first, _ := bootstrapRunner(t, authoritativePlan)
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	const stored = "00000000-0000-4000-8000-0000000000aa"
	if _, err := r.store.WriteSecret(tokenPath, stored); err != nil {
		t.Fatal(err)
	}
	cli := newACLCLI() // not bootstrapped
	first.conn = cli.conn

	if err := r.resolveReplicationToken(); err != nil {
		t.Fatal(err)
	}
	token, err := r.aclBootstrap(first)
	if err != nil || token != stored {
		t.Fatalf("token %q, err %v", token, err)
	}
	if r.replicationToken != stored || cli.bootstrapped != stored {
		t.Fatalf("replication token %q, management token of the cluster %q: want both %q", r.replicationToken, cli.bootstrapped, stored)
	}
}

// A running cluster that refuses the stored token and whose ACLs were
// bootstrapped with another one is an error that names the file; its
// bootstrap is not changed, and the stored token stays.
func TestRejectedTokenOfARunningCluster(t *testing.T) {
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	const stored = "00000000-0000-4000-8000-0000000000aa"
	if _, err := r.store.WriteSecret(tokenPath, stored); err != nil {
		t.Fatal(err)
	}
	cli := newACLCLI()
	cli.bootstrapped = "00000000-0000-4000-8000-0000000000bb"
	first.conn = cli.conn

	if _, err := r.aclBootstrap(first); err == nil || !strings.Contains(err.Error(), tokenPath) {
		t.Fatalf("err = %v, want the rejected token named", err)
	}
	if cli.bootstrapped != "00000000-0000-4000-8000-0000000000bb" {
		t.Fatalf("the cluster was bootstrapped again: %q", cli.bootstrapped)
	}
	if got, ok, _ := r.store.ReadSecret(tokenPath); !ok || got != stored {
		t.Fatalf("the stored token changed: %q", got)
	}
}

// Without auto_bootstrap the deployer never bootstraps, not even with the
// stored token.
func TestRefusedTokenWithoutAutoBootstrap(t *testing.T) {
	r, first, _ := bootstrapRunner(t, strings.Replace(bootstrapPlan, "auto_bootstrap: true", "auto_bootstrap: false", 1))
	tokenPath := r.plan.ResolveLocalPath(r.plan.Security.ACL.ManagementTokenOutput)
	if _, err := r.store.WriteSecret(tokenPath, "00000000-0000-4000-8000-0000000000aa"); err != nil {
		t.Fatal(err)
	}
	cli := newACLCLI() // not bootstrapped
	first.conn = cli.conn

	if _, err := r.aclBootstrap(first); err == nil || !strings.Contains(err.Error(), "auto_bootstrap") {
		t.Fatalf("err = %v, want the refusal with auto_bootstrap named", err)
	}
	if len(cli.bootstrapArgs) != 0 {
		t.Fatal("bootstrapped without auto_bootstrap")
	}
}
