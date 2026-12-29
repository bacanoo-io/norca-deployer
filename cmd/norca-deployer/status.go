// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// newStatusCmd builds the `status` command.
func newStatusCmd() *cobra.Command {
	var format *string  // set below, read when the command runs
	var limit *[]string // this too
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show how the nodes, the cluster and the certificates are, and change nothing",
		Long: `status connects to the nodes of the plan and asks the servers of the cluster. It shows
what runs, in which version, who the leader is, whether a server is sealed, how the
clients are, when the certificates end, and how the last backup went. It changes
nothing. The plan does not have to fit the nodes: "plan" compares them.

Each line has a level:
  ok       all is well
  warn     something needs attention soon, or is not as in the plan
  error    something does not work, or does not answer
  unknown  nobody gave the means to look, as without a token, or it cannot be known.
           The line says why

A certificate is marked 30 days before its end, and a CA 180 days before. A CA that lives
less than a year is marked at half of its life. A machine of node scaling is replaced by
the operator, so its certificate is marked only when that did not happen.

A node that does not answer is a line too, and the others are still read. status waits at
most 10 seconds for the login to a node and for each answer, and asks 20 nodes at a time.
When an answer does not come, the node is not asked again, and another server is.

The requests to the servers use the token of --token-file, else NORCA_TOKEN, else the
management token that apply stored. A smaller token needs node:read, operator:read, and
backup:read with a backup in the plan. For the machines of norca-join it also needs the
right to list the Variables of the namespace of node scaling. What the token may not read
is unknown. For the moment of a request the token is in a private file on a server.

With --limit, the lines of the nodes and of their certificates are those of the selected
nodes, and only these and the servers are read. All other lines are about the whole cluster,
so they are there too and count for the exit code.

` + limitHelp + `

Exit codes:
  0  all is well, or only unknown
  1  the command failed
  2  a line has the level warn or error; also a command line that status cannot use,
     which prints an error
An interrupt prints what was read until then and ends with 130.

With -o json an error has a document too, which has the key error.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(*format); err != nil {
				return err
			}
			return runStatus(cmd, *format, *limit)
		},
	}
	format = addOutputFlag(statusCmd)
	statusCmd.Flags().String("token-file", "", "File with the ACL token for the requests to the servers (default: NORCA_TOKEN, then the stored management token)")
	limit = addLimitFlag(statusCmd, "Read only the selected nodes and the servers")
	return statusCmd
}

func runStatus(cmd *cobra.Command, format string, nodes []string) error {
	limit, err := parseLimit(nodes)
	if err != nil {
		return err
	}
	out, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	// With JSON an error that ends the command has a document too.
	failed := func(plan *config.DeploymentPlan, err error) error {
		if format != formatJSON {
			return err
		}
		reading := &statusReading{metadata: plan.Metadata, report: &engine.StatusReport{Level: engine.LevelUnknown}, err: err}
		return errors.Join(err, writeReadJSON(out, reading.result()))
	}
	plan, vault, token, err := loadPlan(cmd)
	if err != nil {
		return failed(plan, err)
	}
	selection, err := limit.Select(plan)
	if err != nil {
		return failed(plan, err)
	}
	runner := engine.NewRunner(plan, vault)
	runner.Selection = selection
	if selection != nil && format == formatText {
		_, err := fmt.Fprint(out, limitedTo(selection, runner.HideSecrets()), "The lines of the other nodes and of their certificates are left out.\n")
		if err != nil {
			return err
		}
	}
	ctx, stop := interruptReading(cmd.Context(), stderr)
	report, err := runner.Status(ctx, token)
	stop()
	if report == nil {
		return failed(plan, err)
	}
	reading := &statusReading{metadata: plan.Metadata, report: report, hostKeys: runner.Notes().NewHostKeys, err: err}
	if selection != nil {
		reading.limitedTo = slices.Clone(selection.Names)
	}
	hide := runner.HideSecrets()
	for i := range reading.limitedTo {
		reading.limitedTo[i] = hide(reading.limitedTo[i])
	}
	for _, name := range []*string{&reading.metadata.Name, &reading.metadata.Region, &reading.metadata.Datacenter} {
		*name = hide(*name)
	}
	for _, w := range report.Warnings {
		fmt.Fprintf(stderr, "[WARN] %s\n", hide(w))
	}
	var writeErr error
	if format == formatJSON {
		writeErr = writeReadJSON(out, reading.result())
	} else {
		writeErr = writeText(out, func(w io.Writer) { statusText{w}.write(reading) })
	}
	if writeErr != nil {
		return errors.Join(err, writeErr)
	}
	if err == nil && (report.Level == engine.LevelWarn || report.Level == engine.LevelError) {
		return errNeedsAttention
	}
	return err
}

// statusReading is what status read.
type statusReading struct {
	metadata config.MetadataConfig
	report   *engine.StatusReport
	hostKeys []engine.NewHostKey
	// err ended the command before its end.
	err error
	// limitedTo names the nodes of a run with --limit, nil without one.
	limitedTo []string
}

// statusLine is a line of the JSON output. The keys after detail are there when the fact is
// known and the line has it.
type statusLine struct {
	Level  string `json:"level"` // ok, unknown, warn or error
	Kind   string `json:"kind"`  // what the line is about, see engine.StatusLine
	Name   string `json:"name,omitempty"`
	Detail string `json:"detail"`

	Host           string     `json:"host,omitempty"`
	Role           string     `json:"role,omitempty"`
	Reached        *bool      `json:"reached,omitempty"`
	Running        *bool      `json:"running,omitempty"`
	RestartPending *bool      `json:"restart_pending,omitempty"`
	VersionPlan    string     `json:"version_plan,omitempty"`
	VersionFile    string     `json:"version_file,omitempty"`
	VersionAgent   string     `json:"version_agent,omitempty"`
	Leader         *bool      `json:"leader,omitempty"`
	Voter          *bool      `json:"voter,omitempty"`
	Healthy        *bool      `json:"healthy,omitempty"`
	Sealed         *bool      `json:"sealed,omitempty"`
	Status         string     `json:"status,omitempty"`
	Eligibility    string     `json:"eligibility,omitempty"`
	ID             string     `json:"id,omitempty"`
	End            *time.Time `json:"end,omitempty"`
	Time           *time.Time `json:"time,omitempty"`
}

// statusSummary counts the lines by their level.
type statusSummary struct {
	// Complete: the reading came to its end.
	Complete bool `json:"complete"`
	OK       int  `json:"ok"`
	Unknown  int  `json:"unknown"`
	Warn     int  `json:"warn"`
	Error    int  `json:"error"`
}

// statusResult is the JSON output of status.
type statusResult struct {
	Cluster    string `json:"cluster"`
	Region     string `json:"region"`
	Datacenter string `json:"datacenter"`
	// LimitedTo names the selected nodes of a run with --limit. Nodes and the node
	// certificates have only them.
	LimitedTo []string `json:"limited_to,omitempty"`
	// Level is the worst level of all lines.
	Level        string       `json:"level"`
	Nodes        []statusLine `json:"nodes"`
	Servers      []statusLine `json:"servers"`
	Clients      []statusLine `json:"clients"`
	OtherNodes   []statusLine `json:"other_nodes"`
	Certificates []statusLine `json:"certificates"`
	Backup       []statusLine `json:"backup"`
	NewHostKeys  []hostKey    `json:"new_host_keys,omitempty"`
	// Error is why the reading ended before its end.
	Error   string        `json:"error,omitempty"`
	Summary statusSummary `json:"summary"`
}

func (r *statusReading) result() statusResult {
	lines := func(section []engine.StatusLine) []statusLine {
		res := make([]statusLine, 0, len(section))
		for _, l := range section {
			res = append(res, statusLine(l))
		}
		return res
	}
	s := r.report
	res := statusResult{Cluster: r.metadata.Name, Region: r.metadata.Region, Datacenter: r.metadata.Datacenter, LimitedTo: r.limitedTo, Level: s.Level,
		Nodes: lines(s.Nodes), Servers: lines(s.Servers), Clients: lines(s.Clients), OtherNodes: lines(s.OtherNodes),
		Certificates: lines(s.Certificates), Backup: lines(s.Backup), Summary: r.summary()}
	for _, k := range r.hostKeys {
		res.NewHostKeys = append(res.NewHostKeys, hostKey(k))
	}
	if r.err != nil {
		res.Error = r.err.Error()
	}
	return res
}

func (r *statusReading) summary() statusSummary {
	res := statusSummary{Complete: r.err == nil}
	s := r.report
	for _, section := range [][]engine.StatusLine{s.Nodes, s.Servers, s.Clients, s.OtherNodes, s.Certificates, s.Backup} {
		for _, l := range section {
			switch l.Level {
			case engine.LevelOK:
				res.OK++
			case engine.LevelWarn:
				res.Warn++
			case engine.LevelError:
				res.Error++
			default:
				res.Unknown++
			}
		}
	}
	return res
}

// statusText writes the text of status.
type statusText struct{ w io.Writer }

func (p statusText) printf(format string, args ...any) { fmt.Fprintf(p.w, format, args...) }

func (p statusText) write(r *statusReading) {
	p.printf("Cluster %s, region %s, datacenter %s\n", r.metadata.Name, r.metadata.Region, r.metadata.Datacenter)
	s := r.report
	p.section("Nodes", s.Nodes)
	p.section("Servers", s.Servers)
	p.section("Clients", s.Clients)
	p.section("Other nodes", s.OtherNodes)
	p.section("Certificates", s.Certificates)
	p.section("Backup", s.Backup)
	planText{w: p.w, full: true}.hostKeys(r.hostKeys)
	p.printf("\nStatus: %s\n", statusSummaryText(r))
}

// statusGroup is what many lines have in common. Of those that are well the text does not
// count: they need nobody's attention.
type statusGroup struct{ level, detail string }

func groupOf(l *engine.StatusLine) statusGroup {
	if l.Level == engine.LevelOK {
		return statusGroup{level: l.Level}
	}
	return statusGroup{l.Level, l.Detail}
}

// section writes the lines of a section, and the number of those of which there are too
// many.
func (p statusText) section(title string, lines []engine.StatusLine) {
	if len(lines) == 0 {
		return
	}
	if len(lines) == 1 && lines[0].Name == "" {
		p.printf("\n%s:\n", title)
		p.line(lines[0].Level, lines[0].Detail)
		return
	}
	count := map[statusGroup]int{}
	first := map[statusGroup]*time.Time{} // the first end of a certificate
	var groups []statusGroup
	for i := range lines {
		l := &lines[i]
		g := groupOf(l)
		if count[g]++; count[g] == 1 {
			groups = append(groups, g)
		}
		if l.End != nil && (first[g] == nil || l.End.Before(*first[g])) {
			first[g] = l.End
		}
	}
	var names []string
	for i := range lines {
		if count[groupOf(&lines[i])] <= manyLines {
			names = append(names, lines[i].Name)
		}
	}
	width := nameWidth(names)
	p.printf("\n%s (%d):\n", title, len(lines))
	for i := range lines {
		if l := &lines[i]; count[groupOf(l)] <= manyLines {
			p.line(l.Level, strings.TrimRight(padded(l.Name, width)+"   "+l.Detail, " "))
		}
	}
	for _, g := range groups {
		if count[g] <= manyLines {
			continue
		}
		text := counted(count[g], "line")
		switch {
		case g.detail != "":
			text += ": " + g.detail
		case first[g] != nil:
			text += ", the first ends on " + first[g].Format(time.DateOnly)
		}
		p.line(g.level, text+" (-o json names them)")
	}
}

func (p statusText) line(level, text string) {
	p.printf("  %-7s   %s\n", level, indented(text, strings.Repeat(" ", 14)))
}

// statusSummaryText is the last line of the text.
func statusSummaryText(r *statusReading) string {
	s := r.summary()
	var b strings.Builder
	if !s.Complete {
		b.WriteString("not complete, because it was interrupted. ")
	}
	var bad []string
	if s.Error > 0 {
		bad = append(bad, counted(s.Error, "error"))
	}
	if s.Warn > 0 {
		bad = append(bad, counted(s.Warn, "warning"))
	}
	switch {
	case len(bad) > 0:
		b.WriteString(strings.Join(bad, ", ") + ".")
	case s.Unknown > 0:
		b.WriteString("nothing needs attention.")
	case s.Complete:
		b.WriteString("all is well.")
	}
	switch {
	case s.Unknown == 1:
		b.WriteString(" 1 line is unknown.")
	case s.Unknown > 1:
		fmt.Fprintf(&b, " %d lines are unknown.", s.Unknown)
	}
	return strings.TrimSpace(b.String())
}

// errNeedsAttention ends status when a line has the level warn or error: exit code 2, and no
// error printed, as the output says what it is.
var errNeedsAttention = fmt.Errorf("%w: something needs attention", errChangesPending)
