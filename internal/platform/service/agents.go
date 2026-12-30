// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The questions for the command lines of all norca processes of a node, one on each line. The last
// line says that all were read.
const (
	askProcesses = `for norca_proc in /proc/[0-9]*; do
  { read -r norca_comm <"$norca_proc/comm"; } 2>/dev/null || continue
  [ "$norca_comm" = norca ] || continue
  { tr '\000' ' ' <"$norca_proc/cmdline"; } 2>/dev/null
  echo
done
echo norca-end`
	askProcessesWindows = `Get-CimInstance Win32_Process -Filter "Name = 'norca.exe'" | ForEach-Object { $_.CommandLine }; 'norca-end'`
)

var (
	// The program has other processes too, which run the tasks.
	agentLineRe  = regexp.MustCompile(`(?m)^[ \t]*"?(?:[^"\n]*[/\\])?norca(?:\.exe)?"?[ \t]+agent(?:[ \t\r].*)?$`)
	configFlagRe = regexp.MustCompile(`[ \t]--?config(?:=|[ \t]+)("[^"\n]+"|[^\s"]+)`)
	commentRe    = regexp.MustCompile(`(?m)^[ \t]*[#;].*$`)
)

// Agents are the agents of Norca that run on a node, also those that no service of the deployer
// started: for each one the configurations that it has in its command line. The rest of the command
// line can have a secret, so nobody gets it.
func Agents(conn connector.Connector, windows bool) ([][]string, error) {
	lines, err := agentLines(conn, windows)
	if err != nil {
		return nil, err
	}
	var res [][]string
	for _, line := range lines {
		res = append(res, configsIn(line))
	}
	return res, nil
}

// agentLines are the command lines of the agents, with everything that is in them.
func agentLines(conn connector.Connector, windows bool) ([]string, error) {
	question, query := askProcesses, connector.QueryStdout
	if windows {
		question, query = askProcessesWindows, connector.Query
	}
	out, err := query(conn, question)
	if err != nil {
		return nil, fmt.Errorf("the processes of norca: %w", err)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "norca-end") {
		return nil, fmt.Errorf("the processes of norca: the answer has no end")
	}
	return agentLineRe.FindAllString(out, -1), nil
}

// configsIn are the values of -config in a command line.
func configsIn(line string) []string {
	var res []string
	for _, m := range configFlagRe.FindAllStringSubmatch(line, -1) {
		res = append(res, strings.Trim(m[1], `"`))
	}
	return res
}

// configsOf is configsIn for a unit or a script, whose comments do not count.
func configsOf(conn connector.Connector, path string) ([]string, error) {
	text, err := conn.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read: %w", path, err)
	}
	return configsIn(commentRe.ReplaceAllString(string(text), "")), nil
}
