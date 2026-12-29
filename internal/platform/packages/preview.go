// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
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
# plan_package NAME OLD NEW says in a plan that a package is installed (OLD is
# '') or gets another version. The version can be unknown (NEW is '').
# repo_new is 1 when this run adds a repository.
plan_package() {
  if [ -n "$2" ] && [ -n "$3" ]; then
    log "package $1 $2 becomes $3"
  elif [ -n "$3" ]; then
    log "package $1 $3 is installed"
  elif [ -n "$repo_new" ]; then
    log "package $1 is installed, version known after the repository is added"
  else
    log "package $1 is installed, version known after the indexes are read"
  fi
}

# plan_same FILE SHA256 is true when the node has the file with this content.
plan_same() {
  case $(cat -- "$1" 2>/dev/null | sha256sum) in "$2 "*) ;; *) return 1 ;; esac
}
`

// newRepository sets repo_new for plan_package: a condition per repository is
// true when the node has it.
func newRepository(has []string) string {
	var b strings.Builder
	b.WriteString("repo_new=\n")
	for _, h := range has {
		b.WriteString(h + " || repo_new=1\n")
	}
	return b.String()
}

// hasFile is the condition that the node has a file.
func hasFile(p string) string { return "[ -e " + connector.ShellQuote(p) + " ]" }

// planFile is the line of a preview for a package of a local file. The node
// gets the file only in the apply. So the version is the one that the plan
// names (say), or that of the same file when the node has it already (has
// reads it there).
func planFile(name, version, remote, sum, has, say string) string {
	q := connector.ShellQuote
	if version != "" {
		return say
	}
	return "{ plan_same " + q(remote) + " " + q(sum) + " && " + has + "; } || log " +
		q("package "+name+" is installed from the file "+filepath.Base(remote))
}
