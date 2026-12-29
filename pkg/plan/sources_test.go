// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The files that a plan was made of are the plan and those of its region in the inventory
// directory. A change of one is found, and is over when it is taken back.
func TestSourceChanged(t *testing.T) {
	files := map[string]string{
		"plan/prod.yaml":           "metadata: {name: p, region: eu}\nrelease: {version: v0.2.0}\ninventory: {dir: ../inventory}\n",
		"plan/script.sh":           "true\n",
		"plan/.norca-deployer/x":   "state",
		"plan/certs/norca-ca.pem":  "certificate",
		"inventory/defaults.yaml":  "node: {arch: amd64}\n",
		"inventory/eu/servers.yml": "masters: [{host: 10.0.0.1, hostname: s1}]\n",
		"inventory/eu/notes.txt":   "text",
		"inventory/us/servers.yml": "masters: [{host: 10.1.0.1, hostname: s1}]\n",
	}
	for _, tt := range []struct {
		name, file, text string // text "" takes the file away
		want             bool
	}{
		{"the plan", "plan/prod.yaml", files["plan/prod.yaml"] + "tuning: {apply_firewall_rules: true}\n", true},
		{"a comment in the plan", "plan/prod.yaml", files["plan/prod.yaml"] + "# x\n", true},
		{"a plan that cannot be parsed", "plan/prod.yaml", "{", true},
		{"the plan is gone", "plan/prod.yaml", "", true},
		{"the nodes", "inventory/eu/servers.yml", "masters: [{host: 10.0.0.2, hostname: s1}]\n", true},
		{"a file of nodes is gone", "inventory/eu/servers.yml", "", true},
		{"one more file of nodes", "inventory/eu/clients.yml", "clients: [{host: 10.0.0.3, hostname: c1}]\n", true},
		{"the defaults", "inventory/defaults.yaml", "node: {arch: arm64}\n", true},
		{"the defaults of the region", "inventory/eu/defaults.yaml", "node: {arch: amd64}\n", true},
		{"another region", "inventory/us/servers.yml", "masters: []\n", false},
		{"a file that no plan reads", "inventory/eu/notes.txt", "other", false},
		{"a script", "plan/script.sh", "false\n", false},
		{"the state", "plan/.norca-deployer/x", "other", false},
		{"a certificate", "plan/certs/norca-ca.pem", "other", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeFiles(t, files)
			write := func(name, text string) {
				t.Helper()
				path := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			p, err := LoadFromFile(filepath.Join(dir, "plan", "prod.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			expect := func(when string, want bool) {
				t.Helper()
				if got, err := p.SourceChanged(); err != nil || got != want {
					t.Errorf("%s: changed %t, %v", when, got, err)
				}
			}
			expect("at the start", false)
			if tt.text == "" {
				if err := os.Remove(filepath.Join(dir, filepath.FromSlash(tt.file))); err != nil {
					t.Fatal(err)
				}
			} else {
				write(tt.file, tt.text)
			}
			expect("after the change", tt.want)
			if old, ok := files[tt.file]; ok {
				write(tt.file, old)
			} else if err := os.Remove(filepath.Join(dir, filepath.FromSlash(tt.file))); err != nil {
				t.Fatal(err)
			}
			expect("after it was taken back", false)
		})
	}
}

// A directory of the inventory that is gone is a change. One that is there and cannot be read
// is an error: "not changed" would have the daemon go on with the old plan.
func TestSourceChanged_Directory(t *testing.T) {
	for _, tt := range []struct{ name, dir string }{{"the directory", "inventory"}, {"that of the region", "inventory/eu"}} {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeFiles(t, map[string]string{
				"prod.yaml":                 "metadata: {name: p, region: eu}\nrelease: {version: v0.2.0}\ninventory: {dir: inventory}\n",
				"inventory/eu/servers.yaml": "masters: [{host: 10.0.0.1, hostname: s1}]\n",
			})
			p, err := LoadFromFile(filepath.Join(dir, "prod.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			at := filepath.Join(dir, filepath.FromSlash(tt.dir))
			if err := os.RemoveAll(at); err != nil {
				t.Fatal(err)
			}
			if changed, err := p.SourceChanged(); !changed || err != nil {
				t.Errorf("gone: changed %t, %v", changed, err)
			}
			// A file in its place is gone too on some systems, and an error on others.
			if err := os.WriteFile(at, []byte("a file"), 0o600); err != nil {
				t.Fatal(err)
			}
			if changed, err := p.SourceChanged(); !changed && err == nil {
				t.Error("a file in its place: not changed")
			}
			p.Inventory.Dir = "inventory\x00" // no system reads it
			if changed, err := p.SourceChanged(); changed || err == nil || !strings.HasPrefix(err.Error(), "inventory: ") {
				t.Errorf("not to be read: changed %t, %v", changed, err)
			}
		})
	}
}

// A file that is there and cannot be read is no change that anybody knows of, and a plan
// that comes from memory has no file.
func TestSourceChanged_Unknown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "prod.yaml")
	const text = "metadata: {name: p, region: eu}\nrelease: {version: v0.2.0}\ninventory: {masters: [{host: 10.0.0.1, hostname: s1}]}\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil { // reading a directory fails on each system
		t.Fatal(err)
	}
	if _, err := p.SourceChanged(); err == nil || !strings.Contains(err.Error(), "prod.yaml") {
		t.Errorf("error %v", err)
	}

	p, err = Parse([]byte(text), FormatYAML, dir)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := p.SourceChanged(); changed || err != nil {
		t.Errorf("from memory: %t, %v", changed, err)
	}
}
