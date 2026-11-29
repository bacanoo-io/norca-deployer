// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// semver is a version as major, minor, patch. A prerelease or build suffix
// is left out: 0.3.0-dev passes a gate of 0.3.0, as the Norca servers count
// their own features.
type semver [3]int

// parseVersion reads "v1.2.3", "1.2", "0.3.0-dev+abc".
func parseVersion(s string) (semver, error) {
	var v semver

	text := strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(text, "-+"); i >= 0 {
		text = text[:i]
	}

	parts := strings.Split(text, ".")
	if text == "" || len(parts) > 3 {
		return v, fmt.Errorf("%q is no version", s)
	}

	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, fmt.Errorf("%q is no version", s)
		}

		v[i] = n
	}

	return v, nil
}

func (v semver) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// compare is -1, 0 or 1.
func (v semver) compare(o semver) int {
	for i := range v {
		switch {
		case v[i] < o[i]:
			return -1
		case v[i] > o[i]:
			return 1
		}
	}

	return 0
}

// clause is one comparison of a range: an operator and a version.
type clause struct {
	op string
	v  semver
}

// clauseRe finds the comparisons of a range: ">=0.3.0 <0.5.0" or
// ">= 0.3.0, < 0.5.0".
var clauseRe = regexp.MustCompile(`(>=|<=|!=|>|<|=)?\s*(v?[0-9][0-9A-Za-z.+-]*)`)

// parseRange reads a range of versions; every comparison must hold.
func parseRange(s string) ([]clause, error) {
	rest := strings.TrimSpace(s)
	if rest == "" {
		return nil, nil
	}

	var out []clause

	for _, m := range clauseRe.FindAllStringSubmatch(rest, -1) {
		v, err := parseVersion(m[2])
		if err != nil {
			return nil, fmt.Errorf("range %q: %w", s, err)
		}

		op := m[1]
		if op == "" {
			op = "="
		}

		out = append(out, clause{op: op, v: v})
	}

	// Nothing else than comparisons, commas and spaces.
	if left := strings.Trim(clauseRe.ReplaceAllString(rest, ""), " ,"); left != "" || len(out) == 0 {
		return nil, fmt.Errorf("range %q: write comparisons such as \">=0.3.0 <0.5.0\"", s)
	}

	return out, nil
}

// satisfies reports whether v holds every clause.
func satisfies(v semver, clauses []clause) bool {
	for _, c := range clauses {
		d := v.compare(c.v)

		ok := map[string]bool{"=": d == 0, "!=": d != 0, ">": d > 0, ">=": d >= 0, "<": d < 0, "<=": d <= 0}[c.op]
		if !ok {
			return false
		}
	}

	return true
}

// VersionReport is what the version preflight found in a region
// (design §7.7).
type VersionReport struct {
	Region string `json:"region"`
	// Servers counts the alive servers of the region by their Norca
	// version; "unknown" for a server that names none.
	Servers map[string]int `json:"servers"`
	// Mixed reports servers on different major.minor versions: an upgrade
	// runs.
	Mixed    bool     `json:"mixed"`
	Requires string   `json:"requires,omitempty"`
	Problems []string `json:"problems,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// agentSelf is what the preflight reads of GET /v1/agent/self.
type agentSelf struct {
	Config struct {
		Region string
	} `json:"config"`
	NorcaVersion string `json:"norca_version"`
}

// agentMembers is what the preflight reads of GET /v1/agent/members.
type agentMembers struct {
	Members []struct {
		Name   string
		Status string
		Tags   map[string]string
	}
}

// norcaVersionTag is the gossip tag of a server with its Norca version.
const norcaVersionTag = "norca_vsn"

// Preflight checks the versions of a region before a run (design §7.7): the
// endpoint answers for the region the run names, the servers of the region
// are on one major.minor, and the requires block of the tree holds for
// them and for this program.
func Preflight(ctx context.Context, client gitops.APIClient, region string, req *RequireBlock, deployerVersion string) (*VersionReport, error) {
	rep := &VersionReport{Region: region, Servers: map[string]int{}}

	var self agentSelf
	if err := getJSON(ctx, client, "/v1/agent/self", &self); err != nil {
		return nil, fmt.Errorf("version preflight: the agent: %w", err)
	}

	if self.Config.Region != "" && self.Config.Region != region {
		rep.Problems = append(rep.Problems, fmt.Sprintf("the endpoint answers for the region %s, the run is for %s", self.Config.Region, region))
	}

	var members agentMembers
	if err := getJSON(ctx, client, "/v1/agent/members", &members); err != nil {
		return nil, fmt.Errorf("version preflight: the servers: %w", err)
	}

	versions := map[string]semver{}

	for _, m := range members.Members {
		if m.Tags["role"] != "nomad" || m.Tags["region"] != region || m.Status != "alive" {
			continue
		}

		text := m.Tags[norcaVersionTag]

		v, err := parseVersion(text)
		if err != nil {
			rep.Servers["unknown"]++

			continue
		}

		rep.Servers[text]++
		versions[text] = v
	}

	if len(rep.Servers) == 0 {
		rep.Warnings = append(rep.Warnings, "no alive server of the region was seen: the versions are not checked")
	}

	minors := map[[2]int]bool{}
	for _, v := range versions {
		minors[[2]int{v[0], v[1]}] = true
	}

	rep.Mixed = len(minors) > 1 || (rep.Servers["unknown"] > 0 && len(versions) > 0)

	if req != nil {
		rep.Requires = req.Norca
		rep.checkRequires(req, versions, deployerVersion)
	}

	return rep, nil
}

// checkRequires checks the requires block against the servers and this
// program.
func (rep *VersionReport) checkRequires(req *RequireBlock, versions map[string]semver, deployerVersion string) {
	if req.Norca != "" {
		clauses, err := parseRange(req.Norca)

		switch {
		case err != nil:
			rep.Problems = append(rep.Problems, "requires.norca: "+err.Error())
		default:
			for _, text := range slices.Sorted(maps.Keys(versions)) {
				if !satisfies(versions[text], clauses) {
					rep.Problems = append(rep.Problems, fmt.Sprintf(
						"a server of the region runs Norca %s, the workbook requires %s: upgrade the cluster first with norca-deployer apply", text, req.Norca))
				}
			}
		}
	}

	if req.Deployer == "" {
		return
	}

	clauses, err := parseRange(req.Deployer)
	if err != nil {
		rep.Problems = append(rep.Problems, "requires.deployer: "+err.Error())

		return
	}

	v, err := parseVersion(deployerVersion)
	if err != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("this program is a build without a version (%s): requires.deployer is not checked", deployerVersion))

		return
	}

	if !satisfies(v, clauses) {
		rep.Problems = append(rep.Problems, fmt.Sprintf("this program is norca-deployer %s, the workbook requires %s", deployerVersion, req.Deployer))
	}
}

// ServerList is the versions of the servers as "3 × 0.3.0, 1 × 0.2.4".
func (rep *VersionReport) ServerList() string {
	parts := make([]string, 0, len(rep.Servers))
	for _, v := range slices.Sorted(maps.Keys(rep.Servers)) {
		parts = append(parts, fmt.Sprintf("%d × %s", rep.Servers[v], v))
	}

	if len(parts) == 0 {
		return "none seen"
	}

	return strings.Join(parts, ", ")
}

// RenderVersions writes the versions table of tree status --versions.
func RenderVersions(w io.Writer, rep *VersionReport) {
	state := "ok"

	switch {
	case len(rep.Problems) > 0:
		state = "ERROR"
	case rep.Mixed:
		state = "MIXED: an upgrade runs, apply is blocked"
	}

	requires := rep.Requires
	if requires == "" {
		requires = "-"
	}

	fmt.Fprintf(w, "Region %s: servers %s; the workbook requires %s; %s\n", rep.Region, rep.ServerList(), requires, state)

	for _, p := range rep.Problems {
		fmt.Fprintf(w, "  error: %s\n", p)
	}

	for _, warning := range rep.Warnings {
		fmt.Fprintf(w, "  warning: %s\n", warning)
	}
}
