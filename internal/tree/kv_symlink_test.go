// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// kv/_kv.hcl is read although its name starts with _: a symbolic link
// there is refused as everywhere else in the workbook, not followed out of
// it (doc/errors.md 4.12).
func TestLoad_KVControlLink(t *testing.T) {
	t.Parallel()

	fsys := kvTree(map[string]string{"kv/app/x": "1", "outside.hcl": "namespace = \"apps\"\n\nprefix \"app/\" {}\n"})
	fsys["kv/_kv.hcl"] = &fstest.MapFile{Data: []byte("../outside.hcl"), Mode: fs.ModeSymlink}

	_, err := Load(fsys)
	if err == nil || !strings.Contains(err.Error(), "kv/_kv.hcl: a symbolic link") {
		t.Fatalf("Load error %v", err)
	}
}
