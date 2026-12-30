// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/hcl"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
)

// agentData is what a configuration on a machine says of the data of its agent.
type agentData struct {
	// file is the configuration.
	file string
	// dataDir is its data_dir, and raft the state of its server below it, "" when it names none.
	dataDir, raft string
}

// configuredData reads the configurations of the agent on a machine: the one of the plan, and the
// one that the service of the agent names. An earlier plan can have had another data directory.
func configuredData(conn connector.Connector, services service.Manager, paths *storage.ResolvedPaths) ([]agentData, error) {
	files := []string{joinPath(paths, paths.ConfigDir, "norca.hcl")}
	switch there, err := services.IsInstalled(conn); {
	case err != nil:
		return nil, err
	case there:
		named, err := services.Configs(conn)
		if err != nil {
			return nil, err
		}
		for _, file := range named {
			if !strings.HasSuffix(file, ".hcl") && !strings.HasSuffix(file, ".json") {
				file = joinPath(paths, strings.TrimRight(file, `/\`), "norca.hcl") // it names a directory
			}
			if !slices.Contains(files, file) {
				files = append(files, file)
			}
		}
	}
	var res []agentData
	for _, file := range files {
		text, there, err := readNodeFile(conn, file)
		if err != nil {
			return nil, fmt.Errorf("%s cannot be read: %w", file, err)
		}
		if !there {
			continue
		}
		var cfg struct {
			DataDir string `hcl:"data_dir"`
			Server  []struct {
				DataDir string `hcl:"data_dir"`
			} `hcl:"server"`
		}
		// No error has the text, as it can have a secret.
		if hcl.Decode(&cfg, string(text)) != nil {
			return nil, fmt.Errorf("%s is no configuration that can be read, so nobody can tell where the data of the agent is. If the file is of no use, move it away", file)
		}
		d := agentData{file: file, dataDir: cfg.DataDir}
		if d.dataDir != "" {
			d.raft = joinPath(paths, joinPath(paths, d.dataDir, "server"), "raft")
		}
		for _, s := range cfg.Server {
			if s.DataDir != "" {
				d.raft = joinPath(paths, s.DataDir, "raft") // it stands in for data_dir/server
			}
		}
		res = append(res, d)
	}
	return res, nil
}
