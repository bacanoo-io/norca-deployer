// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

// AutopilotConfig is the standby part of the autopilot configuration of the
// region (norca operator autopilot): how many servers vote, and when a
// server with the role standby takes the vote of a failed voter. The roles
// are those of server_settings.role. The servers get it in their norca.hcl,
// which a new cluster bootstraps with, and the apply writes it into the
// configuration of the running cluster, which is what counts once the
// cluster is up. A key left out is not touched there.
type AutopilotConfig struct {
	// TargetVoters is the number of voters autopilot keeps by promoting a
	// standby (1, 3, 5 or 7); usually the number of voter-role masters.
	// Without it a standby is never promoted.
	TargetVoters int `yaml:"target_voters,omitempty" json:"target_voters,omitempty"`
	// StandbyFailoverAfter is how long a voter is unhealthy before a
	// standby takes its vote (a duration; Norca's default is 1m).
	StandbyFailoverAfter string `yaml:"standby_failover_after,omitempty" json:"standby_failover_after,omitempty"`
	// StandbyCooldown is the least time between two changes of a
	// standby's vote (a duration; Norca's default is 5m).
	StandbyCooldown string `yaml:"standby_cooldown,omitempty" json:"standby_cooldown,omitempty"`
}

// FailoverAfter returns standby_failover_after, 0 when it is not set.
func (a *AutopilotConfig) FailoverAfter() time.Duration {
	return parsedDuration(a.StandbyFailoverAfter)
}

// Cooldown returns standby_cooldown, 0 when it is not set.
func (a *AutopilotConfig) Cooldown() time.Duration { return parsedDuration(a.StandbyCooldown) }

func parsedDuration(s string) time.Duration {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0
	}
	return d
}

// autopilotFileSuffix ends the name of the autopilot configuration file of
// a workbook (operator/<name>.autopilot.hcl).
const autopilotFileSuffix = ".autopilot.hcl"

// validateAutopilot checks the autopilot section against the roles of the
// masters, and that the workbook of the plan does not own the
// configuration too: a release of the workbook keeps the fields its file
// sets, and the two would write them back and forth at every apply.
func (p *DeploymentPlan) validateAutopilot() error {
	a := p.Autopilot
	if a == nil {
		return nil
	}
	if a.TargetVoters == 0 && a.StandbyFailoverAfter == "" && a.StandbyCooldown == "" {
		return fmt.Errorf("autopilot: set target_voters, standby_failover_after or standby_cooldown")
	}
	switch a.TargetVoters {
	case 0, 1, 3, 5, 7:
	default:
		return fmt.Errorf("autopilot.target_voters must be 1, 3, 5 or 7, not %d", a.TargetVoters)
	}
	if canVote := p.voterMasters() + p.mastersWithRole(ServerRoleStandby); a.TargetVoters > canVote {
		return fmt.Errorf("autopilot.target_voters (%d) is more than the %d masters with the role voter or standby",
			a.TargetVoters, canVote)
	}
	for _, d := range []struct{ key, value string }{
		{"standby_failover_after", a.StandbyFailoverAfter},
		{"standby_cooldown", a.StandbyCooldown},
	} {
		if d.value == "" {
			continue
		}
		v, err := time.ParseDuration(d.value)
		if err != nil {
			return fmt.Errorf("autopilot.%s %q: %w", d.key, d.value, err)
		}
		if v <= 0 {
			return fmt.Errorf("autopilot.%s must be positive, not %q", d.key, d.value)
		}
	}
	if file := p.workbookAutopilotFile(); file != "" {
		return fmt.Errorf("autopilot: the workbook of the plan has the autopilot configuration (%s), "+
			"and a release of it owns the fields that file sets; keep the settings in one place: "+
			"remove the autopilot section or the file", file)
	}
	return nil
}

// workbookAutopilotFile returns the first autopilot configuration file of
// the workbook of the plan, relative to the directory of the plan; "" when
// there is none or no workbook. A workbook that cannot be read is left to
// its stage, which reports it.
func (p *DeploymentPlan) workbookAutopilotFile() string {
	if p.Tree == nil || p.Tree.Path == "" {
		return ""
	}
	root := p.ResolveLocalPath(p.Tree.Path)
	var found string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return fs.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), autopilotFileSuffix) {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	if found == "" {
		return ""
	}
	if rel, err := filepath.Rel(p.BaseDir(), found); err == nil {
		return rel
	}
	return found
}

// autopilotWarnings are the settings that load but do not do what they
// seem to: a standby that is never promoted, a target the voters exceed.
func (p *DeploymentPlan) autopilotWarnings() []string {
	var res []string
	target := 0
	if p.Autopilot != nil {
		target = p.Autopilot.TargetVoters
	}
	if target == 0 {
		for _, m := range p.Inventory.Masters {
			if m.ServerSettings != nil && m.ServerSettings.Role == ServerRoleStandby {
				res = append(res, fmt.Sprintf("master %s has the role standby, but the plan sets no autopilot.target_voters: "+
					"a standby is promoted only when the target is set (by the plan, a workbook or GitOps release, "+
					"or norca operator autopilot set-config -target-voters)", m.Host))
				break
			}
		}
		return res
	}
	if voters := p.voterMasters(); target < voters {
		res = append(res, fmt.Sprintf("autopilot.target_voters (%d) is below the %d masters with the role voter: "+
			"no standby is promoted while they are healthy", target, voters))
	}
	return res
}

// mastersWithRole counts the masters with a role other than voter.
func (p *DeploymentPlan) mastersWithRole(role string) int {
	n := 0
	for _, m := range p.Inventory.Masters {
		if m.ServerSettings != nil && m.ServerSettings.Role == role {
			n++
		}
	}
	return n
}
