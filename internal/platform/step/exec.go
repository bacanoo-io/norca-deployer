// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package step

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// Prelude defines the helpers of Apply over SSH: each prints a result line
// that the Executor reads (the install script defines its own, which print
// to the console).
const Prelude = `log() { printf 'log %s\n' "$*"; }
warn() { printf 'warn %s\n' "$*"; }
die() {
  printf 'error %s\n' "$*"
  exit 1
}
`

// The answers of a condition (When, Check) over SSH: a condition that
// cannot be run (the connection broke) gives neither.
const (
	answerYes = "norca-step yes"
	answerNo  = "norca-step no"
	removed   = "norca-removed "
	found     = "norca-found "
)

// Executor runs steps on a node over a connector: the SSH path of apply. Over
// a connector.PreviewConn it changes nothing and records what the steps would
// change.
type Executor struct {
	Conn connector.Connector
	// Host names the node in the log and in the errors.
	Host string
	// Windows copies a local file as <path>.new for the restart to swap
	// in (a running .exe cannot be replaced).
	Windows bool
	// Out receives the log of the steps; nil is os.Stdout.
	Out io.Writer
}

// Result is what a step did on a node.
type Result struct {
	// Changed: a file was written or removed, Apply ran because the check
	// failed, or a result line reported a change.
	Changed bool
	// Restart: the step changed and its change needs the agent restarted.
	Restart bool
	// Output is the output of Apply, for a caller that reads its result
	// lines.
	Output string
}

func (e *Executor) out() io.Writer {
	if e.Out == nil {
		return os.Stdout
	}
	return e.Out
}

// RunAll runs steps in order and stops at the first error. It reports
// whether a step changed something and whether a change needs the agent
// restarted.
func (e *Executor) RunAll(ctx context.Context, steps []Step) (changed, restart bool, err error) {
	for i := range steps {
		res, err := e.Run(ctx, &steps[i])
		if err != nil {
			return changed, restart, err
		}
		changed = changed || res.Changed
		restart = restart || res.Restart
	}
	return changed, restart, nil
}

// Run runs one step. The context is looked at before the step: a command
// that runs is not cut (the connector ends it on an abort).
func (e *Executor) Run(ctx context.Context, s *Step) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Name, err)
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	if s.When != "" {
		ok, err := e.condition(WhenCommand(s))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name, err)
		}
		if !ok {
			return &Result{}, nil
		}
	}
	res := &Result{}
	for _, d := range s.Dirs {
		if err := e.Conn.MkdirAll(d.Path, d.Mode); err != nil {
			return nil, fmt.Errorf("%s: failed to create %s: %w", s.Name, d.Path, err)
		}
	}
	for _, f := range s.Files {
		changed, err := e.sync(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name, err)
		}
		res.Changed = res.Changed || changed
	}
	gone, err := e.remove(s)
	if err != nil {
		return nil, err
	}
	res.Changed = res.Changed || gone

	// A removed file is a change of the files too, as in the install
	// script.
	filesChanged := res.Changed
	if s.Apply == "" {
		return e.finish(s, res), nil
	}
	preview, _ := e.Conn.(*connector.PreviewConn)
	switch {
	case preview != nil && s.Preview != "":
		return e.preview(preview, s, res)
	case preview != nil && s.EveryTime:
		preview.Record(connector.NodeChange{Kind: connector.ChangeRun, What: s.Name, EveryTime: true})
		return e.finish(s, res), nil
	}
	// Apply with a check runs when the check fails or a file changed, and
	// is a change then; without a check it runs every time.
	if s.Check != "" && !filesChanged {
		done, err := e.condition(CheckCommand(s))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name, err)
		}
		if done {
			return e.finish(s, res), nil
		}
	}
	if preview == nil { // the inputs are for Apply alone
		for _, f := range s.Inputs {
			if _, err := e.sync(f); err != nil {
				return nil, fmt.Errorf("%s: %w", s.Name, err)
			}
		}
	}
	cmd := s.Apply
	if !s.PowerShell {
		cmd = ApplyCommand(s)
	}
	out, runErr := connector.Change(e.Conn, s.Name, cmd)
	res.Output = out
	lines := parseLines(out)
	for _, l := range lines.logs {
		fmt.Fprintf(e.out(), "    -> [%s] %s\n", e.Host, l)
	}
	if err := e.failure(s, lines, out, runErr); err != nil {
		return res, err
	}
	if s.Check != "" || (s.Lines && len(lines.changes) > 0) {
		res.Changed = true
	}
	return e.finish(s, res), nil
}

// failure prints the warnings of a script and returns its error.
func (e *Executor) failure(s *Step, lines lines, out string, runErr error) error {
	for _, w := range lines.warnings {
		fmt.Fprintf(e.out(), "    [WARN] [%s] %s: %s\n", e.Host, s.Name, w)
	}
	switch {
	case s.Lines && len(lines.errors) > 0:
		return fmt.Errorf("%s: %s %s", s.Name, e.Host, strings.Join(lines.errors, "; "))
	case runErr != nil && len(lines.errors) > 0:
		return fmt.Errorf("%s: %s", s.Name, strings.Join(lines.errors, "; "))
	case runErr != nil:
		return fmt.Errorf("%s failed: %w (output: %s)", s.Name, runErr, lastLines(out, 30))
	}
	return nil
}

// preview runs the Preview of a step and records what it tells. filesChanged
// of Run is res.Changed here: Apply runs then, whatever the check says.
func (e *Executor) preview(p *connector.PreviewConn, s *Step, res *Result) (*Result, error) {
	cmd := s.Preview
	if !s.PowerShell {
		cmd = PreviewCommand(s)
	}
	out, runErr := connector.Query(p, cmd)
	res.Output = out
	lines := parseLines(out)
	if err := e.failure(s, lines, out, runErr); err != nil {
		return res, err
	}
	changes := lines.changes
	if !s.Lines {
		changes = lines.withLogs
	}
	if len(changes) == 0 && s.Check != "" && res.Changed {
		changes = append(changes, connector.NodeChange{Kind: connector.ChangeRun, What: s.Name})
	}
	for _, c := range changes {
		if err := record(p, s, c); err != nil {
			return res, fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	if len(changes) > 0 && (s.Lines || s.Check != "") {
		res.Changed = true
	}
	return e.finish(s, res), nil
}

var windowsPathRe = regexp.MustCompile(`^[A-Za-z]:\\`)

// record records a change that a Preview printed. A file that the node does not
// have is new. A subject that is no path, such as a package, says little
// without the name of the step.
func record(p *connector.PreviewConn, s *Step, c connector.NodeChange) error {
	switch {
	case c.Kind != connector.ChangeUpdate:
	case s.PowerShell && windowsPathRe.MatchString(c.What):
		// Only the rights of a directory of Windows, or of a file in it.
		there, err := p.FileExists(c.What)
		if err != nil {
			return err
		}
		if !there {
			return p.MkdirAll(c.What, 0)
		}
		c.What = s.Name + ": " + c.What
	case !strings.HasPrefix(c.What, "/"):
		c.What = s.Name + ": " + c.What
	default:
		there, err := p.FileExists(c.What)
		if err != nil {
			return err
		}
		if !there {
			c.Kind = connector.ChangeCreate
		}
	}
	p.Record(c)
	return nil
}

// remove removes the files of Remove that the node has and says whether there
// was one. A query finds them first, so that a preview can tell.
func (e *Executor) remove(s *Step) (bool, error) {
	if len(s.Remove) == 0 {
		return false, nil
	}
	fail := func(err error) error {
		return fmt.Errorf("%s: failed to remove %s: %w", s.Name, strings.Join(s.Remove, ", "), err)
	}
	out, err := connector.Query(e.Conn, FindCommand(s))
	if err != nil {
		return false, fail(err)
	}
	there := markedLines(out, found)
	if p, ok := e.Conn.(*connector.PreviewConn); ok {
		gone := false
		for _, path := range s.Remove {
			had, err := p.Remove(path, slices.Contains(there, path))
			if err != nil {
				return false, fail(err)
			}
			gone = gone || had
		}
		return gone, nil
	}
	if len(there) == 0 {
		return false, nil
	}
	out, err = connector.Change(e.Conn, s.Name, RemoveCommand(s))
	if err != nil {
		return false, fail(err)
	}
	gone := markedLines(out, removed)
	for _, path := range gone {
		fmt.Fprintf(e.out(), "    -> [%s] %s removed\n", e.Host, path)
	}
	return len(gone) > 0, nil
}

// markedLines returns what follows the mark in the lines that begin with it.
func markedLines(out, mark string) []string {
	var res []string
	for line := range strings.SplitSeq(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), mark); ok {
			res = append(res, rest)
		}
	}
	return res
}

func (e *Executor) finish(s *Step, res *Result) *Result {
	res.Restart = res.Changed && s.Restart
	return res
}

// sync writes a file of a step unless the node has it.
func (e *Executor) sync(f File) (bool, error) {
	if f.Local != "" {
		return connector.SyncLocalFile(e.Conn, f.Local, f.SHA256, f.Path, f.Mode, e.Windows)
	}
	return connector.SyncFile(e.Conn, f.Path, f.Content, f.Mode)
}

// condition runs a When or a Check command and reads its answer.
func (e *Executor) condition(cmd string) (bool, error) {
	out, err := connector.Query(e.Conn, cmd)
	if err != nil {
		return false, fmt.Errorf("the condition could not be checked: %w", err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		switch strings.TrimSpace(line) {
		case answerYes:
			return true, nil
		case answerNo:
			return false, nil
		}
	}
	return false, fmt.Errorf("the condition gave no answer (output: %s)", lastLines(out, 10))
}

// header is the first line of a command: the node shows what runs.
func header(kind string, s *Step) string {
	return "# " + kind + ": " + oneLine(s.Name) + "\n"
}

// WhenCommand is the POSIX command of the When of a step.
func WhenCommand(s *Step) string { return conditionCommand("when", s, s.When) }

// CheckCommand is the POSIX command of the Check of a step.
func CheckCommand(s *Step) string { return conditionCommand("check", s, s.Check) }

func conditionCommand(kind string, s *Step, cond string) string {
	return header(kind, s) + UsedFunctions(s.Functions, cond) + "if {\n" + strings.TrimRight(cond, "\n") + "\n}; then echo '" + answerYes +
		"'; else echo '" + answerNo + "'; fi"
}

// FindCommand is the POSIX command that prints the files of Remove that exist,
// also a link that leads nowhere.
func FindCommand(s *Step) string { return removeLoop("find", s, `echo "`+found+`$f"`) }

// RemoveCommand is the POSIX command that removes the files of Remove that
// exist and prints each it removed.
func RemoveCommand(s *Step) string {
	return removeLoop("remove", s, `rm -f "$f" && echo "`+removed+`$f"`)
}

// removeLoop runs a command for each file of Remove that exists, in $f.
func removeLoop(kind string, s *Step, do string) string {
	quoted := make([]string, 0, len(s.Remove))
	for _, p := range s.Remove {
		quoted = append(quoted, connector.ShellQuote(p))
	}
	return header(kind, s) + "for f in " + strings.Join(quoted, " ") +
		"; do if [ -e \"$f\" ] || [ -L \"$f\" ]; then " + do + "; fi; done"
}

// ApplyCommand is the POSIX command of Apply over SSH: set -eu, the
// helpers and the functions of the step that Apply calls, and Apply.
func ApplyCommand(s *Step) string { return scriptCommand("apply", s, s.Apply) }

// PreviewCommand is the POSIX command of Preview, made as that of Apply.
func PreviewCommand(s *Step) string { return scriptCommand("preview", s, s.Preview) }

func scriptCommand(kind string, s *Step, script string) string {
	return header(kind, s) + "set -eu\n" + UsedFunctions(Prelude+s.Functions, script) + strings.TrimRight(script, "\n")
}

// lines are the result lines of an Apply or a Preview.
type lines struct {
	logs, warnings, errors []string
	changes                []connector.NodeChange
	// withLogs are the changes with each log line as one, in their order.
	withLogs []connector.NodeChange
}

func parseLines(out string) lines {
	var res lines
	for line := range strings.SplitSeq(out, "\n") {
		kind, rest, _ := strings.Cut(strings.TrimRight(line, "\r"), " ")
		c := connector.NodeChange{Kind: connector.ChangeRun, What: rest}
		switch kind {
		case "log":
			res.logs = append(res.logs, rest)
			res.withLogs = append(res.withLogs, c)
			continue
		case "warn":
			res.warnings = append(res.warnings, rest)
			continue
		case "error":
			res.errors = append(res.errors, rest)
			continue
		case "changed":
			c.Kind = connector.ChangeUpdate
		case "removed":
			c.Kind = connector.ChangeDelete
		case "restarted":
			c.What += " restarts"
		case "open":
			c.What, c.DependsOn, _ = strings.Cut(rest, "\t")
		default:
			continue
		}
		res.changes = append(res.changes, c)
		res.withLogs = append(res.withLogs, c)
	}
	return res
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// oneLine keeps a name on one line (it goes into a comment).
func oneLine(s string) string {
	return strings.NewReplacer("\n", " ", "\r", " ").Replace(s)
}
