// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// node_drift_interval is off by default, at least ten minutes, and belongs to
// a block that is enabled. The daemon has one.
func TestNodeDriftInterval(t *testing.T) {
	const top = "gitops:\n  enabled: true\n  node_drift_interval: 6h\n"
	tests := []struct {
		name, plan string
		want       time.Duration
		err        string
	}{
		{"no gitops", "", 0, ""},
		{"not set", "gitops:\n  enabled: true\n", 0, ""},
		{"set", top, 6 * time.Hour, ""},
		{"the least", "gitops:\n  enabled: true\n  node_drift_interval: 10m\n", 10 * time.Minute, ""},
		{"rigger.gitops", "rigger:\n  gitops:\n    enabled: true\n    node_drift_interval: 1h30m\n", 90 * time.Minute, ""},
		{"rigger.gitops does not set it", "rigger:\n  gitops:\n    enabled: true\n" + top, 6 * time.Hour, ""},
		{"the same value twice", "rigger:\n  gitops:\n    enabled: true\n    node_drift_interval: 360m\n" + top, 6 * time.Hour, ""},
		{"two values", "rigger:\n  gitops:\n    enabled: true\n    node_drift_interval: 1h\n" + top, 0,
			"gitops: node_drift_interval is 1h0m0s in rigger.gitops and 6h0m0s in gitops: the daemon has one"},
		{"below the least", "gitops:\n  enabled: true\n  node_drift_interval: 9m59s\n", 0,
			`gitops: node_drift_interval "9m59s": a duration of at least 10m, such as "6h", or leave the key out to turn the check off`},
		{"zero", "gitops:\n  enabled: true\n  node_drift_interval: 0s\n", 0, "a duration of at least 10m"},
		{"negative", "gitops:\n  enabled: true\n  node_drift_interval: -6h\n", 0, "a duration of at least 10m"},
		{"no duration", "gitops:\n  enabled: true\n  node_drift_interval: daily\n", 0, `node_drift_interval "daily": a duration of at least 10m`},
		{"no unit", "gitops:\n  enabled: true\n  node_drift_interval: 3600\n", 0, `node_drift_interval "3600": a duration of at least 10m`},
		{"off", "gitops:\n  enabled: true\n  node_drift_interval: \"off\"\n", 0, "leave the key out to turn the check off"},
		{"gitops not enabled", "gitops:\n  node_drift_interval: 6h\n", 0,
			"gitops: node_drift_interval needs enabled = true in the same block: the GitOps daemon compares the nodes"},
		{"the block with it is not enabled", "gitops:\n  enabled: true\nrigger:\n  gitops:\n    enabled: false\n    node_drift_interval: 6h\n", 0,
			"node_drift_interval needs enabled = true"},
		{"not enabled and wrong", "gitops:\n  node_drift_interval: 1s\n", 0, "a duration of at least 10m"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := LoadFromFile(writePlan(t, "p.yaml", tt.plan))
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := plan.NodeDriftInterval(); got != tt.want {
				t.Errorf("interval %s, want %s", got, tt.want)
			}
		})
	}
}

// The setting works in a plan in HCL, as the documentation writes it.
func TestNodeDriftInterval_HCL(t *testing.T) {
	plan, err := LoadFromFile(writePlan(t, "p.hcl", "rigger {\n  gitops {\n    enabled = true\n    node_drift_interval = \"6h\"\n"+
		"    notification \"ops\" {\n      url = \"https://hooks.example/x\"\n      events = [\"node-drifted\", \"failed\"]\n    }\n  }\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.NodeDriftInterval(); got != 6*time.Hour {
		t.Errorf("interval %s", got)
	}
}

// A notification can name the event of the nodes. It belongs to no binding, so
// one with a filter of bindings never gets it, and naming both is an error.
func TestNodeDriftNotification(t *testing.T) {
	const head = "gitops:\n  enabled: true\n  bindings:\n    - {name: a, policy: {mode: plan-only}, forgejo: {url: \"https://git.example/o/r.git\"}}\n"
	note := func(rest string) string {
		return "  notifications:\n    - {name: ops, url: \"https://hooks.example/x\"" + rest + "}\n"
	}
	const on = "  node_drift_interval: 6h\n"
	tests := []struct {
		name, plan string
		wants      bool
		warning    bool
		err        string
	}{
		{"every event", head + on + note(""), true, false, ""},
		{"named", head + on + note(", events: [node-drifted]"), true, false, ""},
		{"another event", head + on + note(", events: [drifted]"), false, false, ""},
		{"a filter of bindings", head + on + note(", bindings: [a]"), false, false, ""},
		{"named with a filter of bindings", head + on + note(", events: [failed, node-drifted], bindings: [a]"), false, false,
			"gitops notification ops: the event node-drifted belongs to no binding, so it is never sent with a filter of bindings: use a notification without bindings"},
		{"named, and the check is off", head + note(", events: [node-drifted]"), true, true, ""},
		{"every event, and the check is off", head + note(""), true, false, ""},
		{"an unknown event", head + note(", events: [node-gone]"), false, false, "awaiting-approval, rejected, node-drifted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := LoadFromFile(writePlan(t, "p.yaml", tt.plan))
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			n := plan.GitOps.AllNotifications()[0]
			if got := n.Wants(NotifyNodeDrifted, ""); got != tt.wants {
				t.Errorf("wants the event: %t", got)
			}
			warned := slices.ContainsFunc(plan.gitOpsWarnings(), func(w string) bool {
				return w == "gitops notification ops: the event node-drifted is never sent: node_drift_interval is not set"
			})
			if warned != tt.warning {
				t.Errorf("warnings %q", plan.gitOpsWarnings())
			}
		})
	}
}

// The operator in the cluster reads its bindings with the events of a binding:
// the event of the nodes is not one of them.
func TestNotificationEvents_AreThoseOfBindings(t *testing.T) {
	if slices.Contains(NotificationEvents, NotifyNodeDrifted) {
		t.Error("the operator would take an event that it never sends")
	}
}
