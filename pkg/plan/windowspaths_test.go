// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// windowsPathsPlan is a plan with a server and a client of a platform. paths
// are the paths of the platform, overrides those of the client.
func windowsPathsPlan(platform, paths, overrides string) string {
	return fmt.Sprintf(`
metadata: {name: prod, region: eu}
release: {source: local-path, local_binary_path: ./norca}
paths:
  %[1]s: {%[2]s}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
  clients:
    - {host: 10.0.0.9, hostname: w1, platform: %[1]s, path_overrides: {%[3]s}}
`, platform, paths, overrides)
}

// A host volume is for jobs. One that is a directory of Norca itself is
// refused, one in data_dir beside the others is not. The logs get a warning.
func TestValidate_WindowsDirVolumes(t *testing.T) {
	const paths = `config_dir: 'D:\n\config', tls_dir: 'D:\n\tls', data_dir: 'D:\n\data', log_dir: 'D:\n\logs'`
	parse := func(path string) (*DeploymentPlan, error) {
		volume := "path_overrides: {}, client_settings: {custom_host_volumes: [{name: pg, path: '" + path + "'}]}"
		return Parse([]byte(strings.Replace(windowsPathsPlan("windows", paths, ""), "path_overrides: {}", volume, 1)), FormatYAML, t.TempDir())
	}
	for path, want := range map[string]string{
		`D:\n\config`:        "config_dir",
		`d:/N/tls/`:          "tls_dir",
		`D:\n\data`:          "data_dir",
		`D:\n\data\server`:   "data_dir",
		`D:\n\data\.\Client`: "data_dir",
		`D:\n\data\plugins`:  "data_dir",
		`D:\n\x\..\config`:   "config_dir",
		`D:\n\data\volumes`:  "",
		`D:\n\data\serverx`:  "",
		`D:\n`:               "",
		`D:\n\logs`:          "",
	} {
		p, err := parse(path)
		if want != "" {
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "host volume pg") || !strings.Contains(err.Error(), path) {
				t.Errorf("%s: err %v", path, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		warned := slices.ContainsFunc(p.Warnings(), func(w string) bool { return strings.Contains(w, "host volume pg") && strings.Contains(w, "log_dir") })
		if warned != strings.HasSuffix(path, "logs") {
			t.Errorf("%s: warnings %q", path, p.Warnings())
		}
	}
}

// The directories of a Windows node get rights of their own. A plan whose
// paths do not allow that is refused.
func TestValidate_WindowsDirs(t *testing.T) {
	for _, tt := range []struct {
		name, paths, overrides string
		// want are parts of the error, none for a plan that is accepted.
		want []string
	}{
		{"the defaults", "", "", nil},
		{"another drive", `config_dir: 'D:\norca\config', tls_dir: 'D:\norca\tls', data_dir: 'D:\norca\data', log_dir: 'D:\norca\logs'`, "", nil},
		{"slashes", `config_dir: 'D:/norca/config'`, "", nil},
		{"tls_dir in config_dir", `config_dir: 'D:\norca', tls_dir: 'D:\norca\tls'`, "", nil},
		{"tls_dir is config_dir", `config_dir: 'D:\norca', tls_dir: 'D:\norca'`, "", nil},
		{"in C:\\ProgramData", `config_dir: 'C:\ProgramData\cfg'`, "", nil},
		{"in C:\\Program Files", `config_dir: 'C:\Program Files\norca\config'`, "", nil},
		{"data_dir and log_dir in config_dir", `config_dir: 'D:\n', data_dir: 'D:\n\data', log_dir: 'D:\n\logs'`, "", nil},
		{"apps_dir in data_dir", `data_dir: 'D:\n', apps_dir: 'D:\n\apps'`, "", nil},
		{"a name that only starts the same", `config_dir: 'D:\n', apps_dir: 'D:\norca\apps'`, "", nil},

		{"the root of a drive", `config_dir: 'D:\'`, "", []string{"config_dir", `D:\`, "root of a drive"}},
		{"the root of a drive, tls_dir", `tls_dir: 'D:\'`, "", []string{"tls_dir", "root of a drive"}},
		{"the root of a drive, data_dir", `data_dir: 'D:/'`, "", []string{"data_dir", "root of a drive"}},
		{"the root of a drive, log_dir", `log_dir: 'E:\.\'`, "", []string{"log_dir", "root of a drive"}},
		{"C:\\ProgramData", `data_dir: 'c:\programdata'`, "", []string{"data_dir", `C:\ProgramData`, "directory of the system"}},
		{"C:\\Users", `log_dir: 'C:\Users'`, "", []string{"log_dir", `C:\Users`, "directory of the system"}},
		{"in C:\\Windows", `config_dir: 'C:\Windows\norca'`, "", []string{"config_dir", `C:\Windows`, "directory of the system"}},
		{"no absolute path", `config_dir: 'norca\config'`, "", []string{"config_dir", "no absolute path"}},
		{"a path with ..", `tls_dir: 'D:\norca\..\tls'`, "", []string{"tls_dir", "has a .."}},
		{"a short name", `log_dir: 'C:\PROGRA~3\logs'`, "", []string{"log_dir", "PROGRA~3"}},

		{"apps_dir in config_dir", `config_dir: 'D:\norca', apps_dir: 'd:\NORCA\apps'`, "", []string{"apps_dir", `d:\NORCA\apps`, "config_dir", `D:\norca`}},
		{"apps_dir is log_dir", `log_dir: 'D:\norca', apps_dir: 'D:\norca'`, "", []string{"apps_dir", "log_dir"}},
		{"programs_dir in tls_dir", `tls_dir: 'D:\tls', programs_dir: 'D:\tls\bin'`, "", []string{"programs_dir", "tls_dir"}},
		{"cni_bin_dir in log_dir", `log_dir: 'D:\logs', cni_bin_dir: 'D:\logs\cni'`, "", []string{"cni_bin_dir", "log_dir"}},
		{"cni_config_dir in config_dir", `config_dir: 'C:\ProgramData\norca'`, "", []string{"cni_config_dir", "config_dir"}},
		{"log_dir in data\\alloc", `data_dir: 'D:\data', log_dir: 'D:\data\alloc\logs'`, "", []string{"log_dir", "data_dir", `D:\data\alloc`}},
		{"config_dir is data\\alloc", `data_dir: 'D:\data', config_dir: 'D:/data/Alloc'`, "", []string{"config_dir", "data_dir", `D:\data\alloc`}},
		{"tls_dir in data\\alloc", `data_dir: 'D:\data', tls_dir: 'D:\data\alloc\tls'`, "", []string{"tls_dir", "data_dir", `D:\data\alloc`}},

		{"apps_dir is data_dir", `data_dir: 'D:\data', apps_dir: 'd:/Data'`, "", []string{"apps_dir", "data_dir", `D:\data`}},
		{"apps_dir is data\\server", `data_dir: 'D:\data', apps_dir: 'D:\data\server'`, "", []string{"apps_dir", "data_dir", `D:\data\server`}},
		{"apps_dir is data\\client", `data_dir: 'D:\data', apps_dir: 'D:\data\Client'`, "", []string{"apps_dir", "data_dir", `D:\data\client`}},
		{"apps_dir is data\\plugins", `data_dir: 'D:\data', apps_dir: 'D:\data\plugins'`, "", []string{"apps_dir", "data_dir", `D:\data\plugins`}},
		{"apps_dir in data_dir", `data_dir: 'D:\data', apps_dir: 'D:\data\apps'`, "", nil},

		{"path_overrides", "", `config_dir: 'E:\'`, []string{"config_dir", "root of a drive"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(windowsPathsPlan("windows", tt.paths, tt.overrides)), FormatYAML, t.TempDir())
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("the plan is accepted")
			}
			for _, w := range append(tt.want, "10.0.0.9") {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%v: no %q", err, w)
				}
			}
		})
	}
	// One directory in another one is right on Linux.
	for _, paths := range []string{
		`config_dir: /srv/norca, apps_dir: /srv/norca/apps, cni_config_dir: /srv/norca/cni`,
		`data_dir: /srv/data, log_dir: /srv/data/alloc/logs`,
		`config_dir: /usr/norca, tls_dir: /etc/ssl/norca, log_dir: /var/log/norca, bin_dir: /usr/bin, apps_dir: /srv/norca`,
		`data_dir: /data, cni_bin_dir: /usr/lib/cni`,
		`data_dir: /mnt/norca`,
		`data_dir: /home/norca`,
	} {
		if _, err := Parse([]byte(windowsPathsPlan("linux", paths, "")), FormatYAML, t.TempDir()); err != nil {
			t.Errorf("%s: %v", paths, err)
		}
	}
	// The directories that get closed rights, or that purge_data deletes, are none of the system.
	for _, tt := range []struct{ paths, want string }{
		{"config_dir: /etc", "config_dir: /etc is a directory of the system"},
		{"config_dir: /etc/", "config_dir: /etc/ is /etc,"},
		{"config_dir: /usr/local/etc", "config_dir: /usr/local/etc is"},
		{"config_dir: /etc/default", "config_dir: /etc/default is"},
		{"log_dir: /var/log", "log_dir: /var/log is"},
		{"log_dir: /var", "log_dir: /var is"},
		{"tls_dir: /etc/ssl/certs", "tls_dir: /etc/ssl/certs is"},
		{"tls_dir: /etc/ssl/private", "tls_dir: /etc/ssl/private is"},
		{"tls_dir: /etc/pki/tls/certs", "tls_dir: /etc/pki/tls/certs is"},
		{"data_dir: /opt", "data_dir: /opt is"},
		{"data_dir: /mnt", "If the agent of the node has its data there already, first stop the agent and move the data to the new directory. Then set the path and apply"},
		{"data_dir: /", "data_dir: / is the root"},
		{"tls_dir: /etc/ssh", "tls_dir: /etc/ssh is"},
		{"data_dir: /var/lib", "data_dir: /var/lib is"},
		{"data_dir: /proc/x", "data_dir: /proc/x is inside /proc"},
		{"log_dir: logs", "log_dir: \"logs\" is no absolute path"},
		{"log_dir: /var/log/norca/..", "has a .."},
		{"bin_dir: /root", "bin_dir: /root is"},
		{"bin_dir: /tmp", "bin_dir: /tmp is"},
		{"cni_bin_dir: /", "cni_bin_dir: / is the root"},
		{"cni_config_dir: /var/tmp", "cni_config_dir: /var/tmp is"},
		{"bin_dir: /etc/ssl/private", "bin_dir: /etc/ssl/private is"},
		{"bin_dir: /etc/pki/tls/private/", "bin_dir: /etc/pki/tls/private/ is"},
		{"cni_bin_dir: /boot", "cni_bin_dir: /boot is"},
		{"cni_config_dir: /home", "cni_config_dir: /home is"},
	} {
		if _, err := Parse([]byte(windowsPathsPlan("linux", "", tt.paths)), FormatYAML, t.TempDir()); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want %q", tt.paths, err, tt.want)
		}
	}
	// A plan without Windows nodes can have such paths for them too.
	if _, err := Parse([]byte(`
metadata: {name: prod, region: eu}
paths: {windows: {config_dir: 'D:\'}}
inventory: {masters: [{host: 10.0.0.1}]}
`), FormatYAML, t.TempDir()); err != nil {
		t.Error(err)
	}
}

// purge_data deletes whole directories. None of them can be one of the system.
func TestCheckPurge(t *testing.T) {
	p, err := Parse([]byte(windowsPathsPlan("linux", "", "")), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		platform, want string
		paths          PathConfig
	}{
		{"linux", "", PathConfig{}},
		{"linux", "log_dir", PathConfig{LogDir: "/var/log"}},
		{"linux", "data_dir", PathConfig{DataDir: "/"}},
		{"linux", "apps_dir", PathConfig{AppsDir: "/opt"}},
		{"linux", "data_dir", PathConfig{DataDir: "/home/norca"}},
		{"linux", "", PathConfig{DataDir: "/home/norca/data"}},
		{"windows", "log_dir", PathConfig{LogDir: `C:\Users\norca`}},
		{"windows", "", PathConfig{LogDir: `C:\Users\norca\log`}},
		{"windows", "data_dir", PathConfig{DataDir: `C:\ProgramData\ssh`}},
		{"windows", "", PathConfig{DataDir: `D:\n\data`, LogDir: `D:\n\log`, AppsDir: `D:\n\apps`}},
		{"windows", "apps_dir", PathConfig{DataDir: `D:\n\data`, LogDir: `D:\n\log`, AppsDir: `D:\`}},
	} {
		d := &DecommissionNode{Platform: tt.platform, PathOverrides: &tt.paths, PurgeData: true}
		if err := p.CheckPurge(d); (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), "deletes "+tt.want) {
			t.Errorf("%+v: %v", tt.paths, err)
		}
		d.Unreachable = true
		gone := p.CheckPurge(d)
		d.Unreachable, d.PurgeData = false, false
		if err := p.CheckPurge(d); gone != nil || err != nil {
			t.Errorf("nothing is deleted: %v, %v", gone, err)
		}
	}
}

// The directory of the backups can be in one of Norca. No node that leaves takes the backups with it.
func TestCheckPurge_Backups(t *testing.T) {
	p, err := Parse([]byte(windowsPathsPlan("linux", "", "")), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p.Backup = &BackupConfig{Destinations: []BackupDestinationConfig{{Name: "far", Bucket: "bkt"}, {Name: "near", Type: "directory", Path: "/data/backups"}}}
	for _, tt := range []struct {
		dir, role string
		refused   bool
	}{{"/data", RoleMaster, true}, {"/data", "", true}, {"/data/backups", RoleMaster, true}, {"/data/other", RoleMaster, false}, {"/data", RoleClient, false}} {
		d := &DecommissionNode{Role: tt.role, PurgeData: true}
		d.PathOverrides = &PathConfig{DataDir: tt.dir, LogDir: "/srv/log", AppsDir: "/srv/apps"}
		err := p.CheckPurge(d)
		if (err != nil) != tt.refused || err != nil && !strings.Contains(err.Error(), `purge_data deletes data_dir, but the backups of the destination "near" (/data/backups) are in `+tt.dir+". ") {
			t.Errorf("%s of %q: %v", tt.dir, tt.role, err)
		}
	}
}

// What is on a file system of the storage block stays in an uninstall. A directory in data_dir is
// refused all the same: the entry can leave the plan before the node does.
func TestCheckPurge_BackupsOnStorage(t *testing.T) {
	p, err := Parse([]byte(windowsPathsPlan("linux", "", "")), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := &DecommissionNode{Role: RoleMaster, PurgeData: true, PathOverrides: &PathConfig{DataDir: "/data", LogDir: "/srv/log", AppsDir: "/srv/apps"}}
	for dir, refused := range map[string]bool{"/mnt/nas/backups": false, "/data/backups": true} {
		p.Backup = &BackupConfig{Destination: BackupDestinationConfig{Name: "nas", Type: BackupTypeDirectory, Path: dir}}
		p.Storage = []StorageConfig{{Name: "nas", Mount: dir}}
		if err := p.CheckPurge(d); (err != nil) != refused {
			t.Errorf("%s: %v", dir, err)
		}
	}
}

// The files of a host volume are those of the jobs, wherever the volume is.
func TestCheckPurge_HostVolumes(t *testing.T) {
	p, err := Parse([]byte(windowsPathsPlan("linux", "", "")), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	linux := &PathConfig{DataDir: "/data", LogDir: "/srv/log", AppsDir: "/srv/apps"}
	for _, tt := range []struct {
		platform, volume, want string
		paths                  *PathConfig
	}{
		{"linux", "/data/shared/pg", "data_dir", linux},
		{"linux", "/data", "data_dir", linux},
		{"linux", "/srv/log/./web/", "log_dir", linux},
		{"linux", "/srv/apps/own", "apps_dir", linux},
		{"linux", "/srv/../data/x", "data_dir", linux},
		{"linux", "/data2/pg", "", linux},
		{"linux", "/srv", "", linux},
		{"windows", `d:/DATA/pg`, "data_dir", &PathConfig{DataDir: `D:\data`}},
		{"windows", `D:\data2`, "", &PathConfig{DataDir: `D:\data`}},
	} {
		volumes := []HostVolumeConfig{{Name: "other", Path: "/other"}, {Name: "pg", Path: tt.volume}}
		d := &DecommissionNode{Role: RoleClient, PurgeData: true}
		d.Platform, d.PathOverrides = tt.platform, tt.paths
		d.ClientSettings = &ClientSettings{CustomHostVolumes: volumes}
		check := func(how string) {
			err := p.CheckPurge(d)
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), "purge_data deletes "+tt.want+", but the host volume pg ("+tt.volume+") is in ") {
				t.Errorf("%s, %s: %v", tt.volume, how, err)
			}
		}
		check("of the node")
		p.ClientDefaults = &ClientSettings{CustomHostVolumes: volumes}
		d.ClientSettings = nil
		check("of all clients")
		d.ClientSettings = &ClientSettings{CustomHostVolumes: volumes[:1]} // it takes the place of the common ones
		if err := p.CheckPurge(d); err != nil {
			t.Errorf("a node with volumes of its own: %v", err)
		}
		d.ClientSettings = nil
		d.Role = RoleMaster
		if err := p.CheckPurge(d); err != nil {
			t.Errorf("a server: %v", err)
		}
		p.ClientDefaults = nil
	}
}
