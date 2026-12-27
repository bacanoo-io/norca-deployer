// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/hcl"
)

const driverOptionsPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
  pki:
    spiffe: {enabled: true, trust_domain: prod.example}
client_defaults:
  drivers: [docker, exec, exec2, java, qemu]
  driver_options:
    docker:
      allow_privileged: true
      allow_devices: [/dev/ttyUSB0, /dev/snd]
      allow_seccomp_profiles: [/etc/norca/seccomp/web.json]
      allow_credential_specs: ["file://web.json", "registry://web"]
      allow_caps: [chown, net_raw]
      allow_runtimes: []
      allow_log_drivers: [local]
      verify_image_access: true
      auth: {config_file: keys/docker.json, helper: ecr-login}
      volumes: {enabled: true}
    exec:
      allow_caps: []
      allow_host_pid_mode: true
      allow_host_ipc_mode: false
    java: {allow_caps: [all]}
    qemu:
      image_paths: [/srv/images]
      args_allowlist: [-smp, -m]
    exec2: {allow_root: true}
node_scaling: {enabled: true}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - {host: 10.0.0.2, hostname: all}
    - host: 10.0.0.3
      hostname: refuses
      client_settings:
        driver_options:
          docker: {allow_privileged: false}
          exec: {}
          exec2: {allow_root: false}
    - host: 10.0.0.4
      hostname: docker-only
      client_settings: {drivers: [docker]}
    - host: 10.0.0.5
      hostname: win
      platform: windows
      client_settings: {drivers: [docker]}
`

// readPlugins returns the plugin blocks of a configuration by their driver
// (as the agent reads them: a map for the plugin itself), and the options of
// the client.
func readPlugins(t *testing.T, cfg string) (map[string]map[string]any, map[string]string) {
	t.Helper()
	var got struct {
		Plugins []*struct {
			Name   string         `hcl:",key"`
			Config map[string]any `hcl:"config"`
		} `hcl:"plugin"`
		Client struct {
			Options map[string]string `hcl:"options"`
		} `hcl:"client"`
	}
	if err := hcl.Decode(&got, cfg); err != nil {
		t.Fatalf("no HCL: %v\n%s", err, cfg)
	}
	plugins := map[string]map[string]any{}
	for _, p := range got.Plugins {
		if plugins[p.Name] != nil {
			t.Errorf("two plugin blocks of %s:\n%s", p.Name, cfg)
		}
		plugins[p.Name] = p.Config
	}
	return plugins, got.Client.Options
}

// The options become the plugin blocks of the drivers, on a client of the
// inventory and on a scaled node; the root of exec2 is an option of the
// client, in the one options map there is.
func TestGenerateDriverOptions(t *testing.T) {
	plan := loadPlan(t, driverOptionsPlan)
	docker := map[string]any{
		"allow_privileged": true, "allow_devices": []any{"/dev/ttyUSB0", "/dev/snd"},
		"allow_caps": []any{"chown", "net_raw"}, "allow_runtimes": []any{},
		"allow_seccomp_profiles": []any{"/etc/norca/seccomp/web.json"},
		"allow_log_drivers":      []any{"local"}, "verify_image_access": true,
		"auth":    []map[string]any{{"config": "/etc/norca.d/tls/docker-auth.json", "helper": "ecr-login"}},
		"volumes": []map[string]any{{"enabled": true}},
	}
	all := map[string]map[string]any{
		"docker": docker,
		"exec":   {"allow_caps": []any{}, "allow_host_pid_mode": true, "allow_host_ipc_mode": false},
		"java":   {"allow_caps": []any{"all"}},
		"qemu":   {"image_paths": []any{"/srv/images"}, "args_allowlist": []any{"-smp", "-m"}},
	}
	const root = "exec,java,qemu"
	// The machine of a scaled node has no file of the plan.
	scaled := maps.Clone(all)
	scaled["docker"] = maps.Clone(docker)
	scaled["docker"]["auth"] = []map[string]any{{"helper": "ecr-login"}}
	for name, tc := range map[string]struct {
		cfg     string
		plugins map[string]map[string]any
		checked string // user.checked_drivers, "" for the default of Norca
	}{
		"all":         {generateFor(plan, &plan.Inventory.Clients[0], false), all, root},
		"scaled node": {renderTemplate(t, GenerateNodeTemplate(plan), nodeData("")), scaled, root},
		// What the node refuses, or leaves out of a block of its own, is not
		// taken from the defaults.
		"refuses": {generateFor(plan, &plan.Inventory.Clients[1], false), map[string]map[string]any{
			"docker": {"allow_privileged": false}, "java": all["java"], "qemu": all["qemu"],
		}, ""},
		// Nothing for the drivers that the node does not run.
		"docker only": {generateFor(plan, &plan.Inventory.Clients[2], false), map[string]map[string]any{"docker": all["docker"]}, ""},
		// The agent on Windows does not start with the paths of Linux, and
		// only Windows knows credential specs.
		"windows": {generateFor(plan, &plan.Inventory.Clients[3], false), map[string]map[string]any{"docker": {
			"allow_privileged": true, "allow_caps": []any{"chown", "net_raw"}, "allow_runtimes": []any{},
			"allow_credential_specs": []any{"file://web.json", "registry://web"},
			"allow_log_drivers":      []any{"local"}, "verify_image_access": true,
			"auth":    []map[string]any{{"config": `C:\ProgramData\norca\config\tls\docker-auth.json`, "helper": "ecr-login"}},
			"volumes": []map[string]any{{"enabled": true}},
		}}, ""},
	} {
		plugins, options := readPlugins(t, tc.cfg)
		if !reflect.DeepEqual(plugins, tc.plugins) {
			t.Errorf("%s: plugins\n%#v\nwant\n%#v\nin\n%s", name, plugins, tc.plugins, tc.cfg)
		}
		if got := options["user.checked_drivers"]; got != tc.checked {
			t.Errorf("%s: user.checked_drivers = %q, want %q", name, got, tc.checked)
		}
		if options["driver.allowlist"] == "" || strings.Count(tc.cfg, "options = {") != 1 {
			t.Errorf("%s: options = %v\n%s", name, options, tc.cfg)
		}
	}
	// A server that runs no client gets none of it.
	if server := generateFor(plan, &plan.Inventory.Masters[0], true); strings.Contains(server, "plugin") {
		t.Errorf("the server has a plugin block:\n%s", server)
	}
}

// The blocks are lined up as hclfmt lines them up, after the raw_exec block.
func TestGenerateDriverOptionsForm(t *testing.T) {
	plan := loadPlan(t, driverOptionsPlan)
	cs := *plan.Inventory.Clients[0].ClientSettings
	cs.EnableRawExec = true
	plan.Inventory.Clients[0].ClientSettings = &cs
	want := `}

plugin "raw_exec" {
  config {
    enabled = true
  }
}

plugin "docker" {
  config {
    allow_privileged       = true
    allow_devices          = ["/dev/ttyUSB0", "/dev/snd"]
    allow_seccomp_profiles = ["/etc/norca/seccomp/web.json"]
    allow_caps             = ["chown", "net_raw"]
    allow_runtimes         = []
    allow_log_drivers      = ["local"]
    verify_image_access    = true

    auth {
      config = "/etc/norca.d/tls/docker-auth.json"
      helper = "ecr-login"
    }

    volumes {
      enabled = true
    }
  }
}

plugin "exec" {
  config {
    allow_caps          = []
    allow_host_pid_mode = true
    allow_host_ipc_mode = false
  }
}
`
	if cfg := generateFor(plan, &plan.Inventory.Clients[0], false); !strings.Contains(cfg, want) {
		t.Errorf("the configuration lacks\n%s\nin\n%s", want, cfg)
	}
}

// Blocks without a key write nothing: the defaults of Norca apply.
func TestGenerateDriverOptionsUnset(t *testing.T) {
	plan := loadPlan(t, `
inventory:
  masters:
    - {host: 10.0.0.1}
  clients:
    - host: 10.0.0.2
      client_settings:
        drivers: [docker, exec, exec2, java, qemu]
        driver_options: {docker: {auth: {}, volumes: {}}, exec: {}, java: {}, qemu: {}, exec2: {}}
`)
	cfg := generateFor(plan, &plan.Inventory.Clients[0], false)
	if strings.Contains(cfg, "plugin") || strings.Contains(cfg, "checked_drivers") {
		t.Errorf("empty blocks wrote options:\n%s", cfg)
	}
}
