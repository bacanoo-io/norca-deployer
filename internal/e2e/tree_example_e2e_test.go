// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"bytes"
	"cmp"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestExamplePlan has the servers plan the example tree
// (examples/workbook/cluster-config) with its startup configuration: every file
// of every kind must be one the servers take. The agent runs without ACLs,
// so the ACL kinds of the example (policy, role, auth method, binding rule)
// are the changes they may refuse.
// NORCA_E2E_WORKBOOK=1, NORCA_ADDR.
func TestExamplePlan(t *testing.T) {
	if os.Getenv("NORCA_E2E_WORKBOOK") == "" {
		t.Skip("NORCA_E2E_WORKBOOK is not set")
	}
	n := &norca{t: t, addr: cmp.Or(os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646")}
	if code, body := n.do(http.MethodGet, "/v1/agent/self", nil); code != http.StatusOK {
		t.Fatalf("the agent at %s: %d %s", n.addr, code, body)
	}
	bin := buildDeployer(t)
	example := filepath.Join("..", "..", "examples", "workbook")

	cmd := exec.Command(bin, "workbook", "plan", "--format", "json", "-d", filepath.Join(example, "cluster-config"), //nolint:gosec // the binary the test built
		"--config", filepath.Join(example, "norca-workbook.hcl"), "--server", n.addr)
	cmd.Env = append(os.Environ(), "APP_DB_PASSWORD=example", "APP_OIDC_CLIENT_SECRET=example-client-secret")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil && !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("plan: %v\n%s\n%s", err, errOut.String(), out.String())
	}

	var plan struct {
		Stacks []struct {
			Stack string `json:"stack"`
			Plan  struct {
				Releases []struct {
					Action  string `json:"action"`
					Changes []struct {
						Kind, Name, Action, Error string
					} `json:"changes"`
				} `json:"releases"`
			} `json:"plan"`
		} `json:"stacks"`
	}
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}

	kinds := map[string]bool{}
	for _, s := range plan.Stacks {
		for _, r := range s.Plan.Releases {
			for _, c := range r.Changes {
				kinds[c.Kind] = true
				switch {
				case c.Error == "":
				case strings.HasPrefix(c.Kind, "acl-") && strings.Contains(c.Error, "ACL support disabled"):
				default:
					t.Errorf("stack %s: the servers refuse the %s %s: %s", s.Stack, c.Kind, c.Name, c.Error)
				}
			}
		}
	}
	t.Logf("kinds planned: %v", kinds)
	if strings.Contains(out.String(), "example-client-secret") {
		t.Errorf("the plan shows the client secret of the auth method:\n%s", out.String())
	}

	for _, k := range []string{
		"namespace", "quota", "node-pool", "acl-policy", "acl-role", "acl-auth-method", "acl-binding-rule",
		"admin-network-policy", "network-policy", "service-intention", "admission-policy",
		"object-kind", "object", "external-service", "variable", "job", "scheduler-config", "autopilot-config", "kv-entry",
	} {
		if !kinds[k] {
			t.Errorf("the plan has no %s change:\n%s", k, out.String())
		}
	}
}
