// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tree

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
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
