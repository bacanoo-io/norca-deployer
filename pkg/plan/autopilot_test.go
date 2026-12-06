// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// autopilotMasters are three voters, a standby and an observer.
const autopilotMasters = `
inventory:
  masters:
    - host: 10.0.0.1
    - host: 10.0.0.2
    - host: 10.0.0.3
    - host: 10.0.0.4
      server_settings: {role: standby}
    - host: 10.0.0.5
      server_settings: {role: observer}
`

// loadPlanText writes a plan into a directory of its own with the files
// given and loads it.
func loadPlanText(t *testing.T, name, text string, files map[string]string) (*DeploymentPlan, error) {
	t.Helper()
	dir := t.TempDir()
	for f, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadFromFile(path)
}

func TestAutopilotLoadsFromYAMLAndHCL(t *testing.T) {
	yamlPlan, err := loadPlanText(t, "plan.yaml", `
autopilot:
  target_voters: 3
  standby_failover_after: 2m
  standby_cooldown: 10m
`+autopilotMasters, nil)
	if err != nil {
		t.Fatal(err)
	}
	hclPlan, err := loadPlanText(t, "plan.hcl", `
autopilot {
  target_voters          = 3
  standby_failover_after = "2m"
  standby_cooldown       = "10m"
}

inventory {
  masters { host = "10.0.0.1" }
  masters { host = "10.0.0.2" }
  masters { host = "10.0.0.3" }
  masters {
    host = "10.0.0.4"
    server_settings { role = "standby" }
  }
  masters {
    host = "10.0.0.5"
    server_settings { role = "observer" }
  }
}
`, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]*DeploymentPlan{"yaml": yamlPlan, "hcl": hclPlan} {
		if err := p.Validate(); err != nil {
			t.Fatalf("%s: validate: %v", name, err)
		}
		ap := p.Autopilot
		if ap == nil || ap.TargetVoters != 3 || ap.FailoverAfter() != 2*time.Minute || ap.Cooldown() != 10*time.Minute {
			t.Fatalf("%s: autopilot %+v", name, ap)
		}
		for _, w := range p.Warnings() {
			if strings.Contains(w, "autopilot") {
				t.Errorf("%s: warning for a complete autopilot section: %s", name, w)
			}
		}
	}
}

func TestAutopilotValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		autopilot string
		files     map[string]string
		err       string
	}{
		"target not a cluster size": {
			autopilot: "autopilot: {target_voters: 2}\n",
			err:       "autopilot.target_voters must be 1, 3, 5 or 7, not 2",
		},
		"target above the servers that can vote": {
			autopilot: "autopilot: {target_voters: 5}\n",
			err:       "autopilot.target_voters (5) is more than the 4 masters with the role voter or standby",
		},
		"duration that does not parse": {
			autopilot: "autopilot: {target_voters: 3, standby_failover_after: soon}\n",
			err:       `autopilot.standby_failover_after "soon"`,
		},
		"duration that is not positive": {
			autopilot: "autopilot: {target_voters: 3, standby_cooldown: 0s}\n",
			err:       "autopilot.standby_cooldown must be positive",
		},
		"empty section": {
			autopilot: "autopilot: {}\n",
			err:       "autopilot: set target_voters, standby_failover_after or standby_cooldown",
		},
		"the workbook owns the autopilot configuration": {
			autopilot: "autopilot: {target_voters: 3}\nworkbook: {path: wb}\n",
			files: map[string]string{
				"wb/workbook.hcl":                          "",
				"wb/global/operator/default.autopilot.hcl": "autopilot_config {\n  target_voters = 3\n}\n",
			},
			err: "wb/global/operator/default.autopilot.hcl",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := loadPlanText(t, "plan.yaml", tc.autopilot+autopilotMasters, tc.files)
			if err == nil {
				err = p.Validate()
			}
			if err == nil || !strings.Contains(filepath.ToSlash(err.Error()), tc.err) {
				t.Fatalf("got %v, want an error containing %q", err, tc.err)
			}
		})
	}

	// A workbook without an autopilot file goes with the section.
	p, err := loadPlanText(t, "plan.yaml", "autopilot: {target_voters: 3}\nworkbook: {path: wb}\n"+autopilotMasters,
		map[string]string{"wb/workbook.hcl": "", "wb/global/operator/default.scheduler.hcl": "scheduler_config {}\n"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestAutopilotWarnings(t *testing.T) {
	for name, tc := range map[string]struct {
		plan string
		want string // "" for no autopilot warning
	}{
		"standby without a target": {
			plan: autopilotMasters,
			want: "10.0.0.4 has the role standby, but the plan sets no autopilot.target_voters",
		},
		"target below the voters": {
			plan: "autopilot: {target_voters: 1}\n" + autopilotMasters,
			want: "autopilot.target_voters (1) is below the 3 masters with the role voter",
		},
		"no standby, no section": {
			plan: "inventory:\n  masters:\n    - host: 10.0.0.1\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := loadPlanText(t, "plan.yaml", tc.plan, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Validate(); err != nil {
				t.Fatalf("validate: %v", err)
			}
			var got []string
			for _, w := range p.Warnings() {
				if strings.Contains(w, "autopilot") {
					got = append(got, w)
				}
			}
			switch {
			case tc.want == "" && len(got) > 0:
				t.Fatalf("unexpected warnings: %q", got)
			case tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want)):
				t.Fatalf("warnings %q, want one containing %q", got, tc.want)
			}
		})
	}
}
