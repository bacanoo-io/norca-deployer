// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const driverOptionsYAML = `
inventory:
  masters:
    - host: 10.0.0.1
  clients:
    - host: 10.0.0.2
      client_settings:
        drivers: [docker, exec, exec2, java, qemu]
        driver_options:
          docker:
            allow_privileged: false
            allow_devices: [/dev/ttyUSB0, /dev/snd]
            allow_seccomp_profiles: [/etc/norca/seccomp/web.json]
            allow_credential_specs: ["file://web.json", "registry://web"]
            allow_caps: [chown, NET_RAW]
            allow_runtimes: [runc, kata]
            allow_log_drivers: [json-file, local]
            verify_image_access: true
            auth: {config_file: keys/docker.json.enc, helper: ecr-login}
            volumes: {enabled: true}
          exec:
            allow_caps: []
            allow_host_pid_mode: true
          java:
            allow_caps: [all]
            allow_host_ipc_mode: false
          qemu:
            image_paths: [/srv/images]
            args_allowlist: [-smp]
          exec2: {allow_root: true}
`

const driverOptionsHCL = `
inventory {
  masters {
    host = "10.0.0.1"
  }
  clients {
    host = "10.0.0.2"
    client_settings {
      drivers = ["docker", "exec", "exec2", "java", "qemu"]
      driver_options {
        docker {
          allow_privileged = false
          allow_devices    = ["/dev/ttyUSB0", "/dev/snd"]
          allow_caps       = ["chown", "NET_RAW"]
          allow_runtimes   = ["runc", "kata"]

          allow_seccomp_profiles = ["/etc/norca/seccomp/web.json"]
          allow_credential_specs = ["file://web.json", "registry://web"]
          allow_log_drivers      = ["json-file", "local"]
          verify_image_access    = true
          auth {
            config_file = "keys/docker.json.enc"
            helper      = "ecr-login"
          }
          volumes {
            enabled = true
          }
        }
        exec {
          allow_caps          = []
          allow_host_pid_mode = true
        }
        java {
          allow_caps          = ["all"]
          allow_host_ipc_mode = false
        }
        qemu {
          image_paths    = ["/srv/images"]
          args_allowlist = ["-smp"]
        }
        exec2 {
          allow_root = true
        }
      }
    }
  }
}
`

// Both formats give the same options, and an empty list stays one: for
// allow_caps it means "none", and an absent list the default of Norca.
func TestDriverOptionsFormats(t *testing.T) {
	yes, no := true, false
	want := &DriverOptions{
		Docker: &DockerDriverOptions{
			AllowPrivileged:      &no,
			AllowDevices:         []string{"/dev/ttyUSB0", "/dev/snd"},
			AllowSeccompProfiles: []string{"/etc/norca/seccomp/web.json"},
			AllowCredentialSpecs: []string{"file://web.json", "registry://web"},
			AllowCaps:            []string{"chown", "NET_RAW"},
			AllowRuntimes:        []string{"runc", "kata"},
			AllowLogDrivers:      []string{"json-file", "local"},
			VerifyImageAccess:    &yes,
			Auth:                 &DockerAuthOptions{ConfigFile: "keys/docker.json.enc", Helper: "ecr-login"},
			Volumes:              &DockerVolumeOptions{Enabled: &yes},
		},
		Exec:  &ExecDriverOptions{AllowCaps: []string{}, AllowHostPIDMode: &yes},
		Java:  &ExecDriverOptions{AllowCaps: []string{"all"}, AllowHostIPCMode: &no},
		QEMU:  &QEMUDriverOptions{ImagePaths: []string{"/srv/images"}, ArgsAllowlist: []string{"-smp"}},
		Exec2: &Exec2DriverOptions{AllowRoot: &yes},
	}
	for format, text := range map[Format]string{FormatYAML: driverOptionsYAML, FormatHCL: driverOptionsHCL} {
		p, err := Parse([]byte(text), format, t.TempDir())
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		if got := p.Inventory.Clients[0].ClientSettings.DriverOptions; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", format, got, want)
		}
		if w := p.driverOptionWarnings(); len(w) != 1 || !strings.Contains(w[0], "docker.allow_credential_specs has no effect on 10.0.0.2") {
			t.Errorf("%s: warnings %q, want that of the credential specs on Linux", format, w)
		}
	}
}

// A plan that is written to a file keeps an empty allow_caps and
// allow_runtimes: without them the jobs would get the defaults back.
func TestDriverOptionsSaveKeepsEmptyLists(t *testing.T) {
	p := validPlan()
	p.ClientDefaults = &ClientSettings{DriverOptions: &DriverOptions{
		Docker: &DockerDriverOptions{AllowCaps: []string{}, AllowRuntimes: []string{}}, Exec: &ExecDriverOptions{},
		Java: &ExecDriverOptions{},
	}}
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := p.SaveToFile(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	o := got.ClientDefaults.DriverOptions
	if o.Docker == nil || o.Docker.AllowCaps == nil || len(o.Docker.AllowCaps) != 0 {
		t.Errorf("docker = %+v, want an empty allow_caps", o.Docker)
	}
	if o.Docker == nil || o.Docker.AllowRuntimes == nil || len(o.Docker.AllowRuntimes) != 0 {
		t.Errorf("docker = %+v, want an empty allow_runtimes", o.Docker)
	}
	if o.Exec == nil || o.Exec.AllowCaps != nil {
		t.Errorf("exec = %+v, want no allow_caps", o.Exec)
	}
}

func TestDriverOptionsUnknownKey(t *testing.T) {
	for want, text := range map[string]string{
		"allow_privilged": "docker: {allow_privilged: true}",
		"podman":          "podman: {allow_privileged: true}",
		"allow_devices":   "exec: {allow_devices: [/dev/fuse]}",
	} {
		_, err := Parse([]byte("client_defaults:\n  driver_options:\n    "+text+"\ninventory: {masters: [{host: 10.0.0.1}]}\n"), FormatYAML, "")
		if err == nil || !strings.Contains(err.Error(), "unknown key \""+want+"\"") {
			t.Errorf("%s: got %v", text, err)
		}
	}
}

func TestDriverOptionsValidate(t *testing.T) {
	docker := func(o DockerDriverOptions) *DriverOptions { return &DriverOptions{Docker: &o} }
	qemu := func(o QEMUDriverOptions) *DriverOptions { return &DriverOptions{QEMU: &o} }
	for name, o := range map[string]*DriverOptions{
		"empty":            {},
		"empty blocks":     {Docker: &DockerDriverOptions{Volumes: &DockerVolumeOptions{}}, Exec: &ExecDriverOptions{}, QEMU: &QEMUDriverOptions{}, Exec2: &Exec2DriverOptions{}},
		"directory":        docker(DockerDriverOptions{AllowDevices: []string{"/dev/", "/dev/snd/", "/dev/bus/usb/001:002"}}),
		"no devices":       docker(DockerDriverOptions{AllowDevices: []string{}}),
		"names of caps":    docker(DockerDriverOptions{AllowCaps: []string{"CAP_NET_ADMIN", "sys_time", "Bpf", "ALL"}}),
		"no runtimes":      docker(DockerDriverOptions{AllowRuntimes: []string{}}),
		"runtimes":         docker(DockerDriverOptions{AllowRuntimes: []string{"runc", "io.containerd.kata.v2"}}),
		"no profiles":      docker(DockerDriverOptions{AllowSeccompProfiles: []string{}}),
		"log plugin":       docker(DockerDriverOptions{AllowLogDrivers: []string{"journald", "grafana/loki-docker-driver:3.4.2"}}),
		"empty auth":       docker(DockerDriverOptions{Auth: &DockerAuthOptions{}}),
		"helper":           docker(DockerDriverOptions{Auth: &DockerAuthOptions{Helper: "ecr-login"}}),
		"no caps":          {Java: &ExecDriverOptions{AllowCaps: []string{}}},
		"no image paths":   qemu(QEMUDriverOptions{ImagePaths: []string{}}),
		"Windows image":    qemu(QEMUDriverOptions{ImagePaths: []string{`D:\images`}}),
		"long qemu option": qemu(QEMUDriverOptions{ArgsAllowlist: []string{"--smp", "-m"}}),
	} {
		p := validPlan()
		p.ClientDefaults = &ClientSettings{DriverOptions: o}
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for want, o := range map[string]*DriverOptions{
		`docker.allow_devices: "dev/snd" is not an absolute path`:              docker(DockerDriverOptions{AllowDevices: []string{"dev/snd"}}),
		`docker.allow_devices: "" is not an absolute path`:                     docker(DockerDriverOptions{AllowDevices: []string{""}}),
		`docker.allow_devices: "/dev/../dev/snd" is not a plain path`:          docker(DockerDriverOptions{AllowDevices: []string{"/dev/../dev/snd"}}),
		`docker.allow_devices: "/dev/ttyUSB*" is not the path of a device`:     docker(DockerDriverOptions{AllowDevices: []string{"/dev/ttyUSB*"}}),
		`docker.allow_devices: "/dev/a:/dev/b" is not the path of a device`:    docker(DockerDriverOptions{AllowDevices: []string{"/dev/a:/dev/b"}}),
		`docker.allow_devices: "/dev/fuse:rwm" is not the path of a device`:    docker(DockerDriverOptions{AllowDevices: []string{"/dev/fuse:rwm"}}),
		`docker.allow_caps: "NET_RWA" is not the name of a capability`:         docker(DockerDriverOptions{AllowCaps: []string{"NET_RWA"}}),
		`docker.allow_runtimes: "" is not the name of a runtime`:               docker(DockerDriverOptions{AllowRuntimes: []string{"runc", ""}}),
		`docker.allow_runtimes: "runc nvidia" is not the name of a runtime`:    docker(DockerDriverOptions{AllowRuntimes: []string{"runc nvidia"}}),
		`docker.allow_seccomp_profiles: "web.json" is not an absolute path`:    docker(DockerDriverOptions{AllowSeccompProfiles: []string{"web.json"}}),
		`docker.allow_seccomp_profiles: "" is not an absolute path`:            docker(DockerDriverOptions{AllowSeccompProfiles: []string{""}}),
		`docker.allow_seccomp_profiles: "/etc/*.json" is not the path of one`:  docker(DockerDriverOptions{AllowSeccompProfiles: []string{"/etc/*.json"}}),
		`docker.allow_seccomp_profiles: "/etc/seccomp/" is not a plain path`:   docker(DockerDriverOptions{AllowSeccompProfiles: []string{"/etc/seccomp/"}}),
		`docker.allow_seccomp_profiles: "/etc/../a.json" is not a plain path`:  docker(DockerDriverOptions{AllowSeccompProfiles: []string{"/etc/../a.json"}}),
		`docker.allow_log_drivers: an empty list allows every log driver`:      docker(DockerDriverOptions{AllowLogDrivers: []string{}}),
		`docker.allow_log_drivers: "" is not the name of a log driver`:         docker(DockerDriverOptions{AllowLogDrivers: []string{""}}),
		`docker.allow_log_drivers: "json*" is not the name of a log driver`:    docker(DockerDriverOptions{AllowLogDrivers: []string{"json*"}}),
		`docker.auth.helper: "/usr/bin/x" is not the name of a helper`:         docker(DockerDriverOptions{Auth: &DockerAuthOptions{Helper: "/usr/bin/x"}}),
		`docker.auth.helper: "docker-credential-pass" is not the name of a`:    docker(DockerDriverOptions{Auth: &DockerAuthOptions{Helper: "docker-credential-pass"}}),
		`exec.allow_caps: "" is not the name of a capability`:                  {Exec: &ExecDriverOptions{AllowCaps: []string{""}}},
		`java.allow_caps: "*" is not the name of a capability`:                 {Java: &ExecDriverOptions{AllowCaps: []string{"*"}}},
		`qemu.image_paths: "images" is not an absolute path`:                   qemu(QEMUDriverOptions{ImagePaths: []string{"images"}}),
		`qemu.image_paths: "/srv/*.img" has a pattern`:                         qemu(QEMUDriverOptions{ImagePaths: []string{"/srv/*.img"}}),
		`qemu.args_allowlist: an empty list allows every argument`:             qemu(QEMUDriverOptions{ArgsAllowlist: []string{}}),
		`qemu.args_allowlist: "smp" is not an option of QEMU, such as "-smp"`:  qemu(QEMUDriverOptions{ArgsAllowlist: []string{"smp"}}),
		`qemu.args_allowlist: "-smp 2" is not an option of QEMU, such as "-sm`: qemu(QEMUDriverOptions{ArgsAllowlist: []string{"-smp 2"}}),
	} {
		for where, set := range map[string]func(p *DeploymentPlan, cs *ClientSettings){
			"client_defaults":     func(p *DeploymentPlan, cs *ClientSettings) { p.ClientDefaults = cs },
			"node_scaling.client": func(p *DeploymentPlan, cs *ClientSettings) { p.NodeScaling = &NodeScalingConfig{Client: cs} },
			"client 10.0.0.2": func(p *DeploymentPlan, cs *ClientSettings) {
				p.Inventory.Clients = []NodeConfig{{Host: "10.0.0.2", ClientSettings: cs}}
			},
		} {
			p := validPlan()
			set(p, &ClientSettings{DriverOptions: o})
			p.SetDefaults()
			err := p.Validate()
			if err == nil || !strings.Contains(err.Error(), where+": driver_options."+want) {
				t.Errorf("%s: got %v, want %s", where, err, want)
			}
		}
	}
}

// The block of one driver is taken whole from the node, and the other
// drivers from the defaults: a node can refuse what the defaults allow, and
// what it has is what its block says.
func TestDriverOptionsMerge(t *testing.T) {
	yes, no := true, false
	d := &ClientSettings{DriverOptions: &DriverOptions{
		Docker: &DockerDriverOptions{AllowPrivileged: &yes, AllowDevices: []string{"/dev/snd"}},
		Exec:   &ExecDriverOptions{AllowHostPIDMode: &yes},
		Exec2:  &Exec2DriverOptions{AllowRoot: &yes},
	}}
	n := &ClientSettings{DriverOptions: &DriverOptions{
		Docker: &DockerDriverOptions{AllowPrivileged: &no},
		Exec2:  &Exec2DriverOptions{},
		QEMU:   &QEMUDriverOptions{ImagePaths: []string{"/srv"}},
	}}
	got := MergeClientSettings(d, n).DriverOptions
	want := &DriverOptions{Docker: n.DriverOptions.Docker, Exec: d.DriverOptions.Exec, QEMU: n.DriverOptions.QEMU, Exec2: n.DriverOptions.Exec2}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged = %+v, want %+v", got, want)
	}
	if n.DriverOptions.Exec != nil || d.DriverOptions.QEMU != nil {
		t.Error("the merge changed what it merges")
	}
	if got := MergeClientSettings(d, &ClientSettings{}).DriverOptions; !reflect.DeepEqual(got, d.DriverOptions) {
		t.Errorf("without options of the node = %+v", got)
	}
	if got := MergeClientSettings(&ClientSettings{}, n).DriverOptions; !reflect.DeepEqual(got, n.DriverOptions) {
		t.Errorf("without options of the defaults = %+v", got)
	}
}

// Options of a driver that a node does not run are a warning that names the
// place in the plan: once for client_defaults, and only when no node runs
// the driver.
func TestDriverOptionsWarnings(t *testing.T) {
	const head = `
client_defaults:
  drivers: [docker]
  driver_options: {%s}
node_scaling: {client: {drivers: [docker, exec]}}
inventory:
  masters: [{host: 10.0.0.1}]
  clients:
    - {host: 10.0.0.2, hostname: c1, client_settings: {%s}}
    - {host: 10.0.0.3, hostname: c2, platform: %s}
`
	for name, tc := range map[string]struct {
		defaults, node, platform string
		want                     []string
	}{
		"none":                 {platform: "linux"},
		"default of the nodes": {defaults: "docker: {allow_privileged: true}, exec: {allow_host_pid_mode: true}", platform: "linux"},
		"defaults without a node": {defaults: "java: {allow_host_pid_mode: true}", platform: "linux",
			want: []string{"client_defaults: driver_options.java has no effect: no client has java in its drivers"}},
		"node": {node: "driver_options: {qemu: {image_paths: [/srv]}}", platform: "linux",
			want: []string{"client c1: driver_options.qemu has no effect: qemu is not in its drivers"}},
		"auth file of a scaled node": {defaults: "docker: {auth: {config_file: docker.json, helper: pass}}", platform: "linux",
			want: []string{"docker.auth.config_file is not on the machines of the node scaling operator"}},
		"auth file of the inventory": {node: "driver_options: {docker: {auth: {config_file: docker.json}}}", platform: "linux"},
		"devices on Windows": {defaults: "docker: {allow_devices: [/dev/snd]}", platform: "windows",
			want: []string{"docker.allow_devices has no effect on the Windows clients c2"}},
		"profiles on Windows": {defaults: "docker: {allow_seccomp_profiles: [/etc/a.json], allow_log_drivers: [local]}", platform: "windows",
			want: []string{"docker.allow_seccomp_profiles has no effect on the Windows clients c2"}},
		"credential specs on Linux": {defaults: "docker: {allow_credential_specs: ['file://a.json']}", platform: "windows",
			want: []string{"docker.allow_credential_specs has no effect on c1, node_scaling.client: only Windows"}},
	} {
		text := strings.Replace(head, "{%s}", "{"+tc.defaults+"}", 1)
		text = strings.Replace(strings.Replace(text, "{%s}", "{"+tc.node+"}", 1), "%s", tc.platform, 1)
		p, err := Parse([]byte(text), FormatYAML, "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		p.NodeScaling.Enabled = true // it needs more of the plan than these checks do
		got := p.driverOptionWarnings()
		if len(got) != len(tc.want) {
			t.Fatalf("%s: got %q, want %q", name, got, tc.want)
		}
		for i := range got {
			if !strings.Contains(got[i], tc.want[i]) {
				t.Errorf("%s: got %q, want %q", name, got[i], tc.want[i])
			}
			if !strings.Contains(strings.Join(p.Warnings(), "\n"), got[i]) {
				t.Errorf("%s: Warnings lacks %q", name, got[i])
			}
		}
	}
}

// The client block has one options map, which the deployer writes: with a
// second one in extra the agent does not start.
func TestOptionsInExtraRefused(t *testing.T) {
	for _, extra := range []string{
		"options = {\n  \"user.denylist\" = \"bob\"\n}",
		"gc_interval = \"1m\"\noptions {\n  \"user.denylist\" = \"bob\"\n}",
	} {
		p := validPlan()
		p.ClientDefaults = &ClientSettings{Extra: extra}
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "client_defaults: extra sets options") {
			t.Errorf("%q: got %v", extra, err)
		}
	}
	p := validPlan()
	p.ClientDefaults = &ClientSettings{Extra: "dns {\n  options = 1\n}\n# options = {}"}
	if err := p.Validate(); err != nil {
		t.Errorf("another options: %v", err)
	}
}

// An empty block of a node refuses what the defaults allow, in both formats.
func TestDriverOptionsEmptyBlockRefuses(t *testing.T) {
	for format, text := range map[Format]string{
		FormatYAML: `
client_defaults: {driver_options: {docker: {allow_privileged: true}}}
inventory:
  masters: [{host: 10.0.0.1}]
  clients: [{host: 10.0.0.2, client_settings: {driver_options: {docker: {}}}}]
`,
		FormatHCL: `
client_defaults {
  driver_options {
    docker {
      allow_privileged = true
    }
  }
}
inventory {
  masters {
    host = "10.0.0.1"
  }
  clients {
    host = "10.0.0.2"
    client_settings {
      driver_options {
        docker {}
      }
    }
  }
}
`,
	} {
		p, err := Parse([]byte(text), format, "")
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		if d := p.Inventory.Clients[0].ClientSettings.DriverOptions.Docker; d == nil || d.AllowPrivileged != nil {
			t.Errorf("%s: docker = %+v, want the empty block of the node", format, d)
		}
	}
}

// The default drivers count as drivers of a client and of a scaled node.
func TestDriverOptionsOfTheDefaultDrivers(t *testing.T) {
	p, err := Parse([]byte(`
client_defaults: {driver_options: {docker: {allow_privileged: true}}}
node_scaling: {client: {driver_options: {exec: {allow_host_pid_mode: true}}}}
inventory: {masters: [{host: 10.0.0.1}]}
`), FormatYAML, "")
	if err != nil {
		t.Fatal(err)
	}
	if w := p.driverOptionWarnings(); len(w) != 0 {
		t.Errorf("warnings %q", w)
	}
}

// The rules are those of the plugin, on every system: an agent does not start
// with an entry that it refuses. A spec given as raw:// can have a password,
// so the error does not repeat it.
func TestDriverOptionsCredentialSpecs(t *testing.T) {
	validate := func(entry string) error {
		p := validPlan()
		p.ClientDefaults = &ClientSettings{DriverOptions: &DriverOptions{Docker: &DockerDriverOptions{
			AllowCredentialSpecs: []string{"file://first.json", entry},
		}}}
		return p.Validate()
	}
	for _, entry := range []string{
		"file://web.json", "file://team/web.json", `file://team\web app.json`, "file://m\u00fcller.json", "file://null.json",
		"registry://web", `registry://team/a\b:c`,
	} {
		if err := validate(entry); err != nil {
			t.Errorf("%q: %v", entry, err)
		}
	}
	for want, entries := range map[string][]string{
		"an entry is a credential spec as file://web.json or registry://web": {
			"", "web.json", "file:web.json", "File://web.json", "config://web", "credentialspec=file://web",
			`raw://{"PluginInput":"tops3cret"}`,
		},
		"is not the path of one file below the CredentialSpecs directory of Docker": {
			"file://", "file:///web.json", `file://\web.json`, `file://C:\web.json`, "file://C:web.json", `file://\\host\share\web`,
			`file://\\?\C:\web.json`, "file://../web.json", `file://team\..\web.json`, "file://./web.json", "file://team//web.json",
			"file://team/", "file://web.json.", "file://web.json ", "file:// web.json", "file://team /web.json", "file://web.json:stream",
			"file://*.json", "file://web?.json", "file://a|b", "file://<a>", `file://"a"`, "file://web\n.json",
			"file://NUL", "file://team/com1.json", "file://Aux .json", "file://lpt\u00b9",
		},
		"is not the name of a value in the registry": {"registry://", "registry:// web", "registry://web ", "registry://a\x00b"},
	} {
		for _, entry := range entries {
			err := validate(entry)
			if err == nil || !strings.Contains(err.Error(), "driver_options.docker.allow_credential_specs: ") || !strings.Contains(err.Error(), want) {
				t.Errorf("%q: got %v, want %q", entry, err, want)
			} else if strings.Contains(err.Error(), "tops3cret") {
				t.Errorf("%q: the error has the spec: %v", entry, err)
			}
		}
	}
}
