// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"regexp"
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
		// The configuration goes last: without it an apply after an uninstall that broke off
		// would find nothing of Norca, and leave the rest.
		const config = "removed ROOT/etc/norca/norca.hcl\n"
		agent := []string{"log the containers that the agent started are removed\n", "removed ROOT/bin/norca\n",
			"removed ROOT/etc/norca/tls/ca.pem\n", "removed ROOT/etc/norca/tls/admission-x.pem\n", "removed ROOT/deployer\n", config}
		want(false, agent...)
		want(true, append(slices.Clone(agent[:5]), "removed ROOT/data\n", "removed ROOT/log\n", config)...)
		if script := linuxUninstallScript(p, true, ""); strings.LastIndex(script, "norca.hcl") < strings.LastIndex(script, "rm -rf") {
			t.Errorf("the configuration does not go last:\n%s", script)
		}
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

// The firewall rules stay on the node, and with them the record of those that firewalld
// has. All else in the directory of the deployer goes, and without the record the
// directory too.
func TestLinuxUninstall_FirewalldRecord(t *testing.T) {
	const removed = "removed DIR/libvirt\nremoved DIR/scripts\nremoved DIR/.old\n"
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for _, purge := range []bool{false, true} {
			for record, want := range map[bool][2]string{true: {removed, ".\n./firewalld\n"}, false: {"removed DIR\n", ""}} {
				root := t.TempDir()
				dir := filepath.Join(root, "deployer")
				if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o750); err != nil {
					t.Fatal(err)
				}
				files := []string{"scripts/a.sh", "libvirt", ".old"}
				if record {
					files = append(files, "firewalld")
				}
				for _, f := range files {
					if err := os.WriteFile(filepath.Join(dir, f), []byte("port 8080/tcp\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				posix := shelltest.Path(root)
				p := &storage.ResolvedPaths{Platform: "linux", BinDir: posix + "/bin", ConfigDir: posix + "/etc", TLSDir: posix + "/etc/tls",
					DataDir: posix + "/data", LogDir: posix + "/log", AppsDir: posix + "/apps"}
				bin := shelltest.Commands(t, map[string]string{"docker": "exit 0", "awk": "exit 0"})
				run := func(script string) string {
					t.Helper()
					out, err := shelltest.Run(t, shell, bin, strings.NewReplacer("/var/lib/norca-deployer", posix+"/deployer", "/sys/fs/cgroup", posix+"/cgroup").Replace(script))
					if err != nil {
						t.Fatalf("%v\n%s", err, out)
					}
					return out
				}
				if got := run(linuxUninstallPreview(p, purge, false)); got != strings.ReplaceAll(want[0], "DIR", posix+"/deployer") {
					t.Errorf("purge %t, record %t: the preview has\n%s", purge, record, got)
				}
				if out := run(linuxUninstallScript(p, purge, "")); out != "" {
					t.Errorf("the script prints %q", out)
				}
				if got := run("cd " + posix + "/deployer 2>/dev/null && find . | sort; true"); got != want[1] {
					t.Errorf("purge %t, record %t: left are\n%s", purge, record, got)
				}
			}
		}
	})
}

// The preview of a Windows node looks for each path that the script removes.
func TestWindowsUninstallPreview(t *testing.T) {
	p := &storage.ResolvedPaths{Platform: "windows", BinDir: `C:\n\bin`, ConfigDir: `C:\n\config`, TLSDir: `C:\n\config\tls`, DataDir: `C:\n\data`, LogDir: `C:\n\log`, AppsDir: `C:\n\apps`}
	for _, purge := range []bool{false, true} {
		preview := windowsUninstallPreview(p, purge)
		n := 0
		for _, m := range regexp.MustCompile(`'C:[^']*'`).FindAllString(windowsUninstallScript(p, purge), -1) {
			n++
			if !strings.Contains(preview, m) {
				t.Errorf("purge %t: %s is not in the preview:\n%s", purge, m, preview)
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
