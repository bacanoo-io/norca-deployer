// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// autopilotAttempts bounds the read-decide-write rounds of the autopilot
// configuration whose check-and-set write keeps failing.
const autopilotAttempts = 3

// autopilotDurations are the fields of the autopilot configuration that
// the API takes as duration texts ("10s").
var autopilotDurations = []string{"LastContactThreshold", "ServerStabilizationTime", "StandbyFailoverAfter", "StandbyCooldown"}

const autopilotConfigPath = "/v1/operator/autopilot/configuration"

// applyAutopilot writes the plan's autopilot section into the autopilot
// configuration of the region, the one the running cluster follows (the
// autopilot block of norca.hcl counts only when a cluster bootstraps). It
// reads the configuration, sets the fields the section gives and writes it
// back with a check-and-set, only when one of them differs; the other
// fields keep their values. The configuration is the region's own, so
// every region writes its own.
func (r *Runner) applyAutopilot(first *target, token string) error {
	a := r.plan.Autopilot
	if a == nil {
		return nil
	}
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled && token == "" {
		r.printf("    [WARN] No management token: the autopilot configuration is not applied\n")
		return nil
	}
	const what = "autopilot configuration"
	const path = autopilotConfigPath
	cli := first.cli(r, token)
	for attempt := 1; ; attempt++ {
		status, out, err := cli.api(reads, "GET", path, nil)
		if err != nil || status != 200 {
			return apiError(what, status, out, err)
		}
		var live map[string]any
		if err := json.Unmarshal([]byte(out), &live); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		changed := setAutopilot(live, a)
		if len(changed) == 0 {
			r.printf("    Autopilot configuration unchanged (skipped)\n")
			return nil
		}
		index, ok := live["ModifyIndex"].(float64)
		if !ok || index == 0 {
			return fmt.Errorf("%s: the answer has no ModifyIndex for the check-and-set write: %s", what, strings.TrimSpace(out))
		}
		delete(live, "CreateIndex")
		delete(live, "ModifyIndex")
		for _, k := range autopilotDurations {
			if err := durationText(live, k); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		data, err := json.Marshal(live)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		status, out, err = cli.api(writes, "PUT", path+"?cas="+strconv.FormatUint(uint64(index), 10), data)
		if err != nil || status != 200 {
			return apiError(what, status, out, err)
		}
		if strings.TrimSpace(out) == "true" {
			r.printf("    [OK] Autopilot configuration applied (%s)\n", strings.Join(changed, ", "))
			return nil
		}
		if attempt >= autopilotAttempts {
			return fmt.Errorf("%s: still changed by another writer after %d check-and-set attempts, run apply again", what, autopilotAttempts)
		}
		r.printf("    Autopilot configuration changed since it was read (check-and-set conflict), reading it again\n")
	}
}

// setAutopilot sets the fields of the section in a configuration as the
// API answered it and returns the keys of the plan that changed it.
func setAutopilot(live map[string]any, a *config.AutopilotConfig) []string {
	var changed []string
	if a.TargetVoters > 0 {
		if n, _ := live["TargetVoters"].(float64); int(n) != a.TargetVoters {
			live["TargetVoters"] = a.TargetVoters
			changed = append(changed, "target_voters")
		}
	}
	for _, d := range []struct {
		key, field string
		want       time.Duration
	}{
		{"standby_failover_after", "StandbyFailoverAfter", a.FailoverAfter()},
		{"standby_cooldown", "StandbyCooldown", a.Cooldown()},
	} {
		if d.want == 0 {
			continue
		}
		if got, err := liveDuration(live[d.field]); err != nil || got != d.want {
			live[d.field] = d.want.String()
			changed = append(changed, d.key)
		}
	}
	return changed
}

// liveDuration reads a duration of the API: a text ("1m0s") or a number of
// nanoseconds.
func liveDuration(v any) (time.Duration, error) {
	switch t := v.(type) {
	case nil:
		return 0, nil
	case string:
		if t == "" {
			return 0, nil
		}
		return time.ParseDuration(t)
	case float64:
		return time.Duration(int64(t)), nil
	default:
		return 0, fmt.Errorf("a duration of the type %T", v)
	}
}

// durationText writes a duration field as the text the API takes.
func durationText(live map[string]any, key string) error {
	v, ok := live[key]
	if !ok {
		return nil
	}
	d, err := liveDuration(v)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	live[key] = d.String()
	return nil
}
