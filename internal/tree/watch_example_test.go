// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hashicorp/hcl"
)

// The example of tree watch: its startup configuration loads with one tree
// binding and the watcher's own job, and the job and the policy of the
// watcher are valid HCL.
func TestExampleWatch(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..", "examples", "tree", "watch")

	cfg, _, err := LoadConfig(filepath.Join(root, "norca-tree.hcl"), "")
	if err != nil {
		t.Fatal(err)
	}

	b := cfg.Watch.Binding()
	if b.Name != "platform" || !b.IsTree() || b.Webhook == nil || b.Verify == nil || len(cfg.Watch.Notifications) != 1 {
		t.Fatalf("binding %+v", b)
	}

	if s := cfg.Watch.SelfJob(); s.String() != "platform/norca-platform" {
		t.Fatalf("self %v", s)
	}

	for _, name := range []string{"norca-platform.norca.hcl", "tree-watch.acl.hcl"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}

		var v map[string]any
		if err := hcl.Decode(&v, string(data)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
