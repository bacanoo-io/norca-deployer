// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestGenerateAutopilotBlock(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{
				{Host: "10.0.0.1", Hostname: "m1"},
				{Host: "10.0.0.2", Hostname: "m2", ServerSettings: &config.ServerSettings{Role: "standby"}},
			},
			Clients: []config.NodeConfig{{Host: "10.0.0.9", Hostname: "c1"}},
		},
	}
	plan.SetDefaults()
	gen := func(node *config.NodeConfig, master bool) string {
		return GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), master, GenOptions{})
	}
	if hcl := gen(&plan.Inventory.Masters[0], true); strings.Contains(hcl, "autopilot") {
		t.Fatalf("autopilot block without the plan setting it:\n%s", hcl)
	}

	plan.Autopilot = &config.AutopilotConfig{TargetVoters: 1, StandbyFailoverAfter: "2m"}
	want := "autopilot {\n  target_voters          = 1\n  standby_failover_after = \"2m\"\n}\n"
	for i := range plan.Inventory.Masters {
		if hcl := gen(&plan.Inventory.Masters[i], true); !strings.Contains(hcl, want) {
			t.Errorf("%s: norca.hcl lacks\n%s\n%s", plan.Inventory.Masters[i].Hostname, want, hcl)
		}
	}
	if hcl := gen(&plan.Inventory.Clients[0], false); strings.Contains(hcl, "autopilot") {
		t.Errorf("a client got the autopilot block:\n%s", hcl)
	}

	plan.Autopilot = &config.AutopilotConfig{StandbyCooldown: "10m"}
	if hcl := gen(&plan.Inventory.Masters[0], true); !strings.Contains(hcl, "autopilot {\n  standby_cooldown = \"10m\"\n}\n") {
		t.Errorf("norca.hcl lacks the cooldown alone:\n%s", hcl)
	}
}

// liveAutopilot is the autopilot configuration as the API answers it, with
// the durations in the form given.
func liveAutopilot(target int, failover, cooldown any, index int) string {
	data, _ := json.Marshal(map[string]any{
		"CleanupDeadServers":      true,
		"LastContactThreshold":    int64(200_000_000),
		"MaxTrailingLogs":         250,
		"MinQuorum":               0,
		"ServerStabilizationTime": "10s",
		"EnableRedundancyZones":   false,
		"DisableUpgradeMigration": false,
		"EnableCustomUpgrades":    false,
		"TargetVoters":            target,
		"StandbyFailoverAfter":    failover,
		"StandbyCooldown":         cooldown,
		"CreateIndex":             4,
		"ModifyIndex":             index,
	})
	return "< HTTP/1.1 200 OK\n" + string(data)
}

const autopilotPath = "/v1/operator/autopilot/configuration"

func TestApplyAutopilot(t *testing.T) {
	plan := strings.Replace(bootstrapPlan, "inventory:", "autopilot: {target_voters: 1, standby_failover_after: 2m}\ninventory:", 1)

	t.Run("changed fields are written over the live configuration", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		// The durations come as nanoseconds here, as strings elsewhere.
		api.answers["GET "+autopilotPath] = liveAutopilot(0, int64(60_000_000_000), "5m0s", 7)
		api.answers["PUT "+autopilotPath] = "< HTTP/1.1 200 OK\ntrue"
		if err := r.applyAutopilot(first, "token"); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(api.calls, "\n"); got != "GET "+autopilotPath+"\nPUT "+autopilotPath+"?cas=7" {
			t.Fatalf("calls:\n%s", got)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(api.bodies["PUT "+autopilotPath+"?cas=7"]), &body); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{
			"TargetVoters": 1.0, "StandbyFailoverAfter": "2m0s", "StandbyCooldown": "5m0s",
			"CleanupDeadServers": true, "MaxTrailingLogs": 250.0,
			"LastContactThreshold": "200ms", "ServerStabilizationTime": "10s",
		}
		for k, v := range want {
			if body[k] != v {
				t.Errorf("%s = %v (%T), want %v", k, body[k], body[k], v)
			}
		}
		for _, k := range []string{"CreateIndex", "ModifyIndex"} {
			if _, ok := body[k]; ok {
				t.Errorf("the body keeps %s: %v", k, body)
			}
		}
	})

	t.Run("a configuration as the plan says is not written", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		api.answers["GET "+autopilotPath] = liveAutopilot(1, "2m0s", "5m0s", 9)
		if err := r.applyAutopilot(first, "token"); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(api.calls, "\n"); got != "GET "+autopilotPath {
			t.Fatalf("calls:\n%s", got)
		}
	})

	t.Run("a failed check-and-set reads again", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		api.queued["GET "+autopilotPath] = []string{liveAutopilot(0, "1m0s", "5m0s", 7)}
		api.answers["GET "+autopilotPath] = liveAutopilot(3, "1m0s", "5m0s", 8)
		api.queued["PUT "+autopilotPath] = []string{"< HTTP/1.1 200 OK\nfalse"}
		api.answers["PUT "+autopilotPath] = "< HTTP/1.1 200 OK\ntrue"
		if err := r.applyAutopilot(first, "token"); err != nil {
			t.Fatal(err)
		}
		want := []string{"GET " + autopilotPath, "PUT " + autopilotPath + "?cas=7", "GET " + autopilotPath, "PUT " + autopilotPath + "?cas=8"}
		if got := strings.Join(api.calls, "\n"); got != strings.Join(want, "\n") {
			t.Fatalf("calls:\n%s", got)
		}
	})

	t.Run("a check-and-set that keeps failing stops the apply", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		api.answers["GET "+autopilotPath] = liveAutopilot(0, "1m0s", "5m0s", 7)
		api.answers["PUT "+autopilotPath] = "< HTTP/1.1 200 OK\nfalse"
		err := r.applyAutopilot(first, "token")
		if err == nil || !strings.Contains(err.Error(), "check-and-set") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("an error of the API stops the apply", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		api.answers["GET "+autopilotPath] = "< HTTP/1.1 403 Forbidden\nPermission denied"
		err := r.applyAutopilot(first, "token")
		if err == nil || !strings.Contains(err.Error(), "autopilot configuration") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("without a management token nothing is written", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, plan)
		if err := r.applyAutopilot(first, ""); err != nil {
			t.Fatal(err)
		}
		if len(api.calls) != 0 {
			t.Fatalf("calls: %v", api.calls)
		}
	})

	t.Run("a plan without the section reads nothing", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, bootstrapPlan)
		if err := r.applyAutopilot(first, "token"); err != nil {
			t.Fatal(err)
		}
		if len(api.calls) != 0 {
			t.Fatalf("calls: %v", api.calls)
		}
	})
}
