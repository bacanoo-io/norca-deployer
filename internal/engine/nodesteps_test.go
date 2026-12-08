// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A new norca binary on a Windows node is staged as norca.exe.new (a
// running .exe cannot be replaced) and needs the restart that swaps it in:
// the node is changed although norca.exe itself is not.
func TestWindowsBinaryNeedsTheRestart(t *testing.T) {
	plan := loadPlan(t, `
metadata: {name: prod, region: eu}
`+officialRelease+`
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
  clients:
    - host: 10.0.0.9
      hostname: w1
      platform: windows
`)
	equivArtifacts(t, plan)
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}}
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
	tg := r.targets(plan.Inventory.Clients, false)[0]

	for run := 1; run <= 2; run++ {
		h.fresh = run == 1
		node := &target{node: tg.node, paths: tg.paths}
		if err := r.prepareNode(node); err != nil {
			t.Fatal(err)
		}
		if !node.changed {
			t.Fatalf("run %d: the staged binary does not restart the agent", run)
		}
	}
	if _, ok := h.files[tg.paths.BinDir+`\norca.exe`+connector.PendingSuffix]; !ok {
		t.Fatalf("no staged binary: %v", h.files)
	}
}

// In a cluster of Linux and Windows nodes, each node runs the scripts of
// its platform: the powershell script on the Windows client, the bash
// script on the Linux server.
func TestScriptsOfEachPlatform(t *testing.T) {
	plan := loadPlan(t, `
metadata: {name: prod, region: eu}
`+officialRelease+`
scripts:
  - {name: lin, phase: pre_install, interpreter: bash, inline: "echo lin"}
  - {name: win, phase: pre_install, interpreter: powershell, inline: "Write-Output win"}
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
  clients:
    - host: 10.0.0.9
      hostname: w1
      platform: windows
`)
	equivArtifacts(t, plan)
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	for _, tt := range []struct {
		name     string
		tg       *target
		ran, not string
	}{
		{"windows client", r.targets(plan.Inventory.Clients, false)[0], `C:\ProgramData\norca-deployer\scripts\win.ps1`, "/var/lib/norca-deployer/scripts/lin.sh"},
		{"linux server", r.targets(plan.Inventory.Masters, true)[0], "/var/lib/norca-deployer/scripts/lin.sh", `C:\ProgramData\norca-deployer\scripts\win.ps1`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, fresh: true, probe: debianProbe}
			r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
			if err := r.prepareNode(&target{node: tt.tg.node, paths: tt.tg.paths, isMaster: tt.tg.isMaster}); err != nil {
				t.Fatal(err)
			}
			if _, ok := h.files[tt.ran]; !ok {
				t.Errorf("%s not uploaded", tt.ran)
			}
			if _, ok := h.files[tt.not]; ok {
				t.Errorf("%s uploaded to the wrong platform", tt.not)
			}
		})
	}
}

// runStep runs a POSIX script of a step with the helpers of the executor,
// with dir first on PATH, and reports whether it exited 0.
func runStep(t *testing.T, s step.Step, script, path string) bool {
	t.Helper()
	full := "set -eu\nlog() { :; }\nwarn() { :; }\ndie() { echo \"$*\" >&2; exit 1; }\n" + s.Functions + "\n" + script + "\n"
	cmd := exec.Command("sh", "-c", full)
	cmd.Env = append(os.Environ(), "PATH="+path+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			t.Logf("sh: %s", out)
			return false
		}
		t.Fatal(err)
	}
	return true
}

// release.source host-package on a node that ran the downloaded binary
// before: that binary at bin_dir/norca no longer satisfies the step, which
// links bin_dir/norca to the file of the package, so that the package's
// updates take effect (doc/errors.md 1.8).
func TestHostPackageBinaryReplacesAnotherBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the step is POSIX sh with symbolic links")
	}
	dir := t.TempDir()
	pkgBin, bin := filepath.Join(dir, "usr", "bin", "norca"), filepath.Join(dir, "usr", "local", "bin", "norca")
	fakeBin := filepath.Join(dir, "fake")
	for p, data := range map[string]string{
		pkgBin: "#!/bin/sh\necho package\n",
		bin:    "#!/bin/sh\necho downloaded\n",
		// The package manager lists the files of the package.
		filepath.Join(fakeBin, "dpkg"): "#!/bin/sh\n[ \"$1\" = -L ] && [ \"$2\" = norca ] || exit 1\necho /usr/bin\necho " + pkgBin + "\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	s := hostPackageBinaryStep(bin, "norca")
	if runStep(t, s, s.Check, fakeBin) {
		t.Fatal("the check took the downloaded binary for the package's")
	}
	if !runStep(t, s, s.Apply, fakeBin) {
		t.Fatal("the apply failed")
	}
	if !runStep(t, s, s.Check, fakeBin) {
		t.Fatal("the check fails after the apply")
	}
	if got, err := filepath.EvalSymlinks(bin); err != nil || got != pkgBin {
		t.Fatalf("%s points to %q (%v), want %s", bin, got, err, pkgBin)
	}
}

// On a node where the bin directory has no norca yet (a fresh node of
// release.source host-package), the check of the step answers "no", as the
// executor runs it (inside if { ... }): it must not end the shell.
func TestHostPackageBinaryCheckOnAFreshNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the step is POSIX sh")
	}
	dir := t.TempDir()
	pkgBin, bin := filepath.Join(dir, "usr", "bin", "norca"), filepath.Join(dir, "usr", "local", "bin", "norca")
	fakeBin := filepath.Join(dir, "fake")
	for p, data := range map[string]string{
		pkgBin:                         "#!/bin/sh\necho package\n",
		filepath.Join(fakeBin, "dpkg"): "#!/bin/sh\n[ \"$1\" = -L ] && [ \"$2\" = norca ] || exit 1\necho " + pkgBin + "\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	s := hostPackageBinaryStep(bin, "norca")
	cmd := exec.Command("sh", "-c", step.CheckCommand(&s))
	cmd.Env = append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "norca-step no") {
		t.Fatalf("the check of a fresh node: %v, %q; want the answer no", err, out)
	}
}
