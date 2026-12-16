// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// ${region} in the subpath of a binding is the region of the run, as in an
// entry of values_files: the binding's region, else the servers' (which
// the run reads and passes in).
func TestBindingPath_Region(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, subpath, region, want, wantErr string
	}{
		{name: "the binding's region", subpath: "stacks/regions/${region}", region: "eu", want: "stacks/regions/eu"},
		{name: "the servers' region", subpath: "stacks/regions/${region}", region: "us-east-1", want: "stacks/regions/us-east-1"},
		{name: "twice", subpath: "${region}/workbook/${region}", region: "eu", want: "eu/workbook/eu"},
		{name: "no placeholder", subpath: "stacks/platform", region: "", want: "stacks/platform"},
		{name: "no placeholder and a region", subpath: "stacks/platform", region: "eu", want: "stacks/platform"},
		{name: "another placeholder", subpath: "stacks/${env}", region: "eu", wantErr: "${region} is the only placeholder"},
		{name: "a bare $", subpath: "stacks/$region", region: "eu", wantErr: "${region} is the only placeholder"},
		{name: "no region known", subpath: "stacks/regions/${region}", region: "", wantErr: `names ${region}: the region "" is no region name`},
		{name: "a region that is no region name", subpath: "stacks/regions/${region}", region: "../x", wantErr: "is no region name"},
		{name: "a .. element", subpath: "stacks/../${region}", region: "eu", wantErr: "leaves the repository"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := BindingPath(tt.subpath, tt.region)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("BindingPath(%q, %q) = %q, %v; want an error with %q", tt.subpath, tt.region, got, err, tt.wantErr)
				}

				return
			}

			if err != nil || got != tt.want {
				t.Fatalf("BindingPath(%q, %q) = %q, %v; want %q", tt.subpath, tt.region, got, err, tt.want)
			}
		})
	}
}

// A plan checks the subpath with the binding's region, else a stand-in:
// the servers' region is known only when the binding runs, so a subpath
// that names the region is taken without one.
func TestValidateBinding_SubpathRegion(t *testing.T) {
	t.Parallel()

	binding := func(region, subpath string) *GitOpsBinding {
		return &GitOpsBinding{Name: "platform", Region: region, Tree: &GitOpsTree{},
			Forgejo: &RepoConfig{URL: "https://git.example.com/acme/platform.git", Subpath: subpath}}
	}

	for _, b := range []*GitOpsBinding{binding("", "workbook/regions/${region}"), binding("eu", "workbook/regions/${region}")} {
		if err := ValidateGitOpsBinding(b); err != nil {
			t.Errorf("region %q: %v", b.Region, err)
		}
	}

	for subpath, want := range map[string]string{
		"workbook/regions/${name}": "gitops binding platform: subpath \"workbook/regions/${name}\": ${region} is the only placeholder",
		"workbook/../x":            "gitops binding platform: subpath \"workbook/../x\" leaves the repository",
	} {
		if err := ValidateGitOpsBinding(binding("", subpath)); err == nil || err.Error() != want {
			t.Errorf("subpath %q: %v, want %q", subpath, err, want)
		}
	}
}
