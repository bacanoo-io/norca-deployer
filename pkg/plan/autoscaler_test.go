// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

func TestValidateAutoscaler(t *testing.T) {
	yes := true
	for name, a := range map[string]*AutoscalerConfig{
		"none":  nil,
		"empty": {},
		"lab": {Enabled: &yes, SettleTimeout: "90s", HoldWarn: "20s",
			NodeScaling: &AutoscalerNodeScaling{Expander: "spread", Interval: "10s"}},
		"zero cooldowns": {MinCooldown: "0s", DefaultCooldown: "0s"},
		"window":         {ClientMetricsInterval: "1s", MetricsWindow: "1s"},
		"limits":         {EvalWorkers: 4, RateLimit: 2.5, RateLimitBurst: 10, DefaultEngine: "external"},
		"pools": {NodeScaling: &AutoscalerNodeScaling{Pools: []AutoscalerNodePool{
			{Name: "workers", Expander: "weighted", MaxNodes: 20, MaxStep: 5, MaxNodesCounts: "spec", Balance: &yes},
			{Name: "gpu", ReserveDatacenterLoss: true},
		}}},
		"prometheus": {APMs: []AutoscalerPlugin{{Name: "prom", Driver: "prometheus", Config: map[string]string{"address": "http://p:9090"}}}},
		"builtin names": {
			APMs:       []AutoscalerPlugin{{Name: "prometheus"}},
			Strategies: []AutoscalerPlugin{{Name: "target-value"}, {Name: "fast", Driver: "threshold"}},
		},
		"external plugins": {PluginDir: "/opt/norca/plugins",
			APMs:       []AutoscalerPlugin{{Name: "my-apm", Config: map[string]string{"x": "1"}}},
			Strategies: []AutoscalerPlugin{{Name: "my-strategy", Args: []string{"-v"}}}},
		"namespaces": {APMs: []AutoscalerPlugin{
			{Name: "prom", Driver: "prometheus", Namespaces: []string{"ops", "team-*"}},
			{Name: "norca", Namespaces: []string{"ops"}},
		}},
	} {
		p := validPlan()
		p.Autoscaler = a
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for want, a := range map[string]*AutoscalerConfig{
		`autoscaler.default_engine "nomad" must be builtin or external`:          {DefaultEngine: "nomad"},
		`autoscaler.settle_timeout: "90" is not a Go duration`:                   {SettleTimeout: "90"},
		"autoscaler.min_eval_interval must be greater than 0, not 0s":            {MinEvalInterval: "0s"},
		"autoscaler.hold_warn must be greater than 0, not -1m":                   {HoldWarn: "-1m"},
		"autoscaler.min_cooldown must not be negative, not -1s":                  {MinCooldown: "-1s"},
		"autoscaler.client_metrics_interval must be at least 1s, not 500ms":      {ClientMetricsInterval: "500ms"},
		"autoscaler.metrics_window (5s) must not be shorter than client_metrics": {MetricsWindow: "5s"},
		"autoscaler.metrics_window (1m0s) must not be shorter than":              {MetricsWindow: "1m", ClientMetricsInterval: "2m"},
		"eval_workers, rate_limit and rate_limit_burst must be greater than 0":   {RateLimit: -1},
		`autoscaler.node_scaling.expander "random" must be spread`:               {NodeScaling: &AutoscalerNodeScaling{Expander: "random"}},
		`autoscaler.node_scaling.interval "-1s" must be a Go duration`:           {NodeScaling: &AutoscalerNodeScaling{Interval: "-1s"}},
		"autoscaler.node_scaling.pools[0]: name is required":                     {NodeScaling: &AutoscalerNodeScaling{Pools: []AutoscalerNodePool{{}}}},
		`autoscaler.node_scaling.pools: "a" is given twice`: {NodeScaling: &AutoscalerNodeScaling{
			Pools: []AutoscalerNodePool{{Name: "a"}, {Name: "a"}}}},
		"pools[a]: max_nodes and max_step must not be negative": {NodeScaling: &AutoscalerNodeScaling{
			Pools: []AutoscalerNodePool{{Name: "a", MaxStep: -1}}}},
		`pools[a]: max_nodes_counts "all" must be ready or spec`: {NodeScaling: &AutoscalerNodeScaling{
			Pools: []AutoscalerNodePool{{Name: "a", MaxNodesCounts: "all"}}}},
		`pools[a]: expander "x" must be`: {NodeScaling: &AutoscalerNodeScaling{
			Pools: []AutoscalerNodePool{{Name: "a", Expander: "x"}}}},
		"autoscaler.apms[0]: name is required":                     {APMs: []AutoscalerPlugin{{Driver: "prometheus"}}},
		`autoscaler.apms: "p" is given twice`:                      {APMs: []AutoscalerPlugin{{Name: "p", Driver: "prometheus"}, {Name: "p", Driver: "prometheus"}}},
		"autoscaler.apms: norca is the name of a built-in source":  {APMs: []AutoscalerPlugin{{Name: "norca", Driver: "prometheus"}}},
		"autoscaler.apms: norca is the name of a built-in source;": {APMs: []AutoscalerPlugin{{Name: "norca"}}},
		"or set only namespaces in it": {APMs: []AutoscalerPlugin{{Name: "norca", Namespaces: []string{"ops"},
			Config: map[string]string{"a": "b"}}}},
		"apms[p]: namespaces must not be empty":                      {APMs: []AutoscalerPlugin{{Name: "p", Driver: "prometheus", Namespaces: []string{}}}},
		"apms[p]: namespaces has an empty name":                      {APMs: []AutoscalerPlugin{{Name: "p", Driver: "prometheus", Namespaces: []string{"ops", ""}}}},
		"apms[u]: namespaces can't be set for the driver":            {APMs: []AutoscalerPlugin{{Name: "u", Driver: "nomad-apm", Namespaces: []string{"ops"}}}},
		"strategies[s]: namespaces is a setting of the apms":         {Strategies: []AutoscalerPlugin{{Name: "s", Driver: "threshold", Namespaces: []string{"ops"}}}},
		`apms[my-apm]: driver "my-apm" is not a built-in plugin`:     {APMs: []AutoscalerPlugin{{Name: "my-apm"}}},
		"strategies[backlog]: backlog is the name of a built-in":     {Strategies: []AutoscalerPlugin{{Name: "backlog"}}},
		`strategies[threshold]: threshold is the name of a built-in`: {PluginDir: "/p", Strategies: []AutoscalerPlugin{{Name: "threshold", Driver: "mine"}}},
		`strategies[mine]: driver "mine" is not a built-in plugin`:   {Strategies: []AutoscalerPlugin{{Name: "mine"}}},
		`the built-in strategy "target-value" takes no config`:       {Strategies: []AutoscalerPlugin{{Name: "tv", Driver: "target-value", Config: map[string]string{"a": "b"}}}},
		`autoscaler.strategies: "s" is given twice`:                  {Strategies: []AutoscalerPlugin{{Name: "s", Driver: "threshold"}, {Name: "s", Driver: "threshold"}}},
		"autoscaler.strategies[0]: name is required":                 {Strategies: []AutoscalerPlugin{{Driver: "threshold"}}},
	} {
		p := validPlan()
		p.Autoscaler = a
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want an error with %q", a, err, want)
		}
	}
}
