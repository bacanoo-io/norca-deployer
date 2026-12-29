// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/hcl/ast"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Each secret that a run reads or decrypts is one that no output has.
func TestRunner_KnowsItsSecrets(t *testing.T) {
	const secret = "s3cret-of-the-run"
	knows := func(t *testing.T, r *Runner, text string) {
		t.Helper()
		if got := r.redactor().text("a " + text + " b"); got != "a "+notShown+" b" {
			t.Errorf("got %q", got)
		}
	}
	runner := func() *Runner { return &Runner{plan: &config.DeploymentPlan{}, reading: &reading{}} }

	t.Run("an encrypted value", func(t *testing.T) {
		r := runner()
		r.vault = testVault(t)
		enc, err := r.vault.Encrypt(secret)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.resolveSecret(enc); got != secret || err != nil {
			t.Fatalf("got %q, %v", got, err)
		}
		knows(t, r, secret)
	})
	t.Run("the gossip key", func(t *testing.T) {
		r := runner()
		r.gossipKey = secret
		knows(t, r, secret)
	})
	t.Run("the key of the backups", func(t *testing.T) {
		r := runner()
		r.backupSigning.key = []byte("-----BEGIN PRIVATE KEY-----\n" + secret + "\n-----END PRIVATE KEY-----\n")
		knows(t, r, secret)
	})
	t.Run("a file for the owner of the admission webhooks", func(t *testing.T) {
		r := runner()
		r.admissionFiles = []admissionFile{{content: []byte(secret), mode: 0o600}, {content: []byte("a public certificate"), mode: 0o644}}
		knows(t, r, secret)
		if got := r.redactor().text("a public certificate"); got != "a public certificate" {
			t.Errorf("a file for all: %q", got)
		}
	})
	t.Run("generated values and files", func(t *testing.T) {
		c, f := appliedClusterRead(t, clusterPlan)
		writeFiles(t, c.plan.BaseDir(), map[string]string{"file.txt": secret + "\n"})
		changePlan(t, c, `api_token: "!generate:app"`, `api_token: "!generate:app", other: "@file.txt"`)
		var made string
		for call, body := range f.sent {
			if _, after, ok := strings.Cut(body, `"api_token":"`); ok && strings.HasPrefix(call, "PUT ") {
				made, _, _ = strings.Cut(after, `"`)
			}
		}
		if len(made) < minSecretPart {
			t.Fatalf("the apply made %q", made)
		}
		r := c.runner()
		clusterOf(t, c, r, "")
		knows(t, r, made)
		knows(t, r, secret)
	})
}

// What an apply leaves alone is no change.
func TestPreviewCluster_LeftAlone(t *testing.T) {
	t.Run("secrets of an external store", func(t *testing.T) {
		c, f := appliedClusterRead(t, clusterPlan)
		f.answers["GET /v1/secrets"] = answer200 + "[]"
		changePlan(t, c, "secrets:\n", "secrets:\n  store: external\n")
		sameLines(t, clusterOf(t, c, c.runner(), ""), nil)
	})
	t.Run("a norca-system that the plan does not list", func(t *testing.T) {
		c, f := appliedClusterRead(t, clusterPlan)
		if err := os.RemoveAll(filepath.Join(c.plan.BaseDir(), config.StateDirName, "namespaces")); err != nil {
			t.Fatal(err)
		}
		f.answers["GET /v1/namespace/norca-system"] = answer200 + `{"Name":"norca-system","Description":"of the user","ModifyIndex":3}`
		f.answers["GET /v1/namespace/shop"] = answer200 + `{"Name":"shop","Description":"the shop","ModifyIndex":3}`
		sameLines(t, clusterOf(t, c, c.runner(), ""), nil)
		if !slices.ContainsFunc(f.calls, func(s string) bool { return strings.Contains(s, "norca-system") }) {
			t.Error("the plan did not look at norca-system: the test shows nothing")
		}
	})
}

func TestPreviewCluster_Workbook(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan)
	r.plan.Tree = &config.TreeStage{Path: "tree"}
	sameLines(t, previewFirst(t, r, first, api, "workbook"), []string{"run workbook tree: not compared: it runs at every apply"})
}

// A first server whose connection broke is not asked again.
func TestPreviewCluster_LostServer(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan)
	first.lost = true
	got := previewFirst(t, r, first, api, "")
	if len(got) == 0 || len(api.calls) > 0 {
		t.Errorf("calls %q, got %q", api.calls, got)
	}
	for _, line := range got {
		if !strings.HasSuffix(line, "not compared: the connection to the first server "+config.NodeKey(first.node)+" broke") {
			t.Errorf("got %q", line)
		}
	}
}

// A first server that stops to answer costs one limit, and the nodes are there.
func TestPreviewCluster_ServerThatHangs(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	setReadLimit(t, 300*time.Millisecond)
	end := make(chan struct{})
	t.Cleanup(func() { close(end) })
	answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, autopilotPath) {
			<-end
		}
		return "", nil, false
	})
	start := time.Now()
	res, err := c.runner().Preview(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the plan took %s", d)
	}
	if len(res.Nodes) != 2 || res.Nodes[0].Error != "" || res.Nodes[1].Error != "" {
		t.Errorf("nodes %+v", res.Nodes)
	}
	asked := 0
	for _, ch := range res.Cluster {
		if ch.Kind != "unknown" {
			t.Errorf("got %+v", ch)
		}
		if strings.Contains(ch.Detail, "no answer within 300ms") {
			asked++
		}
	}
	if asked < 2 || slices.ContainsFunc(f.calls, func(s string) bool { return strings.Contains(s, "stack") }) {
		t.Errorf("calls %q, got %+v", f.calls, res.Cluster)
	}
}

// Nothing is shown of a text over which the parser panics.
func TestShownHCL_ParserPanic(t *testing.T) {
	old := parseHCLText
	parseHCLText = func([]byte) (*ast.File, error) { panic("a") }
	defer func() { parseHCLText = old }()
	if got, ok := shownHCL("name = \"n\"\n", nil); ok || got.text != "" {
		t.Errorf("got %+v, %t", got, ok)
	}
	if got := changeOf(t, norcaHCL, "name = \"n\"\n", "name = \"m\"\n"); !got.Secret || got.Diff != nil {
		t.Errorf("got %+v", got)
	}
}
