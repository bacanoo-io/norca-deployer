// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// RebalancerConfig is the rebalancer block written into the server block of
// every server: the settings of the rebalancer that runs on the leader and
// drains the nodes of fragmented pools, or nodes that blocked work needs.
// Every key left unset keeps the default of Norca.
type RebalancerConfig struct {
	// Enabled starts the rebalancer on the leader (default false).
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// DryRun makes the rebalancer publish its decisions without draining.
	DryRun *bool `yaml:"dry_run,omitempty" json:"dry_run,omitempty"`
	// Interval is how often the pools are looked at (a Go duration, at least
	// 30s).
	Interval string `yaml:"interval,omitempty" json:"interval,omitempty"`
	// MaxConcurrentDrains is the number of rebalance drains that may run at
	// the same time.
	MaxConcurrentDrains int `yaml:"max_concurrent_drains,omitempty" json:"max_concurrent_drains,omitempty"`
	// DrainTimeout is how long a rebalance drain may take (a Go duration).
	DrainTimeout string `yaml:"drain_timeout,omitempty" json:"drain_timeout,omitempty"`
	// FragmentationThreshold is the fragmentation from which on a pool is
	// rebalanced, 0 to 1.
	FragmentationThreshold *float64 `yaml:"fragmentation_threshold,omitempty" json:"fragmentation_threshold,omitempty"`
	// MinImprovement is the smallest improvement that makes a drain worth
	// starting, 0 to 1: how much larger the largest free block of CPU or of
	// memory on one node gets, as a share of the drained node. It does not
	// depend on the number of nodes.
	MinImprovement *float64 `yaml:"min_improvement,omitempty" json:"min_improvement,omitempty"`
	// MaxCandidateUtilization is the highest utilization of a node that may
	// be drained, 0 to 1.
	MaxCandidateUtilization *float64 `yaml:"max_candidate_utilization,omitempty" json:"max_candidate_utilization,omitempty"`
	// MaxTargetUtilization is the highest utilization a node may reach by
	// taking over drained work, 0 to 1.
	MaxTargetUtilization *float64 `yaml:"max_target_utilization,omitempty" json:"max_target_utilization,omitempty"`
	// MaxScoreLoss is the most an allocation of a drained node may lose of
	// the score the scheduler gives it for its own preferences (affinity,
	// spread, not sharing a node with others of its group), the bin packing
	// part left out: a number of at least 0, not limited to 1 (default 0.5 in
	// Norca). It holds for the drains the rebalancer plans itself, not for a
	// manual move. 1000000 allows every loss in practice, a small number does
	// not, as the score of an uneven spread has no limit.
	MaxScoreLoss *float64 `yaml:"max_score_loss,omitempty" json:"max_score_loss,omitempty"`
	// NodeCooldown is how long a drained node is left alone (a Go duration).
	NodeCooldown string `yaml:"node_cooldown,omitempty" json:"node_cooldown,omitempty"`
	// NodePools are the pools that are rebalanced; all when empty.
	NodePools []string `yaml:"node_pools,omitempty" json:"node_pools,omitempty"`
	// MinPoolNodes is the smallest pool that is rebalanced.
	MinPoolNodes int `yaml:"min_pool_nodes,omitempty" json:"min_pool_nodes,omitempty"`
	// CancelOnBlockedEvals cancels a drain, at the next pass, when the
	// replacement of an allocation it moved finds no place (default true in
	// Norca).
	CancelOnBlockedEvals *bool `yaml:"cancel_on_blocked_evals,omitempty" json:"cancel_on_blocked_evals,omitempty"`
	// AfterDrain is the eligibility of a node after its drain: eligible
	// (default) or ineligible.
	AfterDrain string `yaml:"after_drain,omitempty" json:"after_drain,omitempty"`
	// Scope is where work may move: datacenter (default) or region.
	Scope string `yaml:"scope,omitempty" json:"scope,omitempty"`
	// Trigger is what a drain is started for: fragmentation (default in
	// Norca), to make a larger free block in a fragmented pool, or blocked,
	// only to make room for work that the scheduler found no place for. With
	// blocked, FragmentationThreshold and MinImprovement do not apply and
	// AfterDrain must be eligible.
	Trigger string `yaml:"trigger,omitempty" json:"trigger,omitempty"`
}

// The defaults of the rebalancer of Norca that its checks compare.
const (
	defaultRebalancerCandidateUtilization = 0.4
	defaultRebalancerTargetUtilization    = 0.85
)

// minRebalancerInterval is the shortest interval that Norca takes.
const minRebalancerInterval = 30 * time.Second

// Empty reports whether the block sets nothing: no block is written then.
func (r *RebalancerConfig) Empty() bool {
	return r == nil || (r.Enabled == nil && r.DryRun == nil && r.Interval == "" && r.MaxConcurrentDrains == 0 &&
		r.DrainTimeout == "" && r.FragmentationThreshold == nil && r.MinImprovement == nil &&
		r.MaxCandidateUtilization == nil && r.MaxTargetUtilization == nil && r.MaxScoreLoss == nil && r.NodeCooldown == "" &&
		r.NodePools == nil && r.MinPoolNodes == 0 && r.CancelOnBlockedEvals == nil && r.AfterDrain == "" &&
		r.Scope == "" && r.Trigger == "")
}

// validateRebalancer mirrors the checks of the Norca server, with the texts
// of its agent, in its order: a duration that does not parse is reported
// alone, then every fault of the values, one per line.
//
// max_concurrent_drains and min_pool_nodes are plain ints, and 0 means not
// set: no key is written, and the default of Norca applies (1 and 3). It
// refuses a negative max_concurrent_drains and a min_pool_nodes of 1 or a
// negative one. Every other key is checked fully; a key that is not set is
// checked at the default of Norca where another key is compared with it.
func (p *DeploymentPlan) validateRebalancer() error {
	r := p.Rebalancer
	if r.Empty() {
		return nil
	}
	durations := map[string]time.Duration{
		"interval": 5 * time.Minute, "drain_timeout": time.Hour, "node_cooldown": 6 * time.Hour,
	}
	for _, d := range []struct{ key, value string }{
		{"interval", r.Interval}, {"drain_timeout", r.DrainTimeout}, {"node_cooldown", r.NodeCooldown},
	} {
		if d.value == "" {
			continue
		}
		v, err := time.ParseDuration(d.value)
		if err != nil {
			return fmt.Errorf("rebalancer.%s can't parse time duration %s", d.key, d.value)
		}
		durations[d.key] = v
	}

	var errs []error
	if d := durations["interval"]; d < minRebalancerInterval {
		errs = append(errs, fmt.Errorf("rebalancer.interval must be at least %s, not %s", minRebalancerInterval, d))
	}
	if r.MaxConcurrentDrains < 0 {
		errs = append(errs, fmt.Errorf("rebalancer.max_concurrent_drains must be at least 1, not %d", r.MaxConcurrentDrains))
	}
	if d := durations["drain_timeout"]; d <= 0 {
		errs = append(errs, fmt.Errorf("rebalancer.drain_timeout must be greater than 0, not %s", d))
	}
	candidate, target := defaultRebalancerCandidateUtilization, defaultRebalancerTargetUtilization
	if r.MaxCandidateUtilization != nil {
		candidate = *r.MaxCandidateUtilization
	}
	if r.MaxTargetUtilization != nil {
		target = *r.MaxTargetUtilization
	}
	for _, f := range []struct {
		key   string
		value *float64
	}{
		{"fragmentation_threshold", r.FragmentationThreshold},
		{"min_improvement", r.MinImprovement},
		{"max_candidate_utilization", r.MaxCandidateUtilization},
		{"max_target_utilization", r.MaxTargetUtilization},
	} {
		// Written so that NaN fails too.
		if f.value != nil && !(*f.value >= 0 && *f.value <= 1) {
			errs = append(errs, fmt.Errorf("rebalancer.%s must be between 0 and 1, not %g", f.key, *f.value))
		}
	}
	if candidate >= target {
		errs = append(errs, fmt.Errorf("rebalancer.max_candidate_utilization must be less than rebalancer.max_target_utilization, not %g >= %g",
			candidate, target))
	}
	// Written so that NaN fails too.
	if v := r.MaxScoreLoss; v != nil && !(*v >= 0 && !math.IsInf(*v, 1)) {
		errs = append(errs, fmt.Errorf("rebalancer.max_score_loss must be a number of at least 0, not %g", *v))
	}
	if d := durations["node_cooldown"]; d < 0 {
		errs = append(errs, fmt.Errorf("rebalancer.node_cooldown must not be negative, not %s", d))
	}
	if r.MinPoolNodes != 0 && r.MinPoolNodes < 2 {
		errs = append(errs, fmt.Errorf("rebalancer.min_pool_nodes must be at least 2, not %d", r.MinPoolNodes))
	}
	switch r.AfterDrain {
	case "", "eligible", "ineligible":
	default:
		errs = append(errs, fmt.Errorf("rebalancer.after_drain must be %q or %q, not %q", "eligible", "ineligible", r.AfterDrain))
	}
	switch r.Scope {
	case "", "datacenter", "region":
	default:
		errs = append(errs, fmt.Errorf("rebalancer.scope must be %q or %q, not %q", "datacenter", "region", r.Scope))
	}
	switch r.Trigger {
	case "", "fragmentation", "blocked":
	default:
		errs = append(errs, fmt.Errorf("rebalancer.trigger must be %q or %q, not %q", "fragmentation", "blocked", r.Trigger))
	}
	// An ineligible node would be kept from the work it was emptied for.
	if r.Trigger == "blocked" && r.AfterDrain == "ineligible" {
		errs = append(errs, fmt.Errorf("rebalancer.after_drain must be %q with rebalancer.trigger = %q", "eligible", "blocked"))
	}
	return errors.Join(errs...)
}
