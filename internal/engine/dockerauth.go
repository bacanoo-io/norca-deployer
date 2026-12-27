// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// dockerAuthFile is the config_file of driver_options.docker.auth in the TLS
// directory of the nodes that run a client.
const dockerAuthFile = "docker-auth.json"

// resolveDockerAuth reads the credentials files of the docker drivers on the
// deployer machine, by their name in the plan, decrypted when the master key
// encrypted them. The driver fails every pull with a file that it cannot
// read, so such a file is an error before any node is changed. No error has a
// part of a file.
func resolveDockerAuth(plan *config.DeploymentPlan, store *state.Store) (map[string][]byte, error) {
	res := map[string][]byte{}
	for _, n := range slices.Concat(plan.Inventory.Masters, plan.Inventory.Clients) {
		file := n.ClientSettings.DockerAuthFile()
		if file == "" || res[file] != nil {
			continue
		}
		const what = "driver_options.docker.auth.config_file"
		path := plan.ResolveLocalPath(file)
		text, ok, err := store.ReadUserSecret(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		if !ok {
			return nil, fmt.Errorf("%s: %s not found", what, path)
		}
		if err := checkDockerAuth(text); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", what, path, err)
		}
		res[file] = []byte(text + "\n")
	}
	return res, nil
}

// checkDockerAuth refuses a config.json that the docker driver cannot read,
// or that has no credentials and names no helper. The errors of the JSON
// parser are not passed on: they quote what they stumbled over.
func checkDockerAuth(text string) error {
	var file struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			IdentityToken string `json:"identitytoken"`
			RegistryToken string `json:"registrytoken"`
		} `json:"auths"`
		CredHelpers map[string]string `json:"credHelpers"`
		CredsStore  string            `json:"credsStore"`
	}
	if err := json.Unmarshal([]byte(text), &file); err != nil {
		return errors.New("it is not the JSON of a config.json of Docker")
	}
	found := len(file.CredHelpers) > 0 || file.CredsStore != ""
	for _, a := range file.Auths {
		if a.Auth != "" {
			login, err := base64.StdEncoding.DecodeString(a.Auth)
			if user, _, ok := strings.Cut(string(login), ":"); err != nil || !ok || user == "" {
				return errors.New("an auth in its auths is not the base64 of <user>:<password>")
			}
		}
		found = found || a.Auth != "" || a.Username != "" || a.IdentityToken != "" || a.RegistryToken != ""
	}
	if !found {
		return errors.New("it has no credentials in auths, and names no helper in credHelpers or credsStore")
	}
	return nil
}

// syncDockerAuth writes the credentials file of a node into its TLS
// directory, and reports whether it did. The driver reads the file for each
// image that it pulls, so new credentials need no restart of the agent.
func syncDockerAuth(conn connector.Connector, paths *storage.ResolvedPaths, node *config.NodeConfig, files map[string][]byte) (bool, error) {
	file := node.ClientSettings.DockerAuthFile()
	if file == "" {
		return false, nil
	}
	return connector.SyncFile(conn, joinPath(paths, paths.TLSDir, dockerAuthFile), files[file], 0o600)
}

// removeDockerAuth removes the credentials file from a node whose settings
// have none any more. It runs once the agent with the new configuration runs:
// until then the driver reads the file that the old one names.
func removeDockerAuth(conn connector.Connector, paths *storage.ResolvedPaths, node *config.NodeConfig) error {
	if node.ClientSettings.DockerAuthFile() != "" {
		return nil
	}
	return removeTLSFile(conn, paths, dockerAuthFile)
}
