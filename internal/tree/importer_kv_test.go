// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"
)

// kvAPI is a key space of the built-in KV, a key of it owned by a release.
func kvAPI(t *testing.T) statusAPI {
	t.Helper()

	type entry struct {
		Key   string
		Value []byte
		Flags uint64
	}

	list, err := json.Marshal(struct {
		Namespace, Path, Backend string
		Entries                  []entry
	}{"apps", "cfg/kv", "bus", []entry{
		{Key: "app/config/db.json", Value: []byte("{\"host\": \"db\"}\n")},
		{Key: "app/tmpl", Value: []byte("hello ${name}")},
		{Key: "app/flagged", Value: []byte("on"), Flags: 5},
		{Key: "app/db_password", Value: []byte("hunter2")},
		{Key: "_internal/x", Value: []byte("a")},
		{Key: "folder/", Value: nil},
		{Key: "_bin", Value: []byte{0xff, 0xfe}},
		{Key: "owned/k", Value: []byte("mine")},
		{Key: "bad key", Value: []byte("x")},
	}})
	if err != nil {
		t.Fatal(err)
	}

	return statusAPI{
		"/v1/releases":  `[{"Status":{"resources":[{"type":"kv-entry","namespace":"apps","name":"cfg/kv/owned/k"}]}}]`,
		"/v1/consul-kv": string(list),
	}
}

// The keys of a key space are imported as files of kv/ and entry blocks of
// kv/_kv.hcl, and the workbook loads them back with the same values and
// flags; a key a release owns, a key no workbook key can be and a binary
// value no file or entry holds are left out.
func TestImporter_KV(t *testing.T) {
	t.Parallel()

	im := &Importer{Client: kvAPI(t), Region: "eu-1", Kinds: map[string]bool{KindKVEntry: true}, KVNamespace: "apps", KVPath: "/cfg/kv/"}

	out, err := im.Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	control := squash(string(out.Files[kvControl]))
	for _, want := range []string{`namespace = "apps"`, `path = "cfg/kv"`, `prefix "app/" { mode = "sync" }`,
		`entry "_internal/x" { value = "a" }`, `entry "app/flagged" { value = "on" flags = 5 }`, `entry "folder/" { value = "" }`} {
		if !strings.Contains(control, want) {
			t.Errorf("_kv.hcl has no %q:\n%s", want, control)
		}
	}

	if got := string(out.Files["kv/app/config/db.json"]); got != "{\"host\": \"db\"}\n\n" {
		t.Errorf("db.json %q", got)
	}

	for _, p := range []string{"kv/app/flagged", "kv/owned/k", "kv/_bin", "kv/bad key"} {
		if out.Files[p] != nil {
			t.Errorf("%s is written", p)
		}
	}

	joined := strings.Join(out.Skipped, "\n")
	for _, want := range []string{"kv-entry apps/cfg/kv/owned/k: a release owns it", "kv-entry apps/cfg/kv/bad key: the key has characters",
		"kv-entry apps/cfg/kv/_bin: the key can't be a file"} {
		if !strings.Contains(joined, want) {
			t.Errorf("skipped has no %q: %v", want, out.Skipped)
		}
	}

	if w := strings.Join(out.Warnings, "\n"); !strings.Contains(w, "app/db_password look like secrets") {
		t.Errorf("warnings %v", out.Warnings)
	}

	fsys := fstest.MapFS{"workbook.hcl": {Data: []byte(kvManifest)}}
	for p, data := range out.Files {
		fsys[p] = &fstest.MapFile{Data: data}
	}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatalf("the imported workbook does not load: %v", err)
	}

	got := map[string]KVEntry{}
	for _, e := range tr.KV.Entries {
		got[e.Key] = e
	}

	for key, want := range map[string]string{
		"app/config/db.json": "{\"host\": \"db\"}\n", "app/tmpl": "hello ${name}", "app/flagged": "on",
		"_internal/x": "a", "folder/": "", "app/db_password": "hunter2",
	} {
		if e, ok := got[key]; !ok || string(e.Value) != want {
			t.Errorf("%s loads as %q, want %q", key, e.Value, want)
		}
	}

	if got["app/flagged"].Flags != 5 || len(got) != 6 {
		t.Errorf("entries %+v", got)
	}
}

// Keys are imported only when asked for.
func TestImporter_KVNotByDefault(t *testing.T) {
	t.Parallel()

	out, err := (&Importer{Client: kvAPI(t), Region: "eu-1"}).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	for p := range out.Files {
		if strings.HasPrefix(p, kvDir+"/") {
			t.Fatalf("the default import wrote %s", p)
		}
	}
}
