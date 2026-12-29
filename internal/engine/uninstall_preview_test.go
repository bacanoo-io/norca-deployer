// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// The preview of the uninstall names what the script then removes, and
// nothing after it.
func TestLinuxUninstallPreview(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		root := t.TempDir()
		posix := shelltest.Path(root)
		p := &storage.ResolvedPaths{Platform: "linux", BinDir: posix + "/bin", ConfigDir: posix + "/etc/norca", TLSDir: posix + "/etc/norca/tls",
			DataDir: posix + "/data", LogDir: posix + "/log", AppsDir: posix + "/apps"}
		for _, f := range []string{"bin/norca", "bin/mine", "etc/norca/norca.hcl", "etc/norca/tls/ca.pem", "etc/norca/tls/admission-x.pem", "deployer/record", "data/a", "log/b"} {
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(f)), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, f), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		events := filepath.Join(root, "cgroup/nomad.slice/cgroup.events")
		tasks := func(populated string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(events), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(events, []byte("populated "+populated+"\nfrozen 0\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		containers := filepath.Join(root, "containers")
		if err := os.WriteFile(containers, []byte("c1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		bin := shelltest.Commands(t, map[string]string{
			"docker": `case $1 in ps) cat ` + connector.ShellQuote(shelltest.Path(containers)) + ` ;; rm) : >` + connector.ShellQuote(shelltest.Path(containers)) + ` ;; esac`,
			"awk":    "exit 0", // no mounts
		})
		run := func(script string) string {
			t.Helper()
			script = "log() { printf 'log %s\\n' \"$*\"; }\n" + strings.NewReplacer("/var/lib/norca-deployer", posix+"/deployer", "/sys/fs/cgroup", posix+"/cgroup").Replace(script)
			out, err := shelltest.Run(t, shell, bin, script)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			return out
		}
		want := func(purge bool, lines ...string) {
			t.Helper()
			if got, want := run(linuxUninstallPreview(p, purge, false)), strings.ReplaceAll(strings.Join(lines, ""), "ROOT", posix); got != want {
				t.Errorf("purge %t:\n%s\nwant:\n%s", purge, got, want)
			}
		}
		agent := []string{"log the containers that the agent started are removed\n", "removed ROOT/bin/norca\n", "removed ROOT/etc/norca/norca.hcl\n",
			"removed ROOT/etc/norca/tls/ca.pem\n", "removed ROOT/etc/norca/tls/admission-x.pem\n", "removed ROOT/deployer\n"}
		want(false, agent...)
		want(true, append(agent, "removed ROOT/data\n", "removed ROOT/log\n")...)
		tasks("1")
		want(false, slices.Insert(slices.Clone(agent), 1, "log the tasks of the agent that still run are killed\n")...)
		tasks("0") // as after the kill
		want(false, agent...)
		run(linuxUninstallScript(p, true, ""))
		want(true)
		if _, err := os.Stat(filepath.Join(root, "bin/mine")); err != nil {
			t.Error(err)
		}
	})
	if got := linuxUninstallPreview(&storage.ResolvedPaths{}, false, true); !strings.Contains(got, "log 'what the deployer added for libvirt is removed'") {
		t.Errorf("no word on libvirt:\n%s", got)
	}
}

// The preview of a Windows node looks for each path that the script removes.
func TestWindowsUninstallPreview(t *testing.T) {
	p := &storage.ResolvedPaths{Platform: "windows", BinDir: `C:\n\bin`, ConfigDir: `C:\n\config`, TLSDir: `C:\n\config\tls`, DataDir: `C:\n\data`, LogDir: `C:\n\log`, AppsDir: `C:\n\apps`}
	for _, purge := range []bool{false, true} {
		preview := windowsUninstallPreview(p, purge)
		n := 0
		for part := range strings.SplitSeq(windowsUninstallScript(p, purge), "; ") {
			_, path, ok := strings.Cut(part, "Path ")
			if !ok {
				continue
			}
			n++
			if !strings.Contains(preview, path) {
				t.Errorf("purge %t: %s is not in the preview:\n%s", purge, path, preview)
			}
		}
		if want := map[bool]int{false: 13, true: 16}[purge]; n != want {
			t.Errorf("purge %t: the script removes %d paths, want %d", purge, n, want)
		}
		if strings.Contains(preview, "Remove-Item") {
			t.Errorf("the preview removes: %s", preview)
		}
	}
}
