// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// write marks a line of a script that changes the node.
const write = "\x00"

// decide sets Apply and Preview of a step from one script: Preview has all
// lines but those that begin with write, so the two decide by the same
// conditions and print the same lines.
func decide(s step.Step, script string) step.Step {
	var apply, preview []string
	for line := range strings.SplitSeq(script, "\n") {
		change, ok := strings.CutPrefix(line, write)
		apply = append(apply, change)
		if !ok {
			preview = append(preview, line)
		}
	}
	s.Apply, s.Preview = strings.Join(apply, "\n"), strings.Join(preview, "\n")
	return s
}

// planFunctions are the shell functions of the previews of every package
// manager.
const planFunctions = `
# plan_open WHAT CHANGE says in a plan that an earlier change of the run decides
# what happens.
plan_open() { printf 'open %s\t%s\n' "$1" "$2"; }

# plan_package NAME OLD NEW says in a plan that a package is installed (OLD is
# '') or gets another version. The version can be unknown (NEW is ''): plan_after
# is what the run does before it is known.
plan_package() {
  if [ -n "$2" ] && [ -n "$3" ]; then
    log "package $1 $2 becomes $3"
  elif [ -n "$3" ]; then
    log "package $1 $3 is installed"
  elif [ -n "$2" ]; then
    plan_open "package $1 $2 may change, version known after $plan_after" "$plan_after"
  else
    log "package $1 is installed, version known after ${plan_after:-the indexes are read}"
  fi
}

# plan_same FILE SHA256 is true when the node has the file with this content.
plan_same() {
  case $(cat -- "$1" 2>/dev/null | sha256sum) in "$2 "*) ;; *) return 1 ;; esac
}
`

// repositoryCheck are two conditions of a repository of the plan: the node has
// it, and has it as the plan wants it.
type repositoryCheck struct{ has, same string }

// planAfter sets plan_after of plan_package. The versions that the node offers
// now are those of its repositories before the run: with a new, a changed or a
// dropped one they say nothing about what apply installs. first are the lines for
// what counts less than a new or a changed one, as planDropped.
func planAfter(first string, repos []repositoryCheck) string {
	var b strings.Builder
	b.WriteString("plan_after=\n" + first)
	for _, r := range repos {
		if r.same != "" {
			b.WriteString(r.same + " || plan_after='the repository is changed'\n")
		}
	}
	for _, r := range repos {
		b.WriteString(r.has + " || plan_after='the repository is added'\n")
	}
	return b.String()
}

// planDropped are the lines for planAfter that look for a repository which the
// plan drops: a file of the patterns that is none of keep.
func planDropped(patterns, keep []string) string {
	var b strings.Builder
	b.WriteString("for plan_f in " + strings.Join(patterns, " ") + "; do\n  [ -e \"$plan_f\" ] || continue\n")
	if len(keep) > 0 {
		b.WriteString("  case ${plan_f##*/} in " + strings.Join(keep, " | ") + ") continue ;; esac\n")
	}
	b.WriteString("  " + planRemoved + "\ndone\n")
	return b.String()
}

const planRemoved = "plan_after='a repository is removed'"

// hasFile is the condition that the node has a file.
func hasFile(p string) string { return "[ -e " + connector.ShellQuote(p) + " ]" }

// sameContent is the condition that the node has a file with this content,
// which must hold no secret: a digest is on the command line.
func sameContent(function, p string, content []byte) string {
	sum := sha256.Sum256(content)
	return function + " " + connector.ShellQuote(p) + " " + hex.EncodeToString(sum[:])
}

// planFile are the lines of a preview for a package of a local file. The node
// gets the file only in the apply. So the version is the one that the plan
// names, or that of the same file when the node has it already: atFile is the
// condition that the package is installed at it. has and plan are the functions
// of the package manager with the arguments NAME VERSION.
func planFile(has, plan string, p *config.HostPackage, remote, sum, atFile string) string {
	q := connector.ShellQuote
	args := " " + q(p.Name) + " " + q(p.Version)
	if p.Version != "" {
		return has + args + " || " + plan + args
	}
	file := filepath.Base(remote)
	say := "log " + q("package "+p.Name+" is installed from the file "+file)
	return "if plan_same " + q(remote) + " " + q(sum) + "; then\n  " + atFile + " || " + say + "\n" +
		"elif " + has + args + "; then\n" +
		// It is changed only if it is not at the version of the file.
		"  (plan_after=" + q("the file "+file+" is copied") + "; " + plan + args + ")\n" +
		"else\n  " + say + "\nfi"
}

// planFileInstall sets plan_install for a package of a local file, with the
// arguments of planFile.
func planFileInstall(has string, p *config.HostPackage, remote, sum, atFile string) string {
	q := connector.ShellQuote
	args := " " + q(p.Name) + " " + q(p.Version)
	if p.Version != "" {
		return has + args + " || plan_install=yes"
	}
	return "if plan_same " + q(remote) + " " + q(sum) + "; then\n  " + atFile + " || plan_install=yes\n" +
		"elif " + has + args + "; then\n" +
		"  [ -n \"$plan_install\" ] || plan_install=" + q("the file "+filepath.Base(remote)+" is copied") + "\n" +
		"else\n  plan_install=yes\nfi"
}
