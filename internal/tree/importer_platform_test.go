// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// platformAPI is a cluster with an object of each of the kinds of ACL
// roles, auth methods, binding rules, node pools, network policies and
// intentions, and objects of them that a release owns or a tree never
// writes.
func platformAPI() statusAPI {
	emptySum := sha256.Sum256(nil)
	ownedRule := "sso/management//" + hex.EncodeToString(emptySum[:])[:16]

	return statusAPI{
		"/v1/releases": `[{"Status":{"resources":[` +
			`{"type":"acl-role","name":"owned-role"},{"type":"node-pool","name":"owned-pool"},` +
			`{"type":"acl-binding-rule","name":"` + ownedRule + `"},` +
			`{"type":"service-intention","namespace":"shop","name":"shop/owned/db"}]}}]`,
		"/v1/acl/roles": `[{"ID":"r1","Name":"developers","Description":"Devs","Policies":[{"Name":"read"}],"Hash":"x","CreateIndex":3},` +
			`{"ID":"r2","Name":"owned-role","Policies":[{"Name":"read"}]},` +
			`{"ID":"r3","Name":"Ops Team","Policies":[{"Name":"read"},{"Name":"write"}]}]`,
		"/v1/acl/auth-methods": `[{"Name":"sso"},{"Name":"jwt"}]`,
		"/v1/acl/auth-method/sso": `{"Name":"sso","Type":"OIDC","TokenLocality":"global","MaxTokenTTL":"1h0m0s","Default":true,` +
			`"Config":{"OIDCDiscoveryURL":"https://idp.example.com","OIDCClientID":"norca","OIDCClientSecret":"top-s3cret",` +
			`"BoundAudiences":["norca"],"ExpirationLeeway":"","ClaimMappings":{"email":"email"},"ListClaimMappings":null},` +
			`"Hash":"x","CreateTime":"2026-12-01T00:00:00Z","CreateIndex":1}`,
		"/v1/acl/auth-method/jwt": `{"Name":"jwt","Type":"JWT","TokenLocality":"local","MaxTokenTTL":"30m0s",` +
			`"Config":{"JWTValidationPubKeys":["PEM"],"JWKSURL":"https://idp.example.com/keys","ClockSkewLeeway":"5s"}}`,
		"/v1/acl/binding-rules": `[{"ID":"b1","AuthMethod":"sso"},{"ID":"b2","AuthMethod":"sso"},{"ID":"b3","AuthMethod":"sso"}]`,
		"/v1/acl/binding-rule/b1": `{"ID":"b1","Description":"admins","AuthMethod":"sso","Selector":"\"admins\" in list.groups",` +
			`"BindType":"role","BindName":"developers","CreateIndex":5}`,
		"/v1/acl/binding-rule/b2": `{"ID":"b2","AuthMethod":"sso","Selector":"\"devs\" in list.groups","BindType":"role","BindName":"developers"}`,
		"/v1/acl/binding-rule/b3": `{"ID":"b3","AuthMethod":"sso","BindType":"management"}`,
		"/v1/node/pools": `[{"Name":"all","Description":"Node pool with all nodes in the cluster."},{"Name":"default"},` +
			`{"Name":"gpu","Description":"GPUs","Meta":{"tier":"gpu"},` +
			`"SchedulerConfiguration":{"SchedulerAlgorithm":"spread","MemoryOversubscriptionEnabled":true},"CreateIndex":7},` +
			`{"Name":"owned-pool"}]`,
		"/v1/admin-network-policies": `[{"Name":"no-metadata","Priority":10,"Namespaces":["*"],` +
			`"Egress":[{"Name":"metadata","Action":"deny","Peers":[{"CIDR":["169.254.169.254/32"]}]}],"Enforcement":"required","CreateIndex":2}]`,
		"/v1/network-policies": `[{"Name":"db","Namespace":"shop","Description":"db from web","Selector":{"app":"db"},` +
			`"Ingress":[{"Peers":[{"Namespace":"web","Selector":{"app":"web"}}],"Ports":["5432/tcp"]}],` +
			`"DefaultDeny":["egress"],"Enforcement":"required","ModifyIndex":4}]`,
		"/v1/service-intentions": `[` +
			`{"Namespace":"shop","SourceNamespace":"shop","Source":"web","Destination":"db","Action":"allow","Description":"web to db"},` +
			`{"Namespace":"shop","SourceNamespace":"*","Source":"*","Destination":"api","Action":"deny"},` +
			`{"Namespace":"shop","SourceNamespace":"shop","Source":"owned","Destination":"db","Action":"allow"}]`,
	}
}

// ACL roles, auth methods, binding rules, node pools, admin network
// policies, network policies and intentions are imported in the formats
// Rigger reads them in; what a release owns, the built-in pools and the
// client secret of an auth method are left out.
func TestImporter_PlatformKinds(t *testing.T) {
	t.Parallel()

	res, err := (&Importer{Client: platformAPI(), Kinds: map[string]bool{
		KindACLRole: true, KindACLAuthMethod: true, KindACLBindingRule: true, KindNodePool: true,
		KindAdminNetworkPolicy: true, KindNetworkPolicy: true, KindServiceIntention: true,
	}}).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"global/acl/roles/developers.role.hcl": `role "developers" { description = "Devs" policies = ["read"] }`,
		"global/acl/roles/ops-team.role.hcl":   `role "ops-team" { name = "Ops Team" policies = ["read", "write"] }`,
		"global/acl/auth-methods/sso.auth.hcl": `auth_method "sso" { type = "OIDC" token_locality = "global" max_token_ttl = "1h0m0s" ` +
			`default = true config { oidc_discovery_url = "https://idp.example.com" oidc_client_id = "norca" ` +
			`oidc_client_secret = "!env:NORCA_AUTH_SSO_CLIENT_SECRET" bound_audiences = ["norca"] claim_mappings = { email = "email" } } }`,
		"global/acl/auth-methods/jwt.auth.hcl": `auth_method "jwt" { type = "JWT" token_locality = "local" max_token_ttl = "30m0s" ` +
			`config { jwt_validation_pub_keys = ["PEM"] jwks_url = "https://idp.example.com/keys" clock_skew_leeway = "5s" } }`,
		"global/acl/binding-rules/sso-developers.binding.hcl": `binding_rule "sso-developers" { description = "admins" auth_method = "sso" ` +
			`selector = "\"admins\" in list.groups" bind_type = "role" bind_name = "developers" }`,
		"global/acl/binding-rules/sso-developers-2.binding.hcl": `binding_rule "sso-developers-2" { auth_method = "sso" ` +
			`selector = "\"devs\" in list.groups" bind_type = "role" bind_name = "developers" }`,
		"global/node-pools/gpu.pool.hcl": `node_pool "gpu" { description = "GPUs" meta { tier = "gpu" } ` +
			`scheduler_config { scheduler_algorithm = "spread" memory_oversubscription_enabled = true } }`,
		"global/network-policies/no-metadata.admin-network.hcl": `admin_network_policy "no-metadata" { priority = 10 namespaces = ["*"] ` +
			`egress { name = "metadata" action = "deny" to { cidr = ["169.254.169.254/32"] } } enforcement = "required" }`,
		"namespaces/shop/network-policies/db.network.hcl": `network_policy "db" { description = "db from web" selector { app = "db" } ` +
			`ingress { from { namespace = "web" selector { app = "web" } } ports = ["5432/tcp"] } default_deny = ["egress"] enforcement = "required" }`,
		"namespaces/shop/intentions/web-to-db.intention.hcl": `intention "web-to-db" { description = "web to db" source = "web" ` +
			`destination = "db" action = "allow" }`,
		"namespaces/shop/intentions/any-any-to-api.intention.hcl": `intention "any-any-to-api" { source_namespace = "*" source = "*" ` +
			`destination = "api" action = "deny" }`,
	}
	for name, data := range want {
		if got := squash(string(res.Files[name])); got != data {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, data)
		}
	}
	if len(res.Files) != len(want) {
		t.Errorf("files %v", keys(res.Files))
	}

	skipped := strings.Join(res.Skipped, "\n")
	for _, s := range []string{
		"acl-role owned-role: a release owns it",
		"acl-binding-rule sso/management: a release owns it",
		"node-pool owned-pool: a release owns it",
		"service-intention shop/owned -> shop/db: a release owns it",
	} {
		if !strings.Contains(skipped, s) {
			t.Errorf("not skipped: %s\nskipped:\n%s", s, skipped)
		}
	}
	if strings.Contains(skipped, "all") || strings.Contains(skipped, `node-pool default`) {
		t.Errorf("a built-in pool is named:\n%s", skipped)
	}

	// The client secret is in no file, and a warning names its variable.
	for name, data := range res.Files {
		if strings.Contains(string(data), "top-s3cret") {
			t.Errorf("%s holds the client secret", name)
		}
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool {
		return strings.Contains(w, "NORCA_AUTH_SSO_CLIENT_SECRET") && strings.Contains(w, "values.env")
	}) {
		t.Errorf("no warning about the client secret: %v", res.Warnings)
	}

	// The imported files make a tree.
	fsys := fstest.MapFS{"workbook.hcl": {Data: []byte(goodManifest)}}
	for name, data := range res.Files {
		fsys[name] = &fstest.MapFile{Data: data}
	}
	if _, err := Load(fsys); err != nil {
		t.Fatalf("the imported workbook does not load: %v", err)
	}
}

// The default import takes the new kinds too.
func TestImporter_DefaultKinds(t *testing.T) {
	t.Parallel()

	for _, k := range []string{KindACLRole, KindACLAuthMethod, KindACLBindingRule, KindNodePool, KindAdminNetworkPolicy,
		KindNetworkPolicy, KindServiceIntention} {
		if !slices.Contains(importKinds, k) {
			t.Errorf("%s is not imported by default", k)
		}
	}
	if slices.Contains(importKinds, KindVariable) {
		t.Error("Variables are imported by default")
	}
}

func TestSecretEnvName(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{"sso": "NORCA_AUTH_SSO_CLIENT_SECRET", "okta-prod.v2": "NORCA_AUTH_OKTA_PROD_V2_CLIENT_SECRET"} {
		if got := secretEnvName(in); got != want {
			t.Errorf("secretEnvName(%q) = %q, want %q", in, got, want)
		}
	}
}
