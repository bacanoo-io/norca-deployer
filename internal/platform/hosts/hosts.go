// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package hosts keeps the section of the deployer in /etc/hosts of a Linux
// node: the lines of the hosts section of the plan between two marker
// lines. The rest of the file is left as it is. The file is written in
// place, so a bind-mounted /etc/hosts (a container) and its SELinux label
// and mode stay. A plan without the section removes it.
package hosts

import (
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// Path is the hosts file of a Linux node.
const Path = "/etc/hosts"

// The marker lines of the section.
const (
	Begin = "# BEGIN norca-deployer"
	End   = "# END norca-deployer"
)

// StepName names the step in the log and in the errors.
const StepName = "hosts"

// functions are the POSIX sh functions of the step.
const functions = `# hosts_section FILE prints the section of norca-deployer in FILE.
hosts_section() {
  [ -f "$1" ] || return 0
  awk -v b='` + Begin + `' -v e='` + End + `' '$0 == b { s = 1 } s { print } $0 == e { s = 0 }' "$1"
}

# hosts_has FILE is true when FILE has the section of norca-deployer.
hosts_has() {
  [ -f "$1" ] && grep -qxF '` + Begin + `' "$1"
}

# hosts_write FILE SECTION writes FILE without its section of
# norca-deployer, then SECTION (empty: none). The file is written in place:
# a bind-mounted file, its SELinux label and its mode stay. A begin line
# without its end line (edited by hand) leaves the file as it is and fails:
# every line after it would be taken as the section and lost.
hosts_write() {
  hosts_tmp=$(mktemp "${TMPDIR:-/tmp}/norca-hosts.XXXXXX")
  if [ -f "$1" ]; then
    if ! awk -v b='` + Begin + `' -v e='` + End + `' '$0 == b { s = 1; next } s && $0 == e { s = 0; next } !s { print } END { if (s) exit 3 }' "$1" > "$hosts_tmp"; then
      rm -f "$hosts_tmp"
      echo "$1: the line '` + Begin + `' has no line '` + End + `' after it; put it back after the lines of the section, or delete the section, and apply again" >&2
      return 1
    fi
  fi
  if [ -n "$2" ]; then
    printf '%s' "$2" >> "$hosts_tmp"
  fi
  cat "$hosts_tmp" > "$1"
  rm -f "$hosts_tmp"
}`

// Section returns the section for the lines, with its marker lines; ""
// for no lines.
func Section(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(Begin + "\n")
	b.WriteString("# Managed by norca-deployer (the hosts section of the plan): an apply rewrites these lines.\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	b.WriteString(End + "\n")
	return b.String()
}

// Step returns the step that makes the section of /etc/hosts the lines;
// no lines remove the section.
func Step(lines []string) step.Step { return stepFor(lines, Path) }

func stepFor(lines []string, path string) step.Step {
	q := connector.ShellQuote(path)
	want := Section(lines)
	s := step.Step{Name: StepName, Functions: functions, Apply: "hosts_write " + q + " " + connector.ShellQuote(want)}
	if want == "" {
		s.Check = "! hosts_has " + q
	} else {
		// $(...) drops the last line break of both.
		s.Check = `[ "$(hosts_section ` + q + `)" = ` + connector.ShellQuote(strings.TrimRight(want, "\n")) + ` ]`
	}
	return s
}
