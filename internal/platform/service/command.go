// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
)

// AgentCommand is what the command line of an agent says about its configuration. The rest of the
// line can have a secret, so nobody gets it.
type AgentCommand struct {
	// Configs are files and directories. A later one goes before an earlier one.
	Configs []string
	// These flags go before the configuration, "" without the flag.
	Region, DataDir, StateDir string
	// Servers are those of the flag -servers, with commas between them.
	Servers string
	// Server: the flag -server is there.
	Server bool
}

// Equal says that two agents take the same configuration.
func (c AgentCommand) Equal(o AgentCommand) bool {
	return slices.Equal(c.Configs, o.Configs) && c.Region == o.Region && c.DataDir == o.DataDir && c.StateDir == o.StateDir && c.Servers == o.Servers && c.Server == o.Server
}

var (
	otherFlagRe  = regexp.MustCompile(`[ \t]--?(region|data-dir|state-dir|servers)(?:=|[ \t]+)("[^"\n]+"|[^\s"]+)`)
	serverFlagRe = regexp.MustCompile(`[ \t]--?server(?:=(?:true|1|t))?(?:[ \t";]|$)`)
)

func commandIn(line string) AgentCommand {
	c := AgentCommand{Configs: configsIn(line), Server: serverFlagRe.MatchString(line)}
	for _, m := range otherFlagRe.FindAllStringSubmatch(line, -1) {
		value := strings.Trim(m[2], `"`)
		switch m[1] {
		case "region":
			c.Region = value
		case "data-dir":
			c.DataDir = value
		case "servers":
			c.Servers = value
		default:
			c.StateDir = value
		}
	}
	return c
}

// RunningCommands are the agents that run on a machine.
func RunningCommands(conn connector.Connector, windows bool) ([]AgentCommand, error) {
	lines, err := agentLines(conn, windows)
	if err != nil {
		return nil, err
	}
	res := make([]AgentCommand, 0, len(lines))
	for _, line := range lines {
		res = append(res, commandIn(line))
	}
	return res, nil
}

// LoadedCommand is what the service gives the agent at its next start. systemd says it with the
// drop-ins, and as it loaded them: a file that changed since does not count before a reload.
func LoadedCommand(conn connector.Connector, init host.Init) (AgentCommand, error) {
	var line string
	switch init {
	case host.InitSystemd:
		out, err := connector.QueryStdout(conn, "systemctl show --property=ExecStart -- "+Name+".service")
		if err != nil {
			return AgentCommand{}, fmt.Errorf("the command line of the service %s cannot be read: %w", Name, err)
		}
		line = out
	case host.InitOpenRC:
		text, err := conn.ReadFile(InitScriptPath)
		if err != nil {
			return AgentCommand{}, fmt.Errorf("%s cannot be read: %w", InitScriptPath, err)
		}
		line = commentRe.ReplaceAllString(string(text), "")
	default:
		out, err := connector.Query(conn, askImagePath)
		if err != nil {
			return AgentCommand{}, fmt.Errorf("the command line of the service %s cannot be read: %w", Name, err)
		}
		line = out
	}
	c := commandIn(line)
	if len(c.Configs) == 0 {
		return c, errors.New("the service " + Name + " gives its agent no -config")
	}
	return c, nil
}
