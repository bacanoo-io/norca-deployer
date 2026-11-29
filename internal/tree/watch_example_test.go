// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/hcl"
)

// The example of tree watch: its startup configuration loads with one tree
// binding and the watcher's own job, the job and the policy of the watcher
// are valid HCL, and the job writes every file under /secrets/ that the
// startup configuration names (the CA, the key of the signers and the chat
// webhook were missing, and the watcher could not have started).
func TestExampleWatch(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..", "examples", "workbook", "watch")

	cfg, _, err := LoadConfig(filepath.Join(root, "norca-workbook.hcl"), "")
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

	for _, name := range []string{"norca-platform.norca.hcl", "workbook-watch.acl.hcl"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}

		var v map[string]any
		if err := hcl.Decode(&v, string(data)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	config, err := os.ReadFile(filepath.Join(root, "norca-workbook.hcl"))
	if err != nil {
		t.Fatal(err)
	}

	job, err := os.ReadFile(filepath.Join(root, "norca-platform.norca.hcl"))
	if err != nil {
		t.Fatal(err)
	}

	named := regexp.MustCompile(`/secrets/([A-Za-z0-9._-]+)`).FindAllStringSubmatch(string(config), -1)
	if len(named) == 0 {
		t.Fatal("the startup configuration names no file under /secrets/")
	}

	for _, m := range named {
		if !strings.Contains(string(job), `destination = "secrets/`+m[1]+`"`) {
			t.Errorf("the job writes no secrets/%s, which the startup configuration names", m[1])
		}
	}
}
