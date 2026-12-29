// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A value form (here !enc:) that goes to a variable not declared
// sensitive is refused: the servers would show the secret as plain text.
func TestBuild_SecretToAPlainVariableIsRefused(t *testing.T) {
	t.Parallel()

	fsys := withWrittenStack(sampleTree())
	fsys["stacks/data/variables.hcl"] = &fstest.MapFile{Data: []byte("variable \"replicas\" {}\n\nvariable \"password\" {}\n\nvariable \"token\" {}\n")}
	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Build(tr, "eu-1", map[string]any{"replicas": 3}, testResolver())
	if err == nil || !strings.Contains(err.Error(), `value password is read with a value form`) || !strings.Contains(err.Error(), "sensitive = true") {
		t.Fatalf("Build: %v", err)
	}
}

// What the servers quote back of a secret the stack was sent (a refusal,
// a job diff, an output) is redacted in the plan, in text and in JSON.
func TestRedactPlan(t *testing.T) {
	t.Parallel()

	s := &Stack{Name: "data", Sensitive: []string{"s3cret-value"}}
	plan := &gitops.StackPlan{
		Releases: []gitops.ReleasePlan{{Release: gitops.ReleaseRef{Namespace: "platform", Name: "db"}, Action: "upgrade",
			Changes: []gitops.ResourceChange{{Kind: "job", Name: "db", Action: "update",
				Error: "refused: env PASSWORD=s3cret-value is too long", Diff: []string{`+ PASSWORD: "s3cret-value"`}}}}},
		Outputs: []gitops.Output{{Name: "dsn", Value: json.RawMessage(`"postgres://app:s3cret-value@db"`)}},
	}
	redactPlan(plan, s)

	p := &Planned{Stack: s, Plan: plan}
	var text bytes.Buffer
	RenderPlan(&text, &Tree{Manifest: &Manifest{Tree: TreeBlock{Name: "t"}}}, "global", []*Planned{p})
	data, _ := json.Marshal(plan)
	for name, out := range map[string]string{"text": text.String(), "json": string(data)} {
		if strings.Contains(out, "s3cret-value") {
			t.Errorf("%s has the secret:\n%s", name, out)
		}
	}
	if !strings.Contains(string(plan.Outputs[0].Value), "<redacted>") || !json.Valid(plan.Outputs[0].Value) {
		t.Fatalf("output %s", plan.Outputs[0].Value)
	}
}

// A fetched file name that is no path below the root is refused before the
// tree is read.
func TestApplyTree_InvalidNames(t *testing.T) {
	t.Parallel()

	b := &config.GitOpsBinding{Name: "c", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}}
	for _, name := range []string{".", "/etc/x", "a/../b"} {
		fetched := fetchedTree()
		fetched.Files[name] = []byte("x")
		_, err := (&BindingApplier{}).ApplyTree(context.Background(), b, fetched, nil, &cluster{}, func(gitops.Event) {}, nil)
		if err == nil || !strings.Contains(err.Error(), "no path below its root") {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// The hash of a placement stored in placement.json does not depend on the
// passwords of the proxies.
func TestPlacementHash_NoCredentials(t *testing.T) {
	t.Parallel()

	region := &RegionConfig{Name: "eu-1", Address: "https://10.0.0.11:4646"}
	cfg := &Config{Proxies: []ProxyConfig{{Name: "corp", Type: "http", URL: "http://proxy:3128", Username: "bob", Password: "one"}}}
	before := cfg.PlacementHash(region, "", "corp")
	cfg.Proxies[0].Password, cfg.Proxies[0].SSHPassword = "two", "three"
	if after := cfg.PlacementHash(region, "", "corp"); after != before {
		t.Fatalf("the hash follows the password: %s, %s", before, after)
	}
	cfg.Proxies[0].URL = "http://other:3128"
	if cfg.PlacementHash(region, "", "corp") == before {
		t.Fatal("the hash does not follow the proxy")
	}
}

// A result of a probe that is remembered stays that of its configuration: one that has no
// SSH agent and no certificate has the hash of the versions that did not know them.
func TestPlacementHash_AgentAndCertificate(t *testing.T) {
	t.Parallel()

	region := &RegionConfig{Name: "eu-1", Address: "https://10.0.0.11:4646"}
	cfg := &Config{Proxies: []ProxyConfig{{Name: "jump", Type: "ssh", Host: "bastion", SSHUser: "deploy", SSHKeyPath: "key"}}}
	seen := map[string]bool{}
	for _, change := range []func(*ProxyConfig){
		func(*ProxyConfig) {},
		func(p *ProxyConfig) { p.SSHAgent = true },
		func(p *ProxyConfig) { p.SSHCertificatePath = "cert" },
	} {
		change(&cfg.Proxies[0])
		seen[cfg.PlacementHash(region, "", "jump")] = true
	}
	if len(seen) != 3 || !seen["64eb60f8def4eafa"] {
		t.Errorf("got the hashes %v", seen)
	}
}
