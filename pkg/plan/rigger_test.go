// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

func TestValidateRigger(t *testing.T) {
	tests := []struct {
		name   string
		rigger *RiggerConfig
		want   string
	}{
		{name: "a directory", rigger: &RiggerConfig{StackDir: "stacks/platform", Vars: map[string]string{"count": "3"}}},
		{name: "a stack in the plan", rigger: &RiggerConfig{Stack: "rigger {}"}},
		{name: "a stack of one attribute", rigger: &RiggerConfig{Stack: `x = 1`}},
		{name: "no stack", rigger: &RiggerConfig{}, want: "stack or stack_dir is required"},
		{name: "bindings without a stack of the plan", rigger: &RiggerConfig{GitOps: &GitOpsConfig{}}},
		{name: "bindings beside a stack of the plan", rigger: &RiggerConfig{StackDir: "a", GitOps: &GitOpsConfig{}}},
		{name: "bindings and a setting of a stack", rigger: &RiggerConfig{GitOps: &GitOpsConfig{}, Vars: map[string]string{"count": "3"}}, want: "stack or stack_dir is required"},
		{name: "bindings and registries of a stack", rigger: &RiggerConfig{GitOps: &GitOpsConfig{}, SyncRegistries: []string{"global"}}, want: "stack or stack_dir is required"},
		{name: "both forms", rigger: &RiggerConfig{StackDir: "a", Stack: "rigger {}"}, want: "stack and stack_dir exclude each other"},
		{name: "values with stack", rigger: &RiggerConfig{Stack: "rigger {}", Values: []string{"v.hcl"}}, want: "rigger: values and vars need stack_dir"},
		// A stack declares its variables in variables.hcl, which a stack
		// written in the plan has not: Rigger refuses every value of it
		// (Undeclared variable).
		{name: "vars with stack", rigger: &RiggerConfig{Stack: "rigger {}", Vars: map[string]string{"count": "3"}}, want: "rigger: values and vars need stack_dir"},
		{name: "values with stack_dir", rigger: &RiggerConfig{StackDir: "a", Values: []string{"v.hcl"}}},
		{name: "a directory as stack", rigger: &RiggerConfig{Stack: "stacks/platform"}, want: `"stacks/platform" looks like a directory: a directory is stack_dir`},
		{name: "the plan directory as stack", rigger: &RiggerConfig{Stack: " ./stack "}, want: "a directory is stack_dir"},
		{name: "name of a variable", rigger: &RiggerConfig{StackDir: "a", Vars: map[string]string{"Count": "3"}}, want: `"Count" is not the name of a variable`},
		{name: "registries the servers sync", rigger: &RiggerConfig{StackDir: "a", SyncRegistries: []string{"global", "team-modules"}}},
		{name: "a registry without a name", rigger: &RiggerConfig{StackDir: "a", SyncRegistries: []string{""}}, want: `sync_registries: "" is not the name of a registry`},
		{name: "a registry that reads as a flag", rigger: &RiggerConfig{StackDir: "a", SyncRegistries: []string{"-region"}}, want: `sync_registries: "-region" is not the name of a registry`},
		{name: "a registry named twice", rigger: &RiggerConfig{StackDir: "a", SyncRegistries: []string{"global", "global"}}, want: `sync_registries: "global" is named twice`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&DeploymentPlan{Rigger: tt.rigger}).validateRigger()
			if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("validateRigger(%+v) = %v, want %q", tt.rigger, err, tt.want)
			}
		})
	}
}

// The keys that chose where a stack was evaluated are refused by name, in
// every format: every stack is evaluated by the servers.
func TestRiggerConfig_RemovedKeys(t *testing.T) {
	const tail = "inventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1}\n"

	for key, value := range map[string]string{"run_on": "local", "mode": "standalone", "binary": "/usr/local/bin/rigger"} {
		want := "rigger." + key + " is no longer supported: every stack is evaluated by the servers; remove it"

		for format, src := range map[Format]string{
			FormatYAML: "metadata: {name: dev}\nrigger:\n  stack_dir: stacks/platform\n  " + key + ": " + value + "\n" + tail,
			FormatJSON: `{"metadata": {"name": "dev"}, "rigger": {"stack_dir": "stacks/platform", "` + key + `": "` + value + `"},` +
				` "inventory": {"masters": [{"host": "10.0.0.1", "hostname": "s1"}]}}`,
			FormatHCL: "metadata {\n  name = \"dev\"\n}\n\nrigger {\n  stack_dir = \"stacks/platform\"\n  " + key + " = \"" + value + "\"\n}\n\n" +
				"inventory {\n  masters {\n    host     = \"10.0.0.1\"\n    hostname = \"s1\"\n  }\n}\n",
		} {
			t.Run(key+"/"+string(format), func(t *testing.T) {
				_, err := Parse([]byte(src), format, t.TempDir())
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("Parse() = %v, want %q", err, want)
				}
			})
		}
	}
}

func TestDecodeHCLRigger(t *testing.T) {
	src := `
rigger {
  stack_dir = "stacks/platform"
  values    = ["stacks/platform/values/prod.vars.hcl"]
  vars = {
    count = "3"
  }
  prune  = true
  sync_registries = ["global", "team-modules"]
}
`

	var p DeploymentPlan
	if err := decodeHCL([]byte(src), "", &p); err != nil {
		t.Fatal(err)
	}

	if p.Rigger == nil || p.Rigger.StackDir != "stacks/platform" || len(p.Rigger.Values) != 1 || p.Rigger.Vars["count"] != "3" || !p.Rigger.Prune {
		t.Fatalf("rigger = %+v", p.Rigger)
	}

	if got := p.Rigger.SyncRegistries; len(got) != 2 || got[0] != "global" || got[1] != "team-modules" {
		t.Fatalf("sync_registries = %q, want global and team-modules", got)
	}
}

// Norca has no pack manager any more: a plan that still has the packs key is
// refused in every format, whatever is under the key, and the message names
// the rigger section and where the GitOps bindings go.
func TestPacksSectionIsRefused(t *testing.T) {
	const (
		yamlHead = "inventory:\n  masters:\n    - host: 10.0.0.1\n"
		hclHead  = "inventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n"
	)

	tests := []struct {
		name   string
		format Format
		src    string
	}{
		{
			name:   "yaml",
			format: FormatYAML,
			src: yamlHead + `packs:
  registry: {name: builtin, type: dir, url: builtin}
  deploy:
    - {name: cache, pack: redis, enabled: true}
`,
		},
		{
			name:   "yaml, bindings under the key",
			format: FormatYAML,
			src: yamlHead + `packs:
  gitops:
    enabled: true
    bindings:
      - name: a
        forgejo:
          url: https://f/o/r.git
`,
		},
		{
			name:   "yaml, the key without a value",
			format: FormatYAML,
			src:    "packs:\n" + yamlHead,
		},
		{
			name:   "json",
			format: FormatJSON,
			src: `{"inventory": {"masters": [{"host": "10.0.0.1"}]},
				"packs": {"registry": {"name": "builtin", "type": "dir", "url": "builtin"},
					"deploy": [{"name": "cache", "pack": "redis", "enabled": true}]}}`,
		},
		{
			name:   "json, null",
			format: FormatJSON,
			src:    `{"inventory": {"masters": [{"host": "10.0.0.1"}]}, "packs": null}`,
		},
		{
			name:   "hcl",
			format: FormatHCL,
			src: hclHead + `packs {
  registry {
    name = "builtin"
    type = "dir"
    url  = "builtin"
  }
  deploy {
    name    = "cache"
    pack    = "redis"
    enabled = true
    values {
      count = 1
    }
  }
}
`,
		},
		{
			name:   "hcl, bindings under the key",
			format: FormatHCL,
			src: hclHead + `packs {
  gitops {
    enabled = true
    binding "a" {
      forgejo {
        url = "https://f/o/r.git"
      }
    }
  }
}
`,
		},
		{
			name:   "hcl, an empty block",
			format: FormatHCL,
			src:    hclHead + "packs {}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.src), tt.format, t.TempDir())
			if err == nil {
				t.Fatal("Parse() accepted a plan with the packs key")
			}

			for _, want := range []string{"packs: the pack manager is gone", "a rigger section", "rigger.gitops", "top-level gitops"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Parse() = %q, want it to contain %q", err, want)
				}
			}
		})
	}
}

// The refusal is of the key: a plan that only has the word in a value loads.
func TestPlanWithoutPacksKeyLoads(t *testing.T) {
	src := "metadata: {name: packs}\ninventory:\n  masters:\n    - host: 10.0.0.1\n"
	if _, err := Parse([]byte(src), FormatYAML, t.TempDir()); err != nil {
		t.Fatalf("Parse() = %v, want the plan loaded", err)
	}
}
