// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// openPorts is a node with firewalld that opens and closes whole ports.
type openPorts struct{ files, running []string }

func (f *openPorts) answer(cmd string) (string, error, bool) {
	args, ok := strings.CutPrefix(cmd, "firewall-cmd ")
	if !ok {
		return "running\n", nil, strings.HasSuffix(cmd, "firewall-cmd --state")
	}
	list := &f.running
	if rest, ok := strings.CutPrefix(args, "--permanent "); ok {
		args, list = rest, &f.files
	}
	name, port, _ := strings.Cut(args, "=")
	switch name {
	case "--list-ports":
		return strings.Join(*list, " ") + "\n", nil, true
	case "--add-port":
		if !slices.Contains(*list, port) {
			*list = append(*list, port)
		}
	case "--remove-port":
		*list = slices.DeleteFunc(*list, func(p string) bool { return p == port })
	case "--reload":
		f.running = slices.Clone(f.files)
	case "--zone":
		if strings.Contains(args, "--query-") {
			return "no\n", errors.New("exit status 1"), true
		}
	}
	return "", nil, true
}

// A client that is decommissioned and added again keeps its firewall rules, and the
// deployer still knows which of them are its own.
func TestDecommission_FirewalldPortsOfAnAddedNode(t *testing.T) {
	sh := slices.Collect(maps.Values(shelltest.Shells(t)))[0]
	const client = "  clients:\n    - {host: 10.0.0.4, hostname: c1}\n"
	const leaves = "  decommission:\n    - {hostname: c1}\n"
	const extra = `{port: "8080"}, {port: "9000-9010"}`
	const head = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
tuning:
  apply_firewall_rules: true
  firewall: {extra_ports: [EXTRA]}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
`
	for _, purge := range []bool{false, true} {
		c, api := newClusterRead(t, strings.Replace(head, "EXTRA", extra, 1)+client)
		api.applies = true
		api.answers["GET /v1/nodes"] = answer200 + "[]"
		fw := &openPorts{files: []string{"22/tcp", "9100/tcp"}, running: []string{"22/tcp", "9100/tcp"}}
		h := c.hosts["10.0.0.4"]
		h.probe = rhelProbe
		answerFirst(h, fw.answer)
		uninstalled := false
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.HasPrefix(cmd, "# apply: norca service removed\n") {
				h.remove(service.UnitPath)
			}
			if strings.HasPrefix(cmd, "# apply: norca files removed\n") {
				if !strings.Contains(cmd, deployerDirCleanup(nil)) {
					t.Fatalf("the uninstall has another part for the directory of the deployer:\n%s", cmd)
				}
				inShell(t, sh, h, disks.UninstallScript(deployerDirCleanup(nil)))
				uninstalled = true
			}
			return "", nil, false
		})
		next := func(plan string) {
			t.Helper()
			old := c.plan
			file := filepath.Join(old.BaseDir(), "plan.yaml")
			if err := os.WriteFile(file, []byte(plan), 0o600); err != nil {
				t.Fatal(err)
			}
			c.plan = loadPlanFile(t, file)
			c.plan.Release, c.plan.CNI, c.plan.Upgrade = old.Release, old.CNI, old.Upgrade
			c.apply(t)
		}
		with := strings.Replace(head, "EXTRA", extra, 1)
		c.apply(t)
		if want := []string{"22/tcp", "9100/tcp", "8080/tcp", "9000-9010/tcp"}; !containsAll(fw.running, want) {
			t.Fatalf("the first apply: %q, want %q", fw.running, want)
		}
		next(with + strings.Replace(leaves, "c1}", map[bool]string{true: "c1, purge_data: true}", false: "c1}"}[purge], 1))
		if _, ok := h.file(firewall.FirewalldRecord); !uninstalled || !ok || len(h.below(path.Dir(firewall.FirewalldRecord))) != 1 {
			t.Errorf("purge %t: after the uninstall (%t) there is %q", purge, uninstalled, h.below(path.Dir(firewall.FirewalldRecord)))
		}
		if !slices.Contains(fw.running, "8080/tcp") {
			t.Errorf("the uninstall closes ports: %q", fw.running)
		}
		h.fresh = true
		next(with + client)
		next(strings.Replace(head, "EXTRA", "", 1) + client)
		if want := []string{"22/tcp", "9100/tcp"}; !slices.Equal(fw.running, want) {
			t.Errorf("purge %t: open are %q, want %q", purge, fw.running, want)
		}
	}
}

func containsAll(list, want []string) bool {
	return !slices.ContainsFunc(want, func(s string) bool { return !slices.Contains(list, s) })
}

// below are the files of the host in a directory.
func (h *previewHost) below(dir string) (files []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for p := range h.files {
		if strings.HasPrefix(p, dir+"/") {
			files = append(files, p)
		}
	}
	return files
}

// inShell runs a script on the files that the host has below /var/lib/norca-deployer.
func inShell(t *testing.T, shell []string, h *previewHost, script string) {
	t.Helper()
	const dir = "/var/lib/norca-deployer"
	root := t.TempDir()
	local := func(p string) string {
		return filepath.Join(root, "deployer", filepath.FromSlash(strings.TrimPrefix(p, dir)))
	}
	files := h.below(dir)
	for _, p := range files {
		data, _ := h.file(p)
		if err := errors.Join(os.MkdirAll(filepath.Dir(local(p)), 0o750), os.WriteFile(local(p), data, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	out, err := shelltest.Run(t, shell, "", strings.ReplaceAll(script, dir, shelltest.Path(root)+"/deployer")+"true")
	if err != nil || out != "" {
		t.Errorf("%v\n%s", err, out)
	}
	for _, p := range files {
		if _, err := os.Stat(local(p)); err != nil {
			h.remove(p)
		}
	}
}
