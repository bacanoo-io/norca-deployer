// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestRange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		rng     string
		version string
		want    bool
	}{
		{rng: ">=0.3.0 <0.5.0", version: "0.3.0", want: true},
		{rng: ">=0.3.0 <0.5.0", version: "0.4.9", want: true},
		{rng: ">=0.3.0 <0.5.0", version: "0.5.0"},
		{rng: ">=0.3.0 <0.5.0", version: "0.2.4"},
		{rng: ">= 0.3, < 0.5", version: "0.3.0-dev", want: true},
		{rng: "0.3.1", version: "v0.3.1", want: true},
		{rng: "!=0.3.1", version: "0.3.1"},
		{rng: ">0.3", version: "0.3.0"},
		{rng: "<=1.0.0", version: "1.0.0+build.7", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.rng+" "+tt.version, func(t *testing.T) {
			t.Parallel()

			clauses, err := parseRange(tt.rng)
			if err != nil {
				t.Fatal(err)
			}

			v, err := parseVersion(tt.version)
			if err != nil {
				t.Fatal(err)
			}

			if got := satisfies(v, clauses); got != tt.want {
				t.Fatalf("satisfies = %v, want %v", got, tt.want)
			}
		})
	}

	for _, bad := range []string{"about 0.3", ">=", "0.3.x"} {
		if _, err := parseRange(bad); err == nil {
			t.Errorf("parseRange(%q) took it", bad)
		}
	}
}

// members is an answer of /v1/agent/members: servers of a region by version,
// a client, a server of another region and one that left.
func members(region string, versions ...string) string {
	list := []string{
		`{"Name":"c1","Status":"alive","Tags":{"role":"node"}}`,
		`{"Name":"far","Status":"alive","Tags":{"role":"nomad","region":"us-1","norca_vsn":"0.1.0"}}`,
		`{"Name":"gone","Status":"left","Tags":{"role":"nomad","region":"` + region + `","norca_vsn":"0.1.0"}}`,
	}

	for i, v := range versions {
		list = append(list, fmt.Sprintf(`{"Name":"s%d","Status":"alive","Tags":{"role":"nomad","region":%q,"norca_vsn":%q}}`, i, region, v))
	}

	return `{"Members":[` + strings.Join(list, ",") + `]}`
}

func TestPreflight(t *testing.T) {
	t.Parallel()

	self := `{"config":{"Region":"eu-1"},"norca_version":"0.3.0"}`

	tests := []struct {
		name     string
		self     string
		members  string
		req      *RequireBlock
		deployer string
		mixed    bool
		problem  string
		warning  string
	}{
		{name: "one version", members: members("eu-1", "0.3.0", "0.3.2", "0.3.0"), req: &RequireBlock{Norca: ">=0.3.0 <0.5.0"}},
		{name: "mixed", members: members("eu-1", "0.3.0", "0.2.4"), mixed: true},
		{name: "too old", members: members("eu-1", "0.2.4"), req: &RequireBlock{Norca: ">=0.3.0"}, problem: "runs Norca 0.2.4, the workbook requires >=0.3.0: upgrade the cluster first"},
		{name: "another region", self: `{"config":{"Region":"us-1"}}`, members: members("eu-1", "0.3.0"), problem: "answers for the region us-1, the run is for eu-1"},
		{name: "the deployer too old", members: members("eu-1", "0.3.0"), req: &RequireBlock{Deployer: ">=0.9.0"}, deployer: "v0.8.1", problem: "norca-deployer v0.8.1, the workbook requires >=0.9.0"},
		{name: "a dev build", members: members("eu-1", "0.3.0"), req: &RequireBlock{Deployer: ">=0.9.0"}, deployer: "dev-abc", warning: "requires.deployer is not checked"},
		{name: "no server seen", members: members("eu-1"), warning: "no alive server"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := self
			if tt.self != "" {
				s = tt.self
			}

			api := statusAPI{"/v1/agent/self": s, "/v1/agent/members": tt.members}

			rep, err := Preflight(context.Background(), api, "eu-1", tt.req, tt.deployer)
			if err != nil {
				t.Fatal(err)
			}

			problems, warnings := strings.Join(rep.Problems, "\n"), strings.Join(rep.Warnings, "\n")

			switch {
			case rep.Mixed != tt.mixed:
				t.Errorf("mixed = %v", rep.Mixed)
			case tt.problem == "" && problems != "":
				t.Errorf("problems %q", problems)
			case !strings.Contains(problems, tt.problem):
				t.Errorf("problems %q, want %q", problems, tt.problem)
			case !strings.Contains(warnings, tt.warning):
				t.Errorf("warnings %q, want %q", warnings, tt.warning)
			}
		})
	}

	rep, _ := Preflight(context.Background(), statusAPI{"/v1/agent/self": self, "/v1/agent/members": members("eu-1", "0.3.0", "0.2.4", "0.3.0")}, "eu-1", &RequireBlock{Norca: ">=0.3"}, "")

	var out bytes.Buffer

	RenderVersions(&out, rep)

	if !strings.Contains(out.String(), "servers 1 × 0.2.4, 2 × 0.3.0; the workbook requires >=0.3; ERROR") {
		t.Errorf("versions:\n%s", out.String())
	}
}
