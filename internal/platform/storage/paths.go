// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"fmt"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// ResolvedPaths represents the evaluated paths for a specific node and platform.
type ResolvedPaths struct {
	Platform     string
	BinDir       string
	ConfigDir    string
	DataDir      string
	LogDir       string
	TLSDir       string
	CNIBinDir    string
	CNIConfigDir string
	AppsDir      string
	ProgramsDir  string

	// Native application volume paths
	AppsBinDir    string
	AppsWorkDir   string
	AppsConfigDir string
	AppsDataDir   string
}

// ResolveNodePaths calculates concrete filesystem paths for a given node.
func ResolveNodePaths(node *config.NodeConfig, plan *config.DeploymentPlan) *ResolvedPaths {
	isWin := strings.ToLower(node.Platform) == "windows"

	c := plan.PathsOf(node)
	rp := &ResolvedPaths{
		Platform:     node.Platform,
		BinDir:       c.BinDir,
		ConfigDir:    c.ConfigDir,
		DataDir:      c.DataDir,
		LogDir:       c.LogDir,
		TLSDir:       c.TLSDir,
		CNIBinDir:    c.CNIBinDir,
		CNIConfigDir: c.CNIConfigDir,
		AppsDir:      c.AppsDir,
		ProgramsDir:  c.ProgramsDir,
	}

	// Build native application subdirectories
	if isWin {
		rp.AppsBinDir = windowsJoin(rp.AppsDir, "bin")
		rp.AppsWorkDir = windowsJoin(rp.AppsDir, "work")
		rp.AppsConfigDir = windowsJoin(rp.AppsDir, "config")
		rp.AppsDataDir = windowsJoin(rp.AppsDir, "data")
	} else {
		rp.AppsBinDir = rp.AppsDir + "/bin"
		rp.AppsWorkDir = rp.AppsDir + "/work"
		rp.AppsConfigDir = rp.AppsDir + "/config"
		rp.AppsDataDir = rp.AppsDir + "/data"
	}

	return rp
}

// windowsJoin joins a path of a Windows node with a name. The separator is
// the one of Windows whatever system the deployer runs on (filepath.Join
// would use "/" on Linux and macOS): the paths go into norca.hcl, and the
// same plan must give the same file from any operator system.
func windowsJoin(dir, name string) string {
	return strings.TrimRight(dir, `\/`) + `\` + name
}

// GenerateHostVolumeBlocks produces HCL host_volume blocks for norca.hcl.
func (rp *ResolvedPaths) GenerateHostVolumeBlocks(client *config.ClientSettings) string {
	var sb strings.Builder

	// 1. Native application predefined volumes
	if client != nil && client.NativeAppVolumes != nil && client.NativeAppVolumes.EnableDefaults {
		sb.WriteString(fmt.Sprintf(`
  host_volume "native-apps-bin" {
    path      = %q
    read_only = false
  }

  host_volume "native-apps-work" {
    path      = %q
    read_only = false
  }

  host_volume "native-apps-config" {
    path      = %q
    read_only = true
  }

  host_volume "native-apps-data" {
    path      = %q
    read_only = false
  }
`, rp.AppsBinDir, rp.AppsWorkDir, rp.AppsConfigDir, rp.AppsDataDir))
	}

	// 2. Custom host volume definitions
	if client != nil {
		for _, hv := range client.CustomHostVolumes {
			sb.WriteString(fmt.Sprintf(`
  host_volume %q {
    path      = %q
    read_only = %t
  }
`, hv.Name, hv.Path, hv.ReadOnly))
		}
	}

	return sb.String()
}
