// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// AutoscalerConfig is the autoscaler block written into the server block of
// every server: the settings of the built-in autoscaler, which runs on the
// leader. Every key left empty keeps the default of Norca. It is not the
// node_scaling section of the plan, which publishes what the node scaling
// operator needs to create nodes; node_scaling here are the choices of the
// leader between the node groups of a pool.
type AutoscalerConfig struct {
	// Enabled starts the built-in autoscaler on the leader (default true in
	// Norca).
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// DefaultEngine is the engine of the scaling policies that set none:
	// builtin (default) or external.
	DefaultEngine string `yaml:"default_engine,omitempty" json:"default_engine,omitempty"`

	// The Go durations of the policies and of the leader.
	MinEvalInterval           string `yaml:"min_eval_interval,omitempty" json:"min_eval_interval,omitempty"`
	MinCooldown               string `yaml:"min_cooldown,omitempty" json:"min_cooldown,omitempty"`
	DefaultEvaluationInterval string `yaml:"default_evaluation_interval,omitempty" json:"default_evaluation_interval,omitempty"`
	DefaultCooldown           string `yaml:"default_cooldown,omitempty" json:"default_cooldown,omitempty"`
	SettleTimeout             string `yaml:"settle_timeout,omitempty" json:"settle_timeout,omitempty"`
	HoldWarn                  string `yaml:"hold_warn,omitempty" json:"hold_warn,omitempty"`
	MetricsWindow             string `yaml:"metrics_window,omitempty" json:"metrics_window,omitempty"`
	ClientMetricsInterval     string `yaml:"client_metrics_interval,omitempty" json:"client_metrics_interval,omitempty"`
	ReportedTTLMax            string `yaml:"reported_ttl_max,omitempty" json:"reported_ttl_max,omitempty"`

	// PluginDir is the directory of the external APM and strategy plugins
	// on the servers. The deployer does not install the plugins.
	PluginDir string `yaml:"plugin_dir,omitempty" json:"plugin_dir,omitempty"`
	// EvalWorkers is how many policy evaluations run at once.
	EvalWorkers int `yaml:"eval_workers,omitempty" json:"eval_workers,omitempty"`
	// RateLimit (scaling actions per second) and RateLimitBurst are the
	// token bucket of the scaling actions of the region.
	RateLimit      float64 `yaml:"rate_limit,omitempty" json:"rate_limit,omitempty"`
	RateLimitBurst int     `yaml:"rate_limit_burst,omitempty" json:"rate_limit_burst,omitempty"`

	// APMs and Strategies are the apm and strategy blocks: named plugin
	// instances.
	APMs       []AutoscalerPlugin `yaml:"apms,omitempty" json:"apms,omitempty"`
	Strategies []AutoscalerPlugin `yaml:"strategies,omitempty" json:"strategies,omitempty"`

	// NodeScaling are the settings of node scaling for the groups of a pool
	// together, or the whole region.
	NodeScaling *AutoscalerNodeScaling `yaml:"node_scaling,omitempty" json:"node_scaling,omitempty"`
}

// AutoscalerPlugin is an apm or a strategy block.
type AutoscalerPlugin struct {
	// Name is the label of the block, the name a check uses.
	Name string `yaml:"name" json:"name"`
	// Driver is the plugin (default the name): a built-in one, or an
	// executable in plugin_dir.
	Driver string            `yaml:"driver,omitempty" json:"driver,omitempty"`
	Args   []string          `yaml:"args,omitempty" json:"args,omitempty"`
	Config map[string]string `yaml:"config,omitempty" json:"config,omitempty"`
	// Namespaces are the namespaces, or patterns of them (team-*), whose
	// scaling policies may use the source of an apm block; not set for all.
	Namespaces []string `yaml:"namespaces,omitempty" json:"namespaces,omitempty"`
}

// AutoscalerNodeScaling is the node_scaling block of the autoscaler.
type AutoscalerNodeScaling struct {
	// Expander is the group of a pool that grows for work that several
	// could take: spread (default), fill, priority or weighted.
	Expander string `yaml:"expander,omitempty" json:"expander,omitempty"`
	// Interval is how often the blocked work is looked at (a Go duration).
	Interval string `yaml:"interval,omitempty" json:"interval,omitempty"`
	// Pools override the settings for one node pool.
	Pools []AutoscalerNodePool `yaml:"pools,omitempty" json:"pools,omitempty"`
}

// AutoscalerNodePool is a pool block of node_scaling.
type AutoscalerNodePool struct {
	Name     string `yaml:"name" json:"name"`
	Expander string `yaml:"expander,omitempty" json:"expander,omitempty"`
	MaxNodes int    `yaml:"max_nodes,omitempty" json:"max_nodes,omitempty"`
	MaxStep  int    `yaml:"max_step,omitempty" json:"max_step,omitempty"`
	// MaxNodesCounts is what counts against max_nodes: ready (default) or
	// spec.
	MaxNodesCounts string `yaml:"max_nodes_counts,omitempty" json:"max_nodes_counts,omitempty"`
	// Balance lowers the group furthest above its share in a scale down
	// (default true in Norca).
	Balance *bool `yaml:"balance,omitempty" json:"balance,omitempty"`
	// ReserveDatacenterLoss keeps free in the groups what the work of
	// another datacenter of the pool would need of them.
	ReserveDatacenterLoss bool `yaml:"reserve_datacenter_loss,omitempty" json:"reserve_datacenter_loss,omitempty"`
}

// The defaults of the autoscaler of Norca that its checks compare.
const (
	defaultAutoscalerMetricsWindow         = 5 * time.Minute
	defaultAutoscalerClientMetricsInterval = 10 * time.Second
	minAutoscalerClientMetricsInterval     = time.Second
)

// The built-in plugins of the autoscaler of Norca.
var (
	builtinAutoscalerAPMs       = []string{"nomad-apm", "prometheus"}
	builtinAutoscalerStrategies = []string{"target-value", "threshold", "fixed-value", "pass-through", "backlog"}
	autoscalerExpanders         = []string{"spread", "fill", "priority", "weighted"}
)

// Empty reports whether the block sets nothing: no block is written then.
func (a *AutoscalerConfig) Empty() bool {
	return a == nil || (a.Enabled == nil && a.DefaultEngine == "" && a.MinEvalInterval == "" && a.MinCooldown == "" &&
		a.DefaultEvaluationInterval == "" && a.DefaultCooldown == "" && a.SettleTimeout == "" && a.HoldWarn == "" &&
		a.MetricsWindow == "" && a.ClientMetricsInterval == "" && a.ReportedTTLMax == "" && a.PluginDir == "" &&
		a.EvalWorkers == 0 && a.RateLimit == 0 && a.RateLimitBurst == 0 && len(a.APMs) == 0 && len(a.Strategies) == 0 &&
		a.NodeScaling == nil)
}

// validateAutoscaler mirrors the checks of the Norca server, which refuses
// to start with an invalid autoscaler block. A duration the plan sets
// replaces the default of Norca, also when it is 0.
func (p *DeploymentPlan) validateAutoscaler() error {
	a := p.Autoscaler
	if a.Empty() {
		return nil
	}
	switch a.DefaultEngine {
	case "", "builtin", "external":
	default:
		return fmt.Errorf("autoscaler.default_engine %q must be builtin or external", a.DefaultEngine)
	}
	type rule struct {
		key, value string
		positive   bool // greater than 0, else not negative
	}
	durations := map[string]time.Duration{}
	for _, r := range []rule{
		{"min_eval_interval", a.MinEvalInterval, true},
		{"min_cooldown", a.MinCooldown, false},
		{"default_evaluation_interval", a.DefaultEvaluationInterval, true},
		{"default_cooldown", a.DefaultCooldown, false},
		{"settle_timeout", a.SettleTimeout, true},
		{"hold_warn", a.HoldWarn, true},
		{"metrics_window", a.MetricsWindow, false},
		{"client_metrics_interval", a.ClientMetricsInterval, false},
		{"reported_ttl_max", a.ReportedTTLMax, true},
	} {
		if r.value == "" {
			continue
		}
		d, err := time.ParseDuration(r.value)
		if err != nil {
			return fmt.Errorf("autoscaler.%s: %q is not a Go duration (\"30s\", \"5m\")", r.key, r.value)
		}
		if r.positive && d <= 0 {
			return fmt.Errorf("autoscaler.%s must be greater than 0, not %s", r.key, r.value)
		}
		if d < 0 {
			return fmt.Errorf("autoscaler.%s must not be negative, not %s", r.key, r.value)
		}
		durations[r.key] = d
	}
	interval, ok := durations["client_metrics_interval"]
	if !ok {
		interval = defaultAutoscalerClientMetricsInterval
	}
	if interval < minAutoscalerClientMetricsInterval {
		return fmt.Errorf("autoscaler.client_metrics_interval must be at least %s, not %s", minAutoscalerClientMetricsInterval, a.ClientMetricsInterval)
	}
	window, ok := durations["metrics_window"]
	if !ok {
		window = defaultAutoscalerMetricsWindow
	}
	if window < interval {
		return fmt.Errorf("autoscaler.metrics_window (%s) must not be shorter than client_metrics_interval (%s)", window, interval)
	}
	if a.EvalWorkers < 0 || a.RateLimit < 0 || a.RateLimitBurst < 0 {
		return fmt.Errorf("autoscaler: eval_workers, rate_limit and rate_limit_burst must be greater than 0")
	}
	if err := a.NodeScaling.validate(); err != nil {
		return err
	}
	return a.validatePlugins()
}

func (ns *AutoscalerNodeScaling) validate() error {
	if ns == nil {
		return nil
	}
	if ns.Expander != "" && !slices.Contains(autoscalerExpanders, ns.Expander) {
		return fmt.Errorf("autoscaler.node_scaling.expander %q must be spread, fill, priority or weighted", ns.Expander)
	}
	if ns.Interval != "" {
		if d, err := time.ParseDuration(ns.Interval); err != nil || d < 0 {
			return fmt.Errorf("autoscaler.node_scaling.interval %q must be a Go duration that is not negative", ns.Interval)
		}
	}
	seen := map[string]bool{}
	for i, pool := range ns.Pools {
		if pool.Name == "" {
			return fmt.Errorf("autoscaler.node_scaling.pools[%d]: name is required", i)
		}
		if seen[pool.Name] {
			return fmt.Errorf("autoscaler.node_scaling.pools: %q is given twice", pool.Name)
		}
		seen[pool.Name] = true
		what := "autoscaler.node_scaling.pools[" + pool.Name + "]"
		if pool.Expander != "" && !slices.Contains(autoscalerExpanders, pool.Expander) {
			return fmt.Errorf("%s: expander %q must be spread, fill, priority or weighted", what, pool.Expander)
		}
		if pool.MaxNodes < 0 || pool.MaxStep < 0 {
			return fmt.Errorf("%s: max_nodes and max_step must not be negative", what)
		}
		switch pool.MaxNodesCounts {
		case "", "ready", "spec":
		default:
			return fmt.Errorf("%s: max_nodes_counts %q must be ready or spec", what, pool.MaxNodesCounts)
		}
	}
	return nil
}

// validatePlugins checks the apm and strategy blocks as Norca does.
func (a *AutoscalerConfig) validatePlugins() error {
	seen := map[string]bool{}
	for i, apm := range a.APMs {
		if apm.Name == "" {
			return fmt.Errorf("autoscaler.apms[%d]: name is required", i)
		}
		if seen[apm.Name] {
			return fmt.Errorf("autoscaler.apms: %q is given twice", apm.Name)
		}
		seen[apm.Name] = true
		if err := apm.validateNamespaces(); err != nil {
			return fmt.Errorf("autoscaler.apms[%s]: %w", apm.Name, err)
		}
		// norca is the built-in source of the cluster values: its block can
		// only say who may use it.
		if apm.Name == "norca" {
			if apm.Namespaces == nil || apm.driver() != "norca" || len(apm.Args) > 0 || len(apm.Config) > 0 {
				return fmt.Errorf("autoscaler.apms: norca is the name of a built-in source; give the apm another name, or set only namespaces in it")
			}
			continue
		}
		if !slices.Contains(builtinAutoscalerAPMs, apm.driver()) && a.PluginDir == "" {
			return fmt.Errorf("autoscaler.apms[%s]: driver %q is not a built-in plugin and plugin_dir is not set", apm.Name, apm.driver())
		}
	}
	seen = map[string]bool{}
	for i, s := range a.Strategies {
		if s.Name == "" {
			return fmt.Errorf("autoscaler.strategies[%d]: name is required", i)
		}
		if seen[s.Name] {
			return fmt.Errorf("autoscaler.strategies: %q is given twice", s.Name)
		}
		seen[s.Name] = true
		what := "autoscaler.strategies[" + s.Name + "]"
		builtin := slices.Contains(builtinAutoscalerStrategies, s.driver())
		switch {
		case s.Namespaces != nil:
			return fmt.Errorf("%s: namespaces is a setting of the apms", what)
		case s.Name == "backlog":
			return fmt.Errorf("%s: backlog is the name of a built-in strategy; give the strategy another name", what)
		case slices.Contains(builtinAutoscalerStrategies, s.Name) && s.Driver != "" && s.Driver != s.Name:
			return fmt.Errorf("%s: %s is the name of a built-in strategy, whose block must use the driver %q", what, s.Name, s.Name)
		case !builtin && a.PluginDir == "":
			return fmt.Errorf("%s: driver %q is not a built-in plugin and plugin_dir is not set", what, s.driver())
		case builtin && len(s.Config) > 0:
			return fmt.Errorf("%s: the built-in strategy %q takes no config; set its options in the strategy block of the check", what, s.driver())
		}
	}
	return nil
}

// validateNamespaces checks the namespaces of an apm block.
func (pl *AutoscalerPlugin) validateNamespaces() error {
	switch {
	case pl.Namespaces == nil:
		return nil
	case len(pl.Namespaces) == 0:
		return errors.New("namespaces must not be empty; leave it out to open the source to every namespace")
	case slices.Contains(pl.Namespaces, ""):
		return errors.New("namespaces has an empty name")
	case pl.driver() == "nomad-apm":
		return errors.New("namespaces can't be set for the driver nomad-apm, the usage of task groups is open to every namespace")
	}
	return nil
}

// driver returns the driver of a plugin block: its name when it names none.
func (pl *AutoscalerPlugin) driver() string {
	if pl.Driver == "" {
		return pl.Name
	}
	return pl.Driver
}
