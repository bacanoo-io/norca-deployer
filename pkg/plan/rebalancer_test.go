// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestValidateRebalancer(t *testing.T) {
	yes := true
	f := func(v float64) *float64 { return &v }
	for name, r := range map[string]*RebalancerConfig{
		"none":               nil,
		"empty":              {},
		"unset drains":       {MaxConcurrentDrains: 0},
		"shortest interval":  {Interval: "30s"},
		"no score loss":      {MaxScoreLoss: f(0)},
		"score loss above 1": {MaxScoreLoss: f(10)},
		"full": {Enabled: &yes, DryRun: &yes, Interval: "2m", MaxConcurrentDrains: 2, DrainTimeout: "30m",
			FragmentationThreshold: f(0.6), MinImprovement: f(0.05), MaxCandidateUtilization: f(0.3),
			MaxTargetUtilization: f(0.9), MaxScoreLoss: f(0.25), NodeCooldown: "0s", NodePools: []string{"web"}, MinPoolNodes: 2,
			CancelOnBlockedEvals: &yes, AfterDrain: "ineligible", Scope: "region", Trigger: "fragmentation"},
		"blocked work":                        {Trigger: "blocked"},
		"blocked work, after_drain set":       {Trigger: "blocked", AfterDrain: "eligible"},
		"ineligible with the default trigger": {AfterDrain: "ineligible"},
	} {
		p := validPlan()
		p.Rebalancer = r
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for want, r := range map[string]*RebalancerConfig{
		"rebalancer.interval must be at least 30s, not 0s":                                                          {Interval: "0s"},
		"rebalancer.interval must be at least 30s, not -1m0s":                                                       {Interval: "-1m"},
		"rebalancer.interval must be at least 30s, not 29.999s":                                                     {Interval: "29999ms"},
		"rebalancer.drain_timeout must be greater than 0, not 0s":                                                   {DrainTimeout: "0s"},
		"rebalancer.max_concurrent_drains must be at least 1, not -1":                                               {MaxConcurrentDrains: -1},
		"rebalancer.fragmentation_threshold must be between 0 and 1, not 1.5":                                       {FragmentationThreshold: f(1.5)},
		"rebalancer.min_improvement must be between 0 and 1, not -0.1":                                              {MinImprovement: f(-0.1)},
		"rebalancer.max_candidate_utilization must be between 0 and 1, not 2":                                       {MaxCandidateUtilization: f(2)},
		"rebalancer.max_target_utilization must be between 0 and 1, not 1.01":                                       {MaxTargetUtilization: f(1.01)},
		"rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not 0.9 >= 0.85": {MaxCandidateUtilization: f(0.9)},
		"rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not 0.4 >= 0.3":  {MaxTargetUtilization: f(0.3)},
		"rebalancer.max_score_loss must be a number of at least 0, not -0.1":                                        {MaxScoreLoss: f(-0.1)},
		"rebalancer.max_score_loss must be a number of at least 0, not NaN":                                         {MaxScoreLoss: f(math.NaN())},
		"rebalancer.max_score_loss must be a number of at least 0, not +Inf":                                        {MaxScoreLoss: f(math.Inf(1))},
		"rebalancer.max_score_loss must be a number of at least 0, not -Inf":                                        {MaxScoreLoss: f(math.Inf(-1))},
		"rebalancer.node_cooldown must not be negative, not -1s":                                                    {NodeCooldown: "-1s"},
		"rebalancer.min_pool_nodes must be at least 2, not 1":                                                       {MinPoolNodes: 1},
		"rebalancer.min_pool_nodes must be at least 2, not -3":                                                      {MinPoolNodes: -3},
		`rebalancer.after_drain must be "eligible" or "ineligible", not "delete"`:                                   {AfterDrain: "delete"},
		`rebalancer.scope must be "datacenter" or "region", not "zone"`:                                             {Scope: "zone"},
		`rebalancer.trigger must be "fragmentation" or "blocked", not "always"`:                                     {Trigger: "always"},
		`rebalancer.after_drain must be "eligible" with rebalancer.trigger = "blocked"`:                             {Trigger: "blocked", AfterDrain: "ineligible"},
		"rebalancer.interval can't parse time duration 5 minutes":                                                   {Interval: "5 minutes"},
		"rebalancer.drain_timeout can't parse time duration 1":                                                      {DrainTimeout: "1"},
		"rebalancer.node_cooldown can't parse time duration x":                                                      {NodeCooldown: "x"},
	} {
		p := validPlan()
		p.Rebalancer = r
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want an error with %q", r, err, want)
		}
	}
}

// A block that sets only max_score_loss is written, 0 included.
func TestRebalancerEmptyMaxScoreLoss(t *testing.T) {
	for _, v := range []float64{0, 0.5} {
		if (&RebalancerConfig{MaxScoreLoss: &v}).Empty() {
			t.Errorf("max_score_loss %g: the block is empty", v)
		}
	}
}

// A block that sets only trigger is written.
func TestRebalancerEmptyTrigger(t *testing.T) {
	if (&RebalancerConfig{Trigger: "blocked"}).Empty() {
		t.Error("the block is empty")
	}
}

// Several faults come in the order of the agent, one per line; a duration
// that does not parse is reported alone, as the agent does.
func TestValidateRebalancerOrder(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	p := validPlan()
	p.Rebalancer = &RebalancerConfig{
		Interval: "0s", MaxConcurrentDrains: -1, DrainTimeout: "-5s",
		FragmentationThreshold: f(1.5), MinImprovement: f(-1),
		MaxCandidateUtilization: f(0.9), MaxTargetUtilization: f(0.85), MaxScoreLoss: f(-1),
		NodeCooldown: "-1m", MinPoolNodes: 1, AfterDrain: "delete", Scope: "zone", Trigger: "always",
	}
	want := strings.Join([]string{
		"rebalancer.interval must be at least 30s, not 0s",
		"rebalancer.max_concurrent_drains must be at least 1, not -1",
		"rebalancer.drain_timeout must be greater than 0, not -5s",
		"rebalancer.fragmentation_threshold must be between 0 and 1, not 1.5",
		"rebalancer.min_improvement must be between 0 and 1, not -1",
		"rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not 0.9 >= 0.85",
		"rebalancer.max_score_loss must be a number of at least 0, not -1",
		"rebalancer.node_cooldown must not be negative, not -1m0s",
		"rebalancer.min_pool_nodes must be at least 2, not 1",
		`rebalancer.after_drain must be "eligible" or "ineligible", not "delete"`,
		`rebalancer.scope must be "datacenter" or "region", not "zone"`,
		`rebalancer.trigger must be "fragmentation" or "blocked", not "always"`,
	}, "\n")
	if err := p.validateRebalancer(); err == nil || err.Error() != want {
		t.Errorf("got\n%v\nwant\n%s", err, want)
	}
	p.Rebalancer = &RebalancerConfig{AfterDrain: "ineligible", Scope: "zone", Trigger: "blocked"}
	want = `rebalancer.scope must be "datacenter" or "region", not "zone"` + "\n" +
		`rebalancer.after_drain must be "eligible" with rebalancer.trigger = "blocked"`
	if err := p.validateRebalancer(); err == nil || err.Error() != want {
		t.Errorf("got\n%v\nwant\n%s", err, want)
	}
	p.Rebalancer.Interval = "soon"
	p.Rebalancer.NodeCooldown = "later"
	if err := p.validateRebalancer(); err == nil || err.Error() != "rebalancer.interval can't parse time duration soon" {
		t.Errorf("a duration that does not parse: %v", err)
	}
}

func TestRebalancerLoadsFromYAMLAndHCL(t *testing.T) {
	yamlPlan, err := loadPlanText(t, "plan.yaml", `
rebalancer:
  enabled: true
  dry_run: true
  interval: 2m
  min_improvement: 0.05
  node_pools: [web]
  scope: region
  trigger: blocked
`+rebalancerMasters, nil)
	if err != nil {
		t.Fatal(err)
	}
	hclPlan, err := loadPlanText(t, "plan.hcl", `
rebalancer {
  enabled         = true
  dry_run         = true
  interval        = "2m"
  min_improvement = 0.05
  node_pools      = ["web"]
  scope           = "region"
  trigger         = "blocked"
}
`+rebalancerMastersHCL, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := hclPlan.Rebalancer
	if r == nil || r.Enabled == nil || !*r.Enabled || !*r.DryRun || r.Interval != "2m" || *r.MinImprovement != 0.05 ||
		!reflect.DeepEqual(r.NodePools, []string{"web"}) || r.Scope != "region" || r.Trigger != "blocked" {
		t.Fatalf("hcl rebalancer = %+v", r)
	}
	if !reflect.DeepEqual(yamlPlan.Rebalancer, hclPlan.Rebalancer) {
		t.Errorf("yaml %+v != hcl %+v", yamlPlan.Rebalancer, hclPlan.Rebalancer)
	}
}

const rebalancerMasters = `
inventory:
  masters:
    - host: 10.0.0.1
`

const rebalancerMastersHCL = `
inventory {
  masters { host = "10.0.0.1" }
}
`
