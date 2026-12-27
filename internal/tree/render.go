// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"fmt"
	"io"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// The signs of the actions of a plan (design §7.2).
var actionSigns = map[string]string{
	"create": "+", "update": "~", "delete": "-", "hook": "*",
	"install": "+", "upgrade": "~", "remove": "-", "unchanged": "=", "disabled": "=",
}

// sign is the sign of an action; " " for one without.
func sign(action string) string {
	if s, ok := actionSigns[action]; ok {
		return s
	}

	return " "
}

// RenderPlan writes the plans of the stacks of a tree for a person
// (design §7.2): per stack its releases, the changes of each with what the
// servers would refuse and the lines of a job's diff, the secrets and the
// generated values, and what a guard blocks. It reports whether there is
// anything to apply.
func RenderPlan(w io.Writer, t *Tree, region string, plans []*Planned) bool {
	head := "Workbook " + t.Manifest.Tree.Name
	if env := t.Manifest.Tree.Environment; env != "" {
		head += " (environment " + env + ")"
	}

	fmt.Fprintf(w, "%s, region %s\n", head, region)

	for _, warning := range t.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warning)
	}

	changes, blocked := 0, 0

	for _, p := range plans {
		fmt.Fprintf(w, "Stack %s (namespace %s)\n", p.Stack.Name, p.Stack.Namespace)

		switch {
		case p.NotSent:
			fmt.Fprintf(w, "  %s\n", gitops.NotSent)
		case p.SendReason != "":
			fmt.Fprintf(w, "  sent: %s\n", p.SendReason)
		}

		for _, rp := range p.Plan.Releases {
			line := fmt.Sprintf("  %s release %s  %s", sign(rp.Action), rp.Release.Name, rp.Action)
			if rp.Action == actionRemove && !p.Prune {
				line += " (only with --prune; kept otherwise)"
			}

			if rp.TakesOver != "" {
				// --adopt takes it over: no line may hide that.
				line += " (takes over " + rp.TakesOver + ")"
			}

			fmt.Fprintln(w, line)

			for _, c := range rp.Changes {
				change := fmt.Sprintf("    %s %-16s %s", sign(c.Action), c.Kind, c.Name)
				if mark := gitops.TakeOverMark(c); mark != "" {
					change += " " + mark
				}

				if mark := gitops.PurgeMark(c); mark != "" {
					change += " " + mark
				}

				fmt.Fprintln(w, change)

				if c.Error != "" {
					fmt.Fprintf(w, "        refused: %s\n", c.Error)
				}

				if c.NotChecked != "" {
					fmt.Fprintf(w, "        not checked: %s\n", c.NotChecked)
				}

				for _, d := range c.Diff {
					fmt.Fprintf(w, "        %s\n", d)
				}
			}

			for _, hint := range RenameHints(rp) {
				fmt.Fprintf(w, "    note: %s\n", hint)
			}

			for _, warning := range rp.Warnings {
				fmt.Fprintf(w, "    warning: %s\n", warning)
			}
		}

		for _, sp := range p.Plan.Secrets {
			fmt.Fprintf(w, "  secret %s  %s\n", sp.Path, sp.Action)
		}

		if len(p.Plan.Generate) > 0 {
			fmt.Fprintf(w, "  generates %s\n", strings.Join(p.Plan.Generate, ", "))
		}

		if HasChanges(p) {
			changes++
		}

		for _, warning := range p.Warnings {
			fmt.Fprintf(w, "  warning: %s\n", warning)
		}

		if p.Blocked != nil {
			fmt.Fprintf(w, "  BLOCKED: %v\n", p.Blocked)
			blocked++
		}
	}

	switch {
	case blocked > 0:
		fmt.Fprintf(w, "Summary: %d stacks, %d blocked; nothing is applied until every stack passes\n", len(plans), blocked)
	case changes == 0:
		fmt.Fprintf(w, "Summary: %d stacks, nothing to do\n", len(plans))
	default:
		fmt.Fprintf(w, "Summary: %d stacks, %d to change\n", len(plans), changes)
	}

	return changes > 0
}

// RenameHints says where a delete and a create of the same kind in one
// release may be a renamed file (design §7.4): the plan carries no content
// to compare, so it is a hint, and the delete still needs its flags.
func RenameHints(rp gitops.ReleasePlan) []string {
	if rp.Action == actionRemove {
		return nil
	}

	created, deleted := map[string][]string{}, map[string][]string{}

	var kinds []string

	for _, c := range rp.Changes {
		switch c.Action {
		case "create":
			if created[c.Kind] == nil && deleted[c.Kind] == nil {
				kinds = append(kinds, c.Kind)
			}

			created[c.Kind] = append(created[c.Kind], c.Name)
		case actionDelete:
			if created[c.Kind] == nil && deleted[c.Kind] == nil {
				kinds = append(kinds, c.Kind)
			}

			deleted[c.Kind] = append(deleted[c.Kind], c.Name)
		}
	}

	var out []string

	for _, kind := range kinds {
		c, d := created[kind], deleted[kind]

		switch {
		case len(c) == 0 || len(d) == 0:
		case len(c) == 1 && len(d) == 1:
			out = append(out, fmt.Sprintf("the delete of the %s %s and the create of the %s %s may be a rename", kind, d[0], kind, c[0]))
		default:
			out = append(out, fmt.Sprintf("%d deletes and %d creates of %s: some may be renames", len(d), len(c), kind))
		}
	}

	return out
}
