// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const machinePlanYAML = `
metadata: {name: prod, region: eu}
release:
  version: v0.3.0
  download_base_url: https://mirror.example/norca
  checksums_sha256:
    linux_arm64: 1111111111111111111111111111111111111111111111111111111111111111
    linux_arm64_musl: 4444444444444444444444444444444444444444444444444444444444444444
cni:
  download_base_url: https://mirror.example/cni
  checksum_sha256: 2222222222222222222222222222222222222222222222222222222222222222
security: {tls_enabled: true}
node_scaling:
  enabled: true
  machine: {install: image}
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
`

// The script is the whole of stdout, so it can be redirected into a file.
func TestNodeScalingInstallScript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(machinePlanYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execute(t, "node-scaling", "install-script", "-c", path, "--arch", "arm64")
	if code != exitOK || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if !strings.HasPrefix(stdout, "#!/bin/sh\n") || !strings.Contains(stdout, "norca_0.3.0_linux_arm64.tar.gz") ||
		!strings.HasSuffix(stdout, "fi\n") {
		t.Fatalf("stdout is not the script:\n%s", stdout)
	}

	// One release digest for the glibc and the musl archive is refused
	// (the script has a family of each without host_packages).
	scalar := strings.Replace(machinePlanYAML, "  checksums_sha256:\n    linux_arm64: 1111111111111111111111111111111111111111111111111111111111111111\n"+
		"    linux_arm64_musl: 4444444444444444444444444444444444444444444444444444444444444444\n",
		"  checksum_sha256: 1111111111111111111111111111111111111111111111111111111111111111\n", 1)
	scalarPath := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(scalarPath, []byte(scalar), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := execute(t, "node-scaling", "install-script", "-c", scalarPath, "--arch", "arm64"); code != exitError ||
		!strings.Contains(stderr, "release.checksums_sha256") {
		t.Fatalf("one digest for two archives: code=%d stderr=%q", code, stderr)
	}

	if code, _, stderr := execute(t, "node-scaling", "install-script", "-c", path, "--arch", "mips"); code != exitError ||
		!strings.Contains(stderr, "arch") {
		t.Fatalf("a bad arch: code=%d stderr=%q", code, stderr)
	}
	if code, _, _ := execute(t, "node-scaling", "install-script", "extra"); code != exitUsage {
		t.Fatalf("an argument: code=%d", code)
	}
}

// The script has the names of the servers. For one on a network card the address of the last apply
// is in it, as the command connects to nothing.
func TestNodeScalingInstallScript_ServerOnCard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	text := strings.Replace(machinePlanYAML, "node_scaling:\n", "hosts: {servers: true}\nnode_scaling:\n", 1) + "      cluster_interface: wg0\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	const why = "the address of the server s1 is on its network card wg0, and no apply has read it on this machine: run apply first, or set cluster_address"
	if code, stdout, stderr := execute(t, "node-scaling", "install-script", "-c", path, "--arch", "arm64"); code != exitError ||
		stdout != "" || !strings.Contains(stderr, why) {
		t.Errorf("before the first apply: code=%d stderr=%q", code, stderr)
	}

	plan, err := config.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	store := state.New(plan, nil)
	inst, err := store.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	// With a key of network the script has host for the server then, and says so beside it.
	byPrefix := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(byPrefix, []byte(strings.Replace(strings.Replace(text, "      cluster_interface: wg0\n", "", 1),
		"node_scaling:\n", "network: {interface_prefix: wg}\nnode_scaling:\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := execute(t, "node-scaling", "install-script", "-c", byPrefix, "--arch", "arm64"); code != exitOK ||
		!strings.Contains(stdout, "10.0.0.1 s1") || strings.Contains(stdout, "[WARN] hosts") ||
		!strings.Contains(stderr, "[WARN] hosts.servers: no apply has read the address of the server s1 on its network card wg*") {
		t.Errorf("with a key of network: code=%d stderr=%q", code, stderr)
	}

	// A range for all nodes tells where the address is, as cluster_interface does.
	byNetwork := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(byNetwork, []byte(strings.Replace(strings.Replace(text, "      cluster_interface: wg0\n", "", 1),
		"node_scaling:\n", "network: {cluster_network: 10.8.0.0/16}\nnode_scaling:\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := execute(t, "node-scaling", "install-script", "-c", byNetwork, "--arch", "arm64"); code != exitError || stdout != "" ||
		!strings.Contains(stderr, "the address of the server s1 is in the network 10.8.0.0/16, and no apply has read it on this machine: run apply first") {
		t.Errorf("with a range for all nodes: code=%d stderr=%q", code, stderr)
	}

	inst.Record(&plan.Inventory.Masters[0], config.RoleMaster, "v0.3.0", nil)
	inst.Nodes["s1"].ClusterAddress = "10.8.0.1"
	if err := store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := execute(t, "node-scaling", "install-script", "-c", path, "--arch", "arm64"); code != exitOK ||
		!strings.Contains(stdout, "10.8.0.1 s1") || strings.Contains(stdout, "10.0.0.1") {
		t.Errorf("after an apply: code=%d stderr=%q, 10.8.0.1 %t, 10.0.0.1 %t", code, stderr,
			strings.Contains(stdout, "10.8.0.1 s1"), strings.Contains(stdout, "10.0.0.1"))
	}
}
