// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"strings"
	"testing"
	"testing/fstest"
)

// kvManifest is the manifest of the trees of the KV tests.
const kvManifest = `workbook {
  name    = "kv"
  version = "norca.io/workbook/v1alpha1"
}
`

// kvTree is a tree with the files given, below kv/ or not.
func kvTree(files map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{"workbook.hcl": {Data: []byte(kvManifest)}}
	for p, data := range files {
		fsys[p] = &fstest.MapFile{Data: []byte(data)}
	}

	return fsys
}

// The keys of kv/ are read with their key space, their prefixes and modes,
// a final newline trimmed, inline entries and encrypted values.
func TestLoad_KV(t *testing.T) {
	t.Parallel()

	tr, err := Load(kvTree(map[string]string{
		"kv/_kv.hcl": `
namespace = "apps"
path      = "/cfg~1/kv/"
backend   = "variables"

prefix "app/" {}

prefix "app/flags/" {
  mode = "create-only"
}

entry "app/flags/dark-mode" {
  value = "false"
  flags = 3
}
`,
		"kv/app/config/db.json":   "{\"host\": \"db\"}\n",
		"kv/app/config/raw":       "two\n\n",
		"kv/app/config/api-token": "!enc:v1:aes-gcm:AAAA\n",
	}))
	if err != nil {
		t.Fatal(err)
	}

	kv := tr.KV
	if kv == nil || kv.Namespace != "apps" || kv.Path != "cfg~1/kv" || kv.Backend != "variables" {
		t.Fatalf("key space %+v", kv)
	}

	got := map[string]KVEntry{}
	for _, e := range kv.Entries {
		got[e.Key] = e
	}

	if e := got["app/config/db.json"]; string(e.Value) != `{"host": "db"}` || e.CreateOnly || e.Encrypted {
		t.Errorf("db.json %+v", e)
	}

	if e := got["app/config/raw"]; string(e.Value) != "two\n" {
		t.Errorf("only one final newline is trimmed: %q", e.Value)
	}

	if e := got["app/flags/dark-mode"]; string(e.Value) != "false" || e.Flags != 3 || !e.CreateOnly {
		t.Errorf("the entry of the longest prefix %+v", e)
	}

	if e := got["app/config/api-token"]; !e.Encrypted {
		t.Errorf("an encrypted value is not marked %+v", e)
	}

	for _, w := range tr.Warnings {
		if strings.Contains(w, "api-token") {
			t.Errorf("an encrypted value is warned about: %s", w)
		}
	}
}

// The defaults of the key space are those of the clients' kv block; a key
// that looks like a secret in plain text is warned about; a newline stays
// without trim_trailing_newline.
func TestLoad_KVDefaults(t *testing.T) {
	t.Parallel()

	tr, err := Load(kvTree(map[string]string{
		"kv/_kv.hcl":          "trim_trailing_newline = false\nprefix \"db/\" {}\n",
		"kv/db/password":      "hunter2\n",
		"cluster/a.quota.hcl": "quota \"a\" {}\n",
	}))
	if err != nil {
		t.Fatal(err)
	}

	if kv := tr.KV; kv.Namespace != "default" || kv.Path != "consul/kv" || kv.Backend != "auto" ||
		len(kv.Entries) != 1 || string(kv.Entries[0].Value) != "hunter2\n" {
		t.Fatalf("KV %+v", kv)
	}

	if len(tr.Warnings) != 1 || !strings.Contains(tr.Warnings[0], "db/password looks like a secret") {
		t.Errorf("warnings %v", tr.Warnings)
	}
}

func TestLoad_KVRefused(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", kvMaxValueVariables+1)

	tests := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{name: "a key under no prefix", files: map[string]string{"kv/_kv.hcl": `prefix "app/" {}`, "kv/other/x": "1"},
			want: "the key other/x is under no prefix of kv/_kv.hcl"},
		{name: "an external backend", files: map[string]string{"kv/_kv.hcl": "backend = \"nats\"\nprefix \"a/\" {}"},
			want: `backend "nats": auto, bus or variables`},
		{name: "a mode", files: map[string]string{"kv/_kv.hcl": "prefix \"a/\" {\n  mode = \"prune\"\n}"},
			want: `mode "prune": sync or create-only`},
		{name: "an entry that is a file too", files: map[string]string{
			"kv/_kv.hcl": "prefix \"a/\" {}\nentry \"a/x\" {\n  value = \"1\"\n}", "kv/a/x": "2",
		}, want: `entry "a/x" is also kv/a/x`},
		{name: "a value too large for variables", files: map[string]string{
			"kv/_kv.hcl": "backend = \"variables\"\nprefix \"a/\" {}", "kv/a/x": big,
		}, want: "the variables backend takes at most 65536"},
		{name: "flags on bus", files: map[string]string{
			"kv/_kv.hcl": "backend = \"bus\"\nprefix \"a/\" {}\nentry \"a/x\" {\n  flags = 1\n}",
		}, want: "the bus backend does not keep"},
		{name: "a key with a leading slash", files: map[string]string{
			"kv/_kv.hcl": "prefix \"a/\" {}\nentry \"/a/x\" {\n  value = \"1\"\n}",
		}, want: "no leading /"},
		{name: "a key with a space", files: map[string]string{
			"kv/_kv.hcl": "prefix \"a/\" {}\nentry \"a/x y\" {\n  value = \"1\"\n}",
		}, want: `the key "a/x y"`},
		{name: "an unknown key of _kv.hcl", files: map[string]string{"kv/_kv.hcl": "prefixes = []"},
			want: "kv/_kv.hcl"},
		{name: "a path with a dot", files: map[string]string{"kv/_kv.hcl": "path = \"cfg.kv\"\nprefix \"a/\" {}"},
			want: `path "cfg.kv": the path of the kv block of consul_compat`},
		{name: "a path of 65 characters", files: map[string]string{"kv/_kv.hcl": "path = \"" + strings.Repeat("p", 65) + "\"\nprefix \"a/\" {}"},
			want: "the path of the kv block of consul_compat"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(kvTree(tt.files))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// A value of 64 KiB and one byte is too large for variables, not for auto
// (the servers resolve the backend, and their plan checks it).
func TestLoad_KVAutoLimit(t *testing.T) {
	t.Parallel()

	tr, err := Load(kvTree(map[string]string{
		"kv/_kv.hcl": `prefix "a/" {}`,
		"kv/a/x":     strings.Repeat("x", kvMaxValueVariables+1),
	}))
	if err != nil || len(tr.KV.Entries) != 1 {
		t.Fatalf("err %v KV %+v", err, tr.KV)
	}

	_, err = Load(kvTree(map[string]string{
		"kv/_kv.hcl": `prefix "a/" {}`,
		"kv/a/x":     strings.Repeat("x", kvMaxValueBus+1),
	}))
	if err == nil || !strings.Contains(err.Error(), "the auto backend takes at most 524288") {
		t.Fatalf("err = %v", err)
	}
}
