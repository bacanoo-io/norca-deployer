// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"
)

// Run is an operation of a stack of the tree, as tree runs lists it.
type Run struct {
	Stack string `json:"stack"`
	OperationSummary
}

// Runs lists the operations of the stacks, the newest first.
func (r *Runner) Runs(ctx context.Context, stacks []*Stack) ([]Run, error) {
	var out []Run

	seen := map[string]bool{}

	for _, s := range stacks {
		runner, err := r.stacks(s.Name, true)
		if err != nil {
			return out, err
		}

		q := url.Values{"namespace": {s.Namespace}}
		if s.Region != "" {
			q.Set("region", s.Region)
		}

		var objects []operationObject
		if err := getJSON(ctx, runner.Client, "/v1/objects/rigger.norca.io/Operation?"+q.Encode(), &objects); err != nil {
			return out, fmt.Errorf("stack %s: the operations: %w", s.Name, err)
		}

		for _, o := range objects {
			if o.Spec.Stack != s.Name || seen[s.Namespace+"/"+o.Name] {
				continue
			}

			seen[s.Namespace+"/"+o.Name] = true
			out = append(out, Run{Stack: s.Name,
				Name: o.Name, Action: o.Spec.Action, Phase: o.Status.Phase,
				StartedAt: o.Status.StartedAt, FinishedAt: o.Status.FinishedAt, Error: o.Status.Error})
		}
	}

	slices.SortStableFunc(out, func(a, b Run) int { return strings.Compare(b.StartedAt, a.StartedAt) })

	return out, nil
}

// RenderRuns writes the operations as a table.
func RenderRuns(w io.Writer, runs []Run) {
	if len(runs) == 0 {
		fmt.Fprintln(w, "no operation of the workbook's stacks")

		return
	}

	for _, run := range runs {
		line := fmt.Sprintf("%-20s  %-16s  %-8s  %-11s  %s", run.StartedAt, run.Stack, run.Action, run.Phase, run.Name)
		if run.Error != "" {
			line += ": " + run.Error
		}

		fmt.Fprintln(w, line)
	}
}

// RenderDrift writes the drifted releases of the states; it reports
// whether any drifted.
func RenderDrift(w io.Writer, states []*StackState) bool {
	drifted := false

	for _, st := range states {
		if st.Status == nil {
			continue
		}

		for _, rs := range st.Status.Releases {
			if len(rs.Drift) == 0 {
				continue
			}

			drifted = true
			rev := rs.Revision
			fmt.Fprintf(w, "stack %s, release %s/%s (revision %d):\n", st.Stack, rev.Release.Namespace, rev.Release.Name, rev.Number)

			for _, d := range rs.Drift {
				fmt.Fprintf(w, "  ~ %s %s: %s\n", d.Kind, d.Name, d.Detail)
			}
		}
	}

	if !drifted {
		fmt.Fprintln(w, "no drift: the releases of the workbook's stacks are as they were applied")
	}

	return drifted
}

// GraphStack is a stack of the graph: its place in the order and its
// releases with what each waits for.
type GraphStack struct {
	Stack    string         `json:"stack"`
	Releases []GraphRelease `json:"releases"`
}

// GraphRelease is a release and the releases of its stack it waits for.
type GraphRelease struct {
	Release   string   `json:"release"`
	DependsOn []string `json:"depends_on,omitempty"`
}

// Graph is the order of the stacks and, per written stack, the
// dependencies between its releases (design §7.10), read from the files.
func Graph(t *Tree, stacks []*Stack) []GraphStack {
	written := map[string]*WrittenStack{}
	for _, ws := range t.Stacks {
		written[ws.Name] = ws
	}

	out := make([]GraphStack, 0, len(stacks))

	for _, s := range stacks {
		gs := GraphStack{Stack: s.Name, Releases: []GraphRelease{}}

		ws := written[s.Name]
		if ws == nil {
			// A generated stack has one release.
			release := releasePrefix + strings.TrimPrefix(s.Name, namespacePrefix)
			if s.Name == ClusterStack {
				release = ClusterStack
			}

			gs.Releases = append(gs.Releases, GraphRelease{Release: release})
			out = append(out, gs)

			continue
		}

		sh, err := readShape(ws)
		if err == nil {
			for _, release := range slices.Sorted(maps.Keys(sh.sources)) {
				gs.Releases = append(gs.Releases, GraphRelease{Release: release, DependsOn: sh.deps[release]})
			}
		}

		out = append(out, gs)
	}

	return out
}

// RenderGraph writes the graph as text, Graphviz dot or Mermaid.
func RenderGraph(w io.Writer, graph []GraphStack, format string) error {
	switch format {
	case "text":
		for i, gs := range graph {
			fmt.Fprintf(w, "%d. %s\n", i+1, gs.Stack)

			for _, r := range gs.Releases {
				line := "   - " + r.Release
				if len(r.DependsOn) > 0 {
					line += " (after " + strings.Join(r.DependsOn, ", ") + ")"
				}

				fmt.Fprintln(w, line)
			}
		}
	case "dot":
		fmt.Fprintln(w, "digraph workbook {\n  rankdir=LR;")

		for i, gs := range graph {
			fmt.Fprintf(w, "  subgraph \"cluster_%s\" {\n    label=%q;\n", gs.Stack, fmt.Sprintf("%d. %s", i+1, gs.Stack))

			for _, r := range gs.Releases {
				fmt.Fprintf(w, "    %q;\n", gs.Stack+"/"+r.Release)
			}

			fmt.Fprintln(w, "  }")

			for _, r := range gs.Releases {
				for _, d := range r.DependsOn {
					fmt.Fprintf(w, "  %q -> %q;\n", gs.Stack+"/"+d, gs.Stack+"/"+r.Release)
				}
			}
		}

		for i := 1; i < len(graph); i++ {
			if len(graph[i-1].Releases) > 0 && len(graph[i].Releases) > 0 {
				fmt.Fprintf(w, "  %q -> %q [style=dashed];\n",
					graph[i-1].Stack+"/"+graph[i-1].Releases[0].Release, graph[i].Stack+"/"+graph[i].Releases[0].Release)
			}
		}

		fmt.Fprintln(w, "}")
	case "mermaid":
		fmt.Fprintln(w, "flowchart LR")

		id := func(stack, release string) string {
			return strings.NewReplacer("-", "_", ".", "_").Replace(stack + "__" + release)
		}

		for i, gs := range graph {
			fmt.Fprintf(w, "  subgraph %s[\"%d. %s\"]\n", id(gs.Stack, ""), i+1, gs.Stack)

			for _, r := range gs.Releases {
				fmt.Fprintf(w, "    %s[\"%s\"]\n", id(gs.Stack, r.Release), r.Release)
			}

			fmt.Fprintln(w, "  end")

			for _, r := range gs.Releases {
				for _, d := range r.DependsOn {
					fmt.Fprintf(w, "  %s --> %s\n", id(gs.Stack, d), id(gs.Stack, r.Release))
				}
			}
		}

		for i := 1; i < len(graph); i++ {
			fmt.Fprintf(w, "  %s -.-> %s\n", id(graph[i-1].Stack, ""), id(graph[i].Stack, ""))
		}
	default:
		return fmt.Errorf("--format %q: text, dot or mermaid", format)
	}

	return nil
}

// Touched is what a changed path of the tree means: the stacks it is
// part of and its kind.
type Touched struct {
	Path   string   `json:"path"`
	Stacks []string `json:"stacks"`
	Kind   string   `json:"kind,omitempty"`
}

// TouchedBy maps changed paths of a tree (relative to its root, with
// slashes) to the stacks and kinds they change (design §11, review item
// G15): cluster/ is workbook-cluster, namespaces/<ns>/ is workbook-ns-<ns>,
// stacks/<name>/ that stack, modules/<name>/ every written stack that uses
// the module, and the manifest and _ignore.hcl every stack: what the
// latter adds or drops may be a file of any of them.
func TouchedBy(t *Tree, stacks []*Stack, paths []string) []Touched {
	usesModule := map[string][]string{}

	for _, ws := range t.Stacks {
		sh, err := readShape(ws)
		if err != nil {
			continue
		}

		for _, src := range sh.sources {
			if rest, ok := strings.CutPrefix(src, localModulePrefix); ok {
				name, _, _ := strings.Cut(rest, "/")
				if !slices.Contains(usesModule[name], ws.Name) {
					usesModule[name] = append(usesModule[name], ws.Name)
				}
			}
		}
	}

	all := make([]string, 0, len(stacks))
	for _, s := range stacks {
		all = append(all, s.Name)
	}

	out := make([]Touched, 0, len(paths))

	for _, p := range paths {
		parts := strings.Split(p, "/")
		tc := Touched{Path: p}

		if kind, _ := kindOf(path.Base(p)); kind != "" {
			tc.Kind = kind
		}

		switch {
		case len(parts) == 1 && (p == manifestHCL || p == manifestYAML || p == manifestYML || p == ignoreFile):
			tc.Stacks = all
		case parts[0] == clusterDir:
			tc.Stacks = []string{ClusterStack}
		case parts[0] == "namespaces" && len(parts) > 2:
			tc.Stacks = []string{namespacePrefix + parts[1]}
			if parts[2] == "secrets" {
				tc.Kind = KindSecret
			}
		case parts[0] == "stacks" && len(parts) > 2:
			tc.Stacks = []string{parts[1]}
		case parts[0] == "modules" && len(parts) > 2:
			tc.Stacks = slices.Sorted(slices.Values(usesModule[parts[1]]))
		}

		if tc.Stacks == nil {
			tc.Stacks = []string{}
		}

		out = append(out, tc)
	}

	return out
}
