// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	digestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

const programsHCL = `
paths {
  linux {
    programs_dir = "/srv/tools"
  }
}
programs "node_exporter" {
  url     = "https://example.com/v1/node_exporter-{os}-{arch}{musl}.tar.gz"
  extract = "node_exporter"
  checksums_sha256 {
    linux_amd64      = "` + digestA + `"
    linux_arm64_musl = "` + digestB + `"
  }
  auth {
    username = "ci"
    password = "!enc:v1:aes-gcm:b3du"
  }
  roles = ["client"]
}
programs "shoptool" {
  file            = "shoptool"
  checksum_sha256 = "` + digestA + `"
  hosts           = ["s1"]
}
scripts {
  name     = "start"
  phase    = "post_packages"
  inline   = "true"
  programs = ["node_exporter"]
}
inventory {
  masters {
    host     = "10.0.0.1"
    hostname = "s1"
  }
  clients {
    host     = "10.0.0.2"
    hostname = "w1"
    path_overrides {
      programs_dir = "/opt/w1"
    }
  }
}
`

const programsYAML = `
paths: {linux: {programs_dir: /srv/tools}}
programs:
  - name: node_exporter
    url: "https://example.com/v1/node_exporter-{os}-{arch}{musl}.tar.gz"
    extract: node_exporter
    checksums_sha256: {linux_amd64: ` + digestA + `, linux_arm64_musl: ` + digestB + `}
    auth: {username: ci, password: "!enc:v1:aes-gcm:b3du"}
    roles: [client]
  - {name: shoptool, file: shoptool, checksum_sha256: ` + digestA + `, hosts: [s1]}
scripts:
  - {name: start, phase: post_packages, inline: "true", programs: [node_exporter]}
inventory:
  masters: [{host: 10.0.0.1, hostname: s1}]
  clients: [{host: 10.0.0.2, hostname: w1, path_overrides: {programs_dir: /opt/w1}}]
`

// programDir is a directory with the files that the plans of the tests name.
func programDir(t *testing.T, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("program"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A program is a block with a label in HCL and an item of a list in YAML.
func TestPrograms_Formats(t *testing.T) {
	want := []ProgramConfig{
		{Name: "node_exporter", URL: "https://example.com/v1/node_exporter-{os}-{arch}{musl}.tar.gz", Extract: "node_exporter",
			ChecksumsSHA256: map[string]string{"linux_amd64": digestA, "linux_arm64_musl": digestB},
			Auth:            &RepositoryAuth{Username: "ci", Password: "!enc:v1:aes-gcm:b3du"}, Roles: []string{"client"}},
		{Name: "shoptool", File: "shoptool", ChecksumSHA256: digestA, Hosts: []string{"s1"}},
	}
	for format, text := range map[Format]string{FormatHCL: programsHCL, FormatYAML: programsYAML} {
		t.Run(string(format), func(t *testing.T) {
			p, err := Parse([]byte(text), format, programDir(t, "shoptool"))
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Validate(); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(p.Programs, want) {
				t.Errorf("got  %+v\nwant %+v", p.Programs, want)
			}
			if got := p.Scripts[0].Programs; !slices.Equal(got, []string{"node_exporter"}) {
				t.Errorf("programs of the script: %q", got)
			}
			if got := p.PathsOf(&p.Inventory.Masters[0]).ProgramsDir; got != "/srv/tools" {
				t.Errorf("programs_dir of the master: %q", got)
			}
			if got := p.PathsOf(&p.Inventory.Clients[0]).ProgramsDir; got != "/opt/w1" {
				t.Errorf("programs_dir of the client: %q", got)
			}
		})
	}
}

func TestProgramsDir_Defaults(t *testing.T) {
	p := validPlan()
	linux, windows := p.PathsOf(&NodeConfig{Platform: "linux"}), p.PathsOf(&NodeConfig{Platform: "windows"})
	if linux.ProgramsDir != "/opt/norca/programs" || windows.ProgramsDir != `C:\norca-programs` {
		t.Errorf("got %q and %q", linux.ProgramsDir, windows.ProgramsDir)
	}
	for _, n := range []*NodeConfig{{Platform: "linux"}, {Platform: "windows"}} {
		if err := RefusedProgramsDir(p.PathsOf(n).ProgramsDir, n.Platform == "windows", p.DirsBesidePrograms(n)); err != nil {
			t.Errorf("the default is refused: %v", err)
		}
	}
}

func TestProgramsOf(t *testing.T) {
	p := &DeploymentPlan{Programs: []ProgramConfig{
		{Name: "z"}, {Name: "b", Roles: []string{RoleClient}}, {Name: "a", Roles: []string{RoleMaster}}, {Name: "c", Hosts: []string{"w1"}},
	}}
	names := func(n *NodeConfig, isMaster bool) string {
		var res []string
		for _, c := range p.ProgramsOf(n, isMaster) {
			res = append(res, c.Name)
		}
		return strings.Join(res, " ")
	}
	if got := names(&NodeConfig{Host: "10.0.0.1", Hostname: "s1"}, true); got != "a z" {
		t.Errorf("master: %q", got)
	}
	if got := names(&NodeConfig{Host: "10.0.0.2", Hostname: "w1"}, false); got != "b c z" {
		t.Errorf("client: %q", got)
	}
}

func TestRefusedProgramsDir(t *testing.T) {
	linuxOthers := []string{"/opt/norca/apps", "/opt/cni/bin/", "/etc/norca.d", ""}
	windowsOthers := []string{`C:\norca\apps`, `D:/data/`}

	refused := map[bool][]string{false: {
		"", "opt/tools", "./tools", "/", "//", "/opt/../usr", "/opt/tools/..", "/opt/a\nb", "/opt/a\x00b",
		"/lib", "/lib32", "/lib64", "/libx32", "/lib/x", "/lib64/x", "/usr/./bin", "//usr//local", "/usr/",
		// The other directories of the node, their children and parents.
		"/opt/norca/apps", "/opt/norca/apps/", "/opt/norca/apps/bin", "/opt/norca", "/opt", "/opt/cni", "/opt/cni/bin/x",
	}, true: {
		"", `\tools`, `tools`, `/opt/norca`, `C:`, `C:tools`, `C:\`, `c:/`, `\\server\share\tools`, `\\?\C:\Windows`, `C:\tools\..\Windows`,
		`C:\WINDOWS`, `c:/windows/system32`, `C:\Windows\`, `C:\\Windows`, `C:\.\Windows`, `C:\Program Files (x86)\x`,
		// Other spellings of the same names for Windows.
		`C:\Windows.`, `C:\Windows \x`, `C:\PROGRA~1\x`, `C:\tools:stream`, `C:\tools*`,
		`C:\norca`, `C:\NORCA\Apps\x`, `C:\norca/apps`, `D:\data\x`, `D:\`,
	}}
	for _, d := range []string{"bin", "sbin", "usr", "etc", "boot", "dev", "proc", "sys", "run", "var", "root", "home", "tmp"} {
		refused[false] = append(refused[false], "/"+d, "/"+d+"/x")
	}
	for _, d := range []string{"Windows", "Program Files", "Program Files (x86)", "ProgramData", "Users"} {
		refused[true] = append(refused[true], `C:\`+d, `c:\`+strings.ToLower(d)+`\x`)
	}
	accepted := map[bool][]string{
		false: {"/opt/norca/programs", "/opt/norca/programs/", "/srv/tools", "/srv", "/libs-of-mine", "/library", "/usrlocal", "/binaries/x",
			"/opt/norca/apps-of-mine", "/opt/..tools", "/opt/a b", "/mnt/tools"},
		true: {`C:\norca-programs`, `C:/norca-programs/`, `D:\tools`, `C:\Windows-tools`, `C:\norca\apps2`, `D:\Windows`, `D:\data2`},
	}
	// The root of a drive, also of one where the node has nothing else: its
	// rights reach all files of the drive.
	for _, d := range []string{`D:\`, `D:/`, `D:`, `d:\\`, `E:\.`, `E:/./`} {
		if err := RefusedProgramsDir(d, true, nil); err == nil {
			t.Errorf("%q is accepted", d)
		}
	}
	for _, d := range []string{"/", "//", "/."} {
		if err := RefusedProgramsDir(d, false, nil); err == nil {
			t.Errorf("%q is accepted", d)
		}
	}
	// Systems made with ostree have /opt, /srv and /usr/local as links into
	// /var. Only a directory of its own below the root is left there.
	refused[false] = append(refused[false], "/var/opt/norca/programs", "/var/srv/programs", "/var/usrlocal/programs", "/usr/local/programs", "/var/mnt/programs")
	accepted[false] = append(accepted[false], "/programs")
	for windows, dirs := range refused {
		others := linuxOthers
		if windows {
			others = windowsOthers
		}
		for _, d := range dirs {
			if err := RefusedProgramsDir(d, windows, others); err == nil {
				t.Errorf("%q (windows %t) is accepted", d, windows)
			} else if strings.ContainsAny(err.Error(), "\n\x00") {
				t.Errorf("%q: the error has control characters: %q", d, err)
			}
		}
		for _, d := range accepted[windows] {
			if err := RefusedProgramsDir(d, windows, others); err != nil {
				t.Errorf("%q (windows %t): %v", d, windows, err)
			}
		}
	}
}

func TestPrograms_Validate(t *testing.T) {
	// A plan with a server, two clients and one program.
	yaml := func(program, more string) string {
		return "programs:\n  - {name: tool, " + program + "}\n" + more + `
inventory:
  masters: [{host: 10.0.0.1, hostname: s1}]
  clients:
    - {host: 10.0.0.2, hostname: w1}
    - {host: 10.0.0.3, hostname: w2, arch: arm64}
    - {host: 10.0.0.4, hostname: win1, platform: windows}
`
	}
	const url = "url: 'https://example.com/tool', checksum_sha256: " + digestA
	tests := []struct {
		name, program, more string
		want                string // in the error; "" for a valid plan
	}{
		{"one file for every platform", url, "", ""},
		{"a digest per platform", "url: 'https://example.com/tool-{os}-{arch}', checksums_sha256: {linux_amd64: " + digestA + ", linux_arm64: " + digestB + ", windows_amd64: " + digestB + "}", "", ""},
		{"a digest in capitals", "url: 'https://example.com/tool', checksum_sha256: " + strings.ToUpper(digestA), "", ""},
		{"a local file", "file: tool", "", ""},
		{"local files per platform", "file: 'tool_{os}_{arch}'", "", ""},
		{"only Alpine digests", "url: 'https://example.com/t{musl}', roles: [master], checksums_sha256: {linux_amd64_musl: " + digestA + "}", "", ""},

		{"http", "url: 'http://example.com/tool', checksum_sha256: " + digestA, "", "https"},
		{"no host", "url: 'https:///tool', checksum_sha256: " + digestA, "", "https"},
		{"credentials in the url", "url: 'https://ci:hunter2@example.com/tool', checksum_sha256: " + digestA, "", "auth"},
		{"whitespace in the url", "url: 'https://example.com/a tool', checksum_sha256: " + digestA, "", "whitespace"},
		{"no url and no file", "roles: [client]", "", "exactly one of url or file"},
		{"url and file", url + ", file: tool", "", "exactly one of url or file"},
		{"an unknown placeholder", "url: 'https://example.com/tool-{version}', checksum_sha256: " + digestA, "", "{version}"},
		{"no digest", "url: 'https://example.com/tool'", "", "checksum"},
		{"no digest of a platform", "url: 'https://example.com/tool-{os}-{arch}', checksums_sha256: {linux_amd64: " + digestA + ", windows_amd64: " + digestA + "}", "", "linux_arm64"},
		{"no digest of a platform of files", "file: tool, checksums_sha256: {linux_amd64: " + digestA + "}", "", "linux_arm64"},
		{"one digest for several files", "url: 'https://example.com/tool-{arch}', checksum_sha256: " + digestA, "", "checksums_sha256"},
		{"both digests", url + ", checksums_sha256: {linux_amd64: " + digestA + "}", "", "one of them"},
		{"an unknown platform", "url: 'https://example.com/tool', checksums_sha256: {linux_x86: " + digestA + "}", "", "linux_x86"},
		{"a digest that nobody uses", "url: 'https://example.com/tool', roles: [master], checksums_sha256: {linux_amd64: " + digestA + ", linux_amd64_musl: " + digestB + "}", "", "{musl}"},
		{"a short digest", "url: 'https://example.com/tool', checksum_sha256: abc", "", "64 hex"},
		{"a file that is not there", "file: other", "", "other"},
		{"a file of a platform that is not there", "file: 'part_{arch}'", "", "part_arm64"},
		{"a directory as the file", "file: unpacked", "", "unpacked is a directory"},
		{"a directory for a platform", "file: 'dir_{os}_{arch}'", "", "dir_linux_arm64 is a directory"},
		{"a directory as an archive", "file: unpacked.zip, extract: tool", "", "unpacked.zip is a directory"},
		{"extract of no archive", url + ", extract: tool", "", ".tar.gz"},
		{"extract out of the archive", "url: 'https://example.com/t.zip', extract: '../tool', checksum_sha256: " + digestA, "", "extract"},
		{"extract with a root", "url: 'https://example.com/t.zip', extract: '/bin/tool', checksum_sha256: " + digestA, "", "extract"},
		{"extract with a query", "url: 'https://example.com/t.zip?x=1', extract: 'bin/tool', checksum_sha256: " + digestA, "", ""},
		{"auth of a file", "file: tool, auth: {username: a, password: b}", "", "auth"},
		{"auth without a password", url + ", auth: {username: a}", "", "password"},
		{"auth without a user", url + ", auth: {password: hunter2}", "", "username"},
		{"a colon in the user", url + ", auth: {username: 'a:b', password: hunter2}", "", "username"},
		{"an unknown role", url + ", roles: [worker]", "", "worker"},
		{"an unknown host", url + ", hosts: [w9]", "", "w9"},
		{"a name twice", url + "}\n  - {name: Tool, " + url, "", "Tool"},
		{"a path as a name", url + "}\n  - {name: ../x, " + url, "", "../x"},
		{"a hidden name", url + "}\n  - {name: .x, " + url, "", ".x"},
		{"an option as a name", url + "}\n  - {name: -x, " + url, "", "-x"},
		{"a device of Windows", url + "}\n  - {name: nul.x, " + url, "", "nul.x"},
		{"a device of Windows on Linux", url + "}\n  - {name: aux, roles: [master], " + url, "", ""},

		{"a script with it", url, "scripts: [{name: s, phase: pre_install, inline: x, interpreter: sh, programs: [tool]}]", ""},
		{"a script with an unknown one", url, "scripts: [{name: s, phase: pre_install, inline: x, interpreter: sh, programs: [tol]}]", "tol"},

		{"a directory of the system", url, "paths: {linux: {programs_dir: /usr/local/bin}}", "/usr"},
		{"a directory of the system on Windows", url, "paths: {windows: {programs_dir: 'c:\\windows\\tools'}}", "client[2]"},
		{"the directory of the applications", url, "paths: {linux: {programs_dir: /srv/apps/x, apps_dir: /srv/apps}}", "/srv/apps"},
		{"a directory that no program goes into", url + ", hosts: [w1]", "paths: {windows: {programs_dir: 'C:\\Windows'}}", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := programDir(t, "tool", "tool_linux_amd64", "tool_linux_arm64", "tool_windows_amd64", "part_amd64", "dir_linux_amd64", "dir_windows_amd64")
			for _, d := range []string{"unpacked", "unpacked.zip", "dir_linux_arm64"} {
				if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Parse([]byte(yaml(tt.program, tt.more)), FormatYAML, dir)
			switch {
			case tt.want == "" && err != nil:
				t.Error(err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("got %v, want an error with %q", err, tt.want)
			case err != nil && strings.Contains(err.Error(), "hunter2"):
				t.Errorf("the error has a password: %v", err)
			}
		})
	}
}

// A directory of one node, and the volumes that its jobs can write.
func TestPrograms_ValidateNode(t *testing.T) {
	plan := func(node string) string {
		return "programs: [{name: tool, file: tool, roles: [client]}]\ninventory:\n  masters: [{host: 10.0.0.1}]\n  clients: [{host: 10.0.0.2, " + node + "}]\n"
	}
	for _, tt := range []struct{ name, node, want string }{
		{"a directory of its own", "path_overrides: {programs_dir: /srv/tools}", ""},
		{"a directory of the system", "path_overrides: {programs_dir: /etc/tools}", "client[0] (10.0.0.2): programs_dir"},
		{"the data moved to it", "path_overrides: {data_dir: /opt/norca}", "/opt/norca"},
		{"a volume that jobs write", "client_settings: {custom_host_volumes: [{name: v, path: /opt/norca/programs}]}", "/opt/norca/programs"},
		{"a volume that jobs read", "client_settings: {custom_host_volumes: [{name: v, path: /opt/norca/programs, read_only: true}]}", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(plan(tt.node)), FormatYAML, programDir(t, "tool"))
			if (tt.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
}

// A plan without programs is not tested: plans of today keep working.
func TestPrograms_PlansWithoutPrograms(t *testing.T) {
	for _, paths := range []string{"apps_dir: /opt/norca", "apps_dir: /opt", "programs_dir: /usr/bin"} {
		if _, err := Parse([]byte("paths: {linux: {"+paths+"}}\ninventory: {masters: [{host: 10.0.0.1}]}\n"), FormatYAML, ""); err != nil {
			t.Errorf("%s: %v", paths, err)
		}
	}
}

// No deployer visits a machine of node scaling, so it gets no program.
func TestPrograms_NodeScalingWarning(t *testing.T) {
	for _, tt := range []struct {
		program string
		scaling bool
		want    bool
	}{
		{"file: tool", true, true},
		{"file: tool, roles: [client]", true, true},
		{"file: tool, roles: [master]", true, false},
		{"file: tool, hosts: [10.0.0.1]", true, false},
		{"file: tool", false, false},
	} {
		text := "programs: [{name: tool, " + tt.program + "}]\nsecurity: {tls_enabled: true}\ninventory: {masters: [{host: 10.0.0.1}]}\n"
		if tt.scaling {
			text += "node_scaling: {enabled: true}\n"
		}
		p, err := Parse([]byte(text), FormatYAML, programDir(t, "tool"))
		if err != nil {
			t.Fatal(err)
		}
		found := slices.ContainsFunc(p.Warnings(), func(w string) bool { return strings.Contains(w, "programs") && strings.Contains(w, "tool") })
		if found != tt.want {
			t.Errorf("%s, scaling %t: %q", tt.program, tt.scaling, p.Warnings())
		}
	}
}
