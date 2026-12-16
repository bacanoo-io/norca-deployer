// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"strings"
	"testing"
	"testing/fstest"
)

// The name of an object and the label of its block follow the rules of
// Rigger, which plans it: a validated tree no plan refuses for them
// (doc/errors.md 4.8). A kind without a label has none to check.
func TestLoad_ObjectNames(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, path, data, want string
	}{
		{"a name in capitals with dots", "cluster/acl/Team.Ops.acl.hcl", `policy "Team.Ops" {}`, `"Team.Ops"`},
		{"a name of 64 characters", "cluster/acl/" + strings.Repeat("a", 64) + ".acl.hcl", "", "at most 63"},
		{"another label", "cluster/acl/x.acl.hcl", `policy "other" {}`, `labelled "other"`},
		{"another job id", "namespaces/apps/jobs/api.norca.hcl", "job \"web\" {\n  namespace = \"apps\"\n}\n", `labelled "web"`},
		{"an unlabelled kind", "cluster/operator/default.scheduler.hcl", "scheduler_config {}\n", ""},
		{"a label that matches", "cluster/acl/ops_team.acl.hcl", `policy "ops_team" {}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := sampleTree()
			fsys[tt.path] = &fstest.MapFile{Data: []byte(tt.data)}

			_, err := Load(fsys)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("Load: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("Load error %v, want one with %q", err, tt.want)
			}
		})
	}
}
