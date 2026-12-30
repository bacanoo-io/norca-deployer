// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestPlanWriter_Texts(t *testing.T) {
	meta := map[string]string{}
	for i, s := range []string{`a"b\c`, "two\nlines\r\n\tand a tab", "${attr.x} and $${y}", "${ open", "%{if x}", "100%", "$5", "${var.x}", "${ var . x }", "$${var.x}",
		"árvíz \u00a0 \u2028 \U0001F600", "\x01\x1f\x7f", "#no comment // here", "<<EOT", " x ", ""} {
		meta["k"+string(rune('a'+i))] = s
	}
	yes, no := true, false
	docker := &config.DockerDriverOptions{AllowPrivileged: &yes, AllowCaps: config.CapabilityList{}}
	want := &config.ClientSettings{Meta: meta, Drivers: []string{"docker", "exec"}, DriverOptions: &config.DriverOptions{Docker: docker},
		Extra: "x = \"${attr.y}\"\n\nb {\n  c = 1\n}"}
	in := config.DeploymentPlan{
		Release: config.ReleaseConfig{Version: "v1.2.3"},
		CNI:     &config.CNIConfig{Install: &no},
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "s1", Connection: config.ConnectionConfig{Mode: "ssh", SSHAgent: true}}},
			Clients: []config.NodeConfig{
				{Host: "10.0.0.2", Hostname: "c1", Connection: config.ConnectionConfig{Mode: "ssh", SSHAgent: true, SSHPort: 2222}, ClientSettings: want},
				{Host: "10.0.0.3", Hostname: "c2", Connection: config.ConnectionConfig{Mode: "ssh", SSHAgent: true}},
			},
		},
	}
	blocks := &planWriter{extraBlocks: true}
	blocks.body(reflect.ValueOf(in), "")
	if !strings.Contains(blocks.String(), "\"${attr.y}\"\n\n        b {\n") {
		t.Errorf("the block is not as the text:\n%s", blocks.String())
	}
	for _, w := range []*planWriter{{}, blocks} {
		w.text.Reset()
		w.body(reflect.ValueOf(in), "")
		file := filepath.Join(t.TempDir(), "cluster.hcl")
		writeFile(t, file, w.String())
		got, err := config.LoadFromFile(file)
		if err != nil {
			t.Fatalf("%v\n%s", err, w.String())
		}
		sameTexts(t, got, want)
	}
}

func sameTexts(t *testing.T, got *config.DeploymentPlan, want *config.ClientSettings) {
	t.Helper()
	if len(got.Inventory.Clients) != 2 || got.Inventory.Clients[0].Connection.SSHPort != 2222 || *got.CNI.Install {
		t.Fatalf("%+v", got.Inventory)
	}
	cs := got.Inventory.Clients[0].ClientSettings
	for k, v := range want.Meta {
		if cs.Meta[k] != v {
			t.Errorf("%q: got %q, want %q", k, cs.Meta[k], v)
		}
	}
	if !maps.Equal(cs.Meta, want.Meta) || !slices.Equal(cs.Drivers, want.Drivers) || strings.TrimSpace(cs.Extra) != want.Extra || cs.DriverOptions.Docker.AllowCaps == nil || !*cs.DriverOptions.Docker.AllowPrivileged {
		t.Errorf("%+v", cs)
	}
}

// Each key of a plan is in its file, with its value.
func TestPlanWriter_EveryKey(t *testing.T) {
	p := fullPlan(t)
	for _, n := range []config.NodeConfig{p.Inventory.Masters[0], p.Inventory.Clients[0]} {
		n.ClientSettings.Drivers = []string{"docker"} // one in each list
	}
	p.Storage = p.Storage[1:]
	p.Backup.Destinations = p.Backup.Destinations[:1]
	w := &planWriter{}
	w.body(reflect.ValueOf(p).Elem(), "")
	var raw map[string]any
	if err := hcl.Decode(&raw, w.String()); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	var walk func(v any, at string)
	walk = func(v any, at string) {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				walk(e, at+"."+k)
			}
		case []map[string]any:
			for _, e := range v {
				walk(e, at)
			}
		case []any:
			for _, e := range v {
				walk(e, at)
			}
		default:
			got[strings.TrimPrefix(at, ".")] = fmt.Sprint(v)
		}
	}
	walk(raw, "")
	want := map[string]string{}
	for k, v := range planValues(p) {
		want[strings.NewReplacer("[0]", "", "destinations", "destination", "{", ".", "}", "", "..", ".").Replace(k)] = strings.Trim(v, "[]")
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d values, want %d", len(got), len(want))
	}
}

// Several destinations are repeated blocks, and come back in their order.
func TestPlanWriter_Destinations(t *testing.T) {
	want := &config.BackupConfig{
		Enabled: true, Interval: "1h",
		Destinations: []config.BackupDestinationConfig{
			{Name: "far", Type: "s3", Bucket: "bkt", Region: "eu-1", Prune: new(false)},
			{Name: "nas", Type: "directory", Path: "/mnt"},
		},
		Encryption: config.BackupEncryptionConfig{Recipients: []string{"age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}},
		Retention:  &config.BackupRetentionConfig{MinKeep: new(0)},
	}
	w := &planWriter{}
	w.body(reflect.ValueOf(&config.DeploymentPlan{
		Backup: want, Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "10.0.0.1"}}},
	}).Elem(), "")
	p, err := config.Parse([]byte(w.String()), config.FormatHCL, t.TempDir())
	if err != nil {
		t.Fatalf("%v\n%s", err, w)
	}
	if !reflect.DeepEqual(p.Backup, want) || strings.Count(w.String(), "destination {") != 2 {
		t.Errorf("got %+v of\n%s", p.Backup, w)
	}
}
