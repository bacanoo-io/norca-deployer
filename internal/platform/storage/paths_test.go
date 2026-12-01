// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func testPlan() *config.DeploymentPlan {
	return &config.DeploymentPlan{Paths: config.PlatformPaths{
		Linux: &config.PathConfig{
			BinDir: "/usr/local/bin", ConfigDir: "/etc/norca.d", DataDir: "/var/lib/norca", LogDir: "/var/log/norca",
			TLSDir: "/etc/norca.d/tls", CNIBinDir: "/opt/cni/bin", CNIConfigDir: "/opt/cni/config", AppsDir: "/opt/norca/apps",
		},
		Windows: &config.PathConfig{
			BinDir: `C:\Program Files\norca\bin`, ConfigDir: `C:\ProgramData\norca\config`, DataDir: `C:\ProgramData\norca\data`,
			LogDir: `C:\ProgramData\norca\logs`, TLSDir: `C:\ProgramData\norca\config\tls`, CNIBinDir: `C:\Program Files\norca\cni`,
			CNIConfigDir: `C:\ProgramData\norca\cni\config`, AppsDir: `C:\norca\apps`,
		},
	}}
}

func TestResolveNodePaths(t *testing.T) {
	tests := []struct {
		name string
		node config.NodeConfig
		want ResolvedPaths
	}{
		{
			name: "linux defaults",
			node: config.NodeConfig{Platform: "linux"},
			want: ResolvedPaths{
				Platform: "linux", BinDir: "/usr/local/bin", ConfigDir: "/etc/norca.d", DataDir: "/var/lib/norca",
				LogDir: "/var/log/norca", TLSDir: "/etc/norca.d/tls", CNIBinDir: "/opt/cni/bin", CNIConfigDir: "/opt/cni/config",
				AppsDir: "/opt/norca/apps", AppsBinDir: "/opt/norca/apps/bin", AppsWorkDir: "/opt/norca/apps/work",
				AppsConfigDir: "/opt/norca/apps/config", AppsDataDir: "/opt/norca/apps/data",
			},
		},
		{
			// The Windows paths go into norca.hcl: they must not depend on the
			// system the deployer runs on.
			name: "windows defaults on any operator system",
			node: config.NodeConfig{Platform: "Windows"},
			want: ResolvedPaths{
				Platform: "Windows", BinDir: `C:\Program Files\norca\bin`, ConfigDir: `C:\ProgramData\norca\config`,
				DataDir: `C:\ProgramData\norca\data`, LogDir: `C:\ProgramData\norca\logs`, TLSDir: `C:\ProgramData\norca\config\tls`,
				CNIBinDir: `C:\Program Files\norca\cni`, CNIConfigDir: `C:\ProgramData\norca\cni\config`,
				AppsDir: `C:\norca\apps`, AppsBinDir: `C:\norca\apps\bin`, AppsWorkDir: `C:\norca\apps\work`,
				AppsConfigDir: `C:\norca\apps\config`, AppsDataDir: `C:\norca\apps\data`,
			},
		},
		{
			name: "windows apps dir with a trailing separator",
			node: config.NodeConfig{Platform: "windows", PathOverrides: &config.PathConfig{AppsDir: `D:\apps\`}},
			want: ResolvedPaths{
				Platform: "windows", BinDir: `C:\Program Files\norca\bin`, ConfigDir: `C:\ProgramData\norca\config`,
				DataDir: `C:\ProgramData\norca\data`, LogDir: `C:\ProgramData\norca\logs`, TLSDir: `C:\ProgramData\norca\config\tls`,
				CNIBinDir: `C:\Program Files\norca\cni`, CNIConfigDir: `C:\ProgramData\norca\cni\config`,
				AppsDir: `D:\apps\`, AppsBinDir: `D:\apps\bin`, AppsWorkDir: `D:\apps\work`,
				AppsConfigDir: `D:\apps\config`, AppsDataDir: `D:\apps\data`,
			},
		},
		{
			name: "node overrides",
			node: config.NodeConfig{Platform: "linux", PathOverrides: &config.PathConfig{
				BinDir: "/opt/bin", ConfigDir: "/etc/n", DataDir: "/data", LogDir: "/logs", TLSDir: "/etc/n/tls",
				CNIBinDir: "/cni/bin", CNIConfigDir: "/cni/conf", AppsDir: "/apps",
			}},
			want: ResolvedPaths{
				Platform: "linux", BinDir: "/opt/bin", ConfigDir: "/etc/n", DataDir: "/data", LogDir: "/logs",
				TLSDir: "/etc/n/tls", CNIBinDir: "/cni/bin", CNIConfigDir: "/cni/conf", AppsDir: "/apps",
				AppsBinDir: "/apps/bin", AppsWorkDir: "/apps/work", AppsConfigDir: "/apps/config", AppsDataDir: "/apps/data",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := tt.node
			if got := ResolveNodePaths(&node, testPlan()); *got != tt.want {
				t.Fatalf("ResolveNodePaths =\n%+v\nwant\n%+v", *got, tt.want)
			}
		})
	}
}

func TestGenerateHostVolumeBlocks(t *testing.T) {
	rp := ResolveNodePaths(&config.NodeConfig{Platform: "windows"}, testPlan())

	if got := rp.GenerateHostVolumeBlocks(nil); got != "" {
		t.Fatalf("blocks without client settings: %q", got)
	}

	got := rp.GenerateHostVolumeBlocks(&config.ClientSettings{
		NativeAppVolumes:  &config.NativeAppVolumes{EnableDefaults: true},
		CustomHostVolumes: []config.HostVolumeConfig{{Name: "certs", Path: `D:\certs`, ReadOnly: true}},
	})
	for _, want := range []string{
		`host_volume "native-apps-bin" {` + "\n" + `    path      = "C:\\norca\\apps\\bin"`,
		`host_volume "native-apps-config" {` + "\n" + `    path      = "C:\\norca\\apps\\config"` + "\n    read_only = true",
		`host_volume "certs" {` + "\n" + `    path      = "D:\\certs"` + "\n    read_only = true",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}

	// Without enable_defaults only the custom volumes.
	got = rp.GenerateHostVolumeBlocks(&config.ClientSettings{
		CustomHostVolumes: []config.HostVolumeConfig{{Name: "data", Path: `D:\data`}},
	})
	if strings.Contains(got, "native-apps") || !strings.Contains(got, `host_volume "data"`) {
		t.Fatalf("blocks:\n%s", got)
	}
}
