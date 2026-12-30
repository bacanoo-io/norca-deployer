// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// What the agent of a client uses that somebody joined by hand. pki send-ca writes over these files,
// and a rotation goes on because the client has them. So it is not enough that the files are there:
// they have to be those that the agent loads.

// joinedAgent is the configuration of such an agent, as far as it matters here.
type joinedAgent struct {
	ca, cert, key string
	region        string
	// dataDir, stateDir and port are empty when the configuration does not have them.
	dataDir, stateDir string
	port              int
	// servers are the names and addresses under which it looks for its servers.
	servers []string
	// tls: the HTTP API has TLS.
	tls bool
	// server: the agent is a server too.
	server bool
	// command is what the service gives the agent.
	command service.AgentCommand
	// unread is why nobody can read the configuration. The files are those of the plan then, and
	// nobody knows whether the agent uses them.
	unread string
}

func (a *joinedAgent) env(plan *config.DeploymentPlan) map[string]string {
	scheme := "http"
	if a.tls || a.unread != "" {
		scheme = "https"
	}
	return map[string]string{
		"NORCA_REGION": plan.Metadata.Region,
		"NORCA_ADDR":   fmt.Sprintf("%s://127.0.0.1:%d", scheme, cmp.Or(a.port, plan.Network.Ports.HTTP)),
		"NORCA_CACERT": a.ca, "NORCA_CLIENT_CERT": a.cert, "NORCA_CLIENT_KEY": a.key,
	}
}

var (
	errPathsOfIt      = errors.New("set path, cert_path and key_path of the client in the plan")
	errNoAgentsConfig = errors.New("it is no configuration of an agent")
)

// add reads a file of the configuration, which goes before those that were read. It understands only
// values that are written out, as the agent has no others.
func (a *joinedAgent) add(data []byte) (err error) {
	defer func() {
		if recover() != nil { // the decoder does that for some texts
			err = errNoAgentsConfig
		}
	}()
	// Blocks and not lists of them: the decoder takes a block with a list in it, such as servers, for
	// several values otherwise. A block that is there twice is read twice into the same place.
	var conf struct {
		Region  string `hcl:"region"`
		DataDir string `hcl:"data_dir"`
		Ports   struct {
			HTTP int `hcl:"http"`
		} `hcl:"ports"`
		Client struct {
			StateDir string   `hcl:"state_dir"`
			Servers  []string `hcl:"servers"`
			Join     struct {
				Start []string `hcl:"start_join"`
				Retry []string `hcl:"retry_join"`
			} `hcl:"server_join"`
		} `hcl:"client"`
		Server struct {
			Enabled bool `hcl:"enabled"`
		} `hcl:"server"`
		TLS struct {
			HTTP bool   `hcl:"http"`
			CA   string `hcl:"ca_file"`
			Cert string `hcl:"cert_file"`
			Key  string `hcl:"key_file"`
		} `hcl:"tls"`
	}
	if hcl.Unmarshal(data, &conf) != nil {
		return errNoAgentsConfig // the error could have a secret of the file
	}
	a.region, a.dataDir = cmp.Or(conf.Region, a.region), cmp.Or(conf.DataDir, a.dataDir)
	a.port, a.stateDir = cmp.Or(conf.Ports.HTTP, a.port), cmp.Or(conf.Client.StateDir, a.stateDir)
	a.servers = append(a.servers, slices.Concat(conf.Client.Servers, conf.Client.Join.Start, conf.Client.Join.Retry)...)
	a.server = a.server || conf.Server.Enabled
	t := conf.TLS
	a.ca, a.cert, a.key = cmp.Or(t.CA, a.ca), cmp.Or(t.Cert, a.cert), cmp.Or(t.Key, a.key)
	a.tls = a.tls || t.HTTP
	return nil
}

// loadedAgent reads the configuration that the service gives its agent, in the order of the agent:
// a later file goes before an earlier one, and a flag before all files.
func loadedAgent(t *target) (*joinedAgent, error) {
	command, err := service.LoadedCommand(t.conn, t.facts.Init)
	if err != nil {
		return nil, err
	}
	a := &joinedAgent{command: command}
	for _, place := range command.Configs {
		files, err := agentConfigFiles(t, place)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			data, err := t.conn.ReadFile(file)
			if err != nil {
				return nil, fmt.Errorf("%s cannot be read: %w", file, err)
			}
			if err := a.add(data); err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
		}
	}
	a.region = cmp.Or(command.Region, a.region, "global") // as the agent does without one
	a.dataDir, a.stateDir = cmp.Or(command.DataDir, a.dataDir), cmp.Or(command.StateDir, a.stateDir)
	a.server = a.server || command.Server
	if command.Servers != "" {
		a.servers = append(a.servers, strings.Split(command.Servers, ",")...)
	}
	return a, nil
}

const configPosix = `if [ -d "$norca_config" ]; then
  for norca_file in "$norca_config"/*.hcl "$norca_config"/.*.hcl "$norca_config"/*.json "$norca_config"/.*.json; do
    if [ -f "$norca_file" ]; then printf 'norca-config %s\n' "$norca_file"; fi
  done
elif [ -f "$norca_config" ]; then printf 'norca-config %s\n' "$norca_config"
else echo norca-none; fi
echo norca-end`

const configWindows = `if (Test-Path -PathType Container -LiteralPath $config) {
  Get-ChildItem -Force -File -LiteralPath $config | Where-Object { $_.Name -cmatch '\.(hcl|json)$' } | ForEach-Object { 'norca-config ' + $_.FullName }
} elseif (Test-Path -PathType Leaf -LiteralPath $config) { 'norca-config ' + $config } else { 'norca-none' }
'norca-end'`

// agentConfigFiles are the files of one -config, which can be a directory, in the order of the agent.
func agentConfigFiles(t *target, place string) ([]string, error) {
	if !wholePath(t, place) {
		return nil, fmt.Errorf("the service names its configuration without the whole path: %s", place)
	}
	var out string
	var err error
	if t.isWindows() {
		out, err = connector.Query(t.conn, windowsStops+"$config = "+connector.PSQuote(place)+"\n"+configWindows)
	} else {
		out, err = connector.QueryStdout(t.conn, "norca_config="+connector.ShellQuote(place)+"\n"+configPosix)
	}
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read: %w", place, err)
	}
	var files []string
	ended := false
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		if line == "norca-none" {
			return nil, fmt.Errorf("the configuration %s is not there", place)
		}
		ended = ended || line == "norca-end"
		if file, ok := strings.CutPrefix(line, "norca-config "); ok && !leftByAnEditor(file) {
			files = append(files, file)
		}
	}
	if !ended {
		return nil, fmt.Errorf("%s cannot be read: the answer has no end", place)
	}
	slices.Sort(files)
	return files, nil
}

// leftByAnEditor says that the agent leaves a file of a directory out.
func leftByAnEditor(file string) bool {
	name := file[strings.LastIndexAny(file, `/\`)+1:]
	return strings.HasPrefix(name, ".#")
}

func wholePath(t *target, p string) bool {
	if t.isWindows() {
		return len(p) > 3 && p[1] == ':'
	}
	return strings.HasPrefix(p, "/")
}

// findAgent finds what the agent of a client uses, and refuses a machine that is another one than
// the plan says.
func (r *Runner) findAgent(t *target, c *config.CACopyConfig) (*joinedAgent, error) {
	running, err := service.RunningCommands(t.conn, t.isWindows())
	if err != nil {
		return nil, err
	}
	if len(running) > 1 {
		return nil, fmt.Errorf("%d agents of Norca run there, and nobody can tell which one is the client", len(running))
	}
	a, err := loadedAgent(t)
	if err != nil {
		if c.Path == "" {
			return nil, fmt.Errorf("its files cannot be found: %w: %w", err, errPathsOfIt)
		}
		return &joinedAgent{ca: c.Path, cert: c.CertPath, key: c.KeyPath, unread: err.Error()}, nil
	}
	switch {
	case len(running) == 1 && !running[0].Equal(a.command):
		return nil, fmt.Errorf("the agent that runs has another configuration than the service %s would give it now. Restart it first", service.Name)
	case a.server:
		return nil, errors.New("its agent is a server too. A server belongs into the inventory of the plan")
	case a.region != r.plan.Metadata.Region:
		return nil, fmt.Errorf("its agent is in the region %q, and this is the plan of %q", a.region, r.plan.Metadata.Region)
	case !wholePath(t, a.ca) || !wholePath(t, a.cert) || !wholePath(t, a.key):
		return nil, errors.New("the configuration of its agent does not have whole paths in tls.ca_file, cert_file and key_file")
	}
	return a, nil
}

// samePlaces refuses a client whose agent uses other files than the plan says. Links count as what
// they lead to.
func (a *joinedAgent) samePlaces(files remoteFiles, c *config.CACopyConfig) error {
	if a.unread != "" || c.Path == "" {
		return nil
	}
	for _, p := range []struct{ key, plan, agent string }{{"path", c.Path, a.ca}, {"cert_path", c.CertPath, a.cert}, {"key_path", c.KeyPath, a.key}} {
		if p.plan == p.agent {
			continue
		}
		planned, err := files.look(p.plan)
		if err == nil {
			var used remoteFile
			if used, err = files.look(p.agent); err == nil && planned.path == used.path {
				continue
			}
		}
		return fmt.Errorf("its agent uses %s, and %s in the plan is %s", p.agent, p.key, p.plan)
	}
	return nil
}

// fitsPlan says why nobody can tell that an agent belongs to the cluster of the plan, nil when one of
// the servers of its configuration is one of the plan. seen are the addresses that the servers have
// of each other. One is enough: the others can be servers from before.
func (a *joinedAgent) fitsPlan(plan *config.DeploymentPlan, seen []string) error {
	if a.unread != "" {
		return fmt.Errorf("nobody can read its configuration, which would say who its servers are: %s", a.unread)
	}
	names := map[string]bool{}
	add := func(list ...string) {
		for _, s := range list {
			names[hostOf(s)] = true
		}
	}
	add(seen...)
	for i := range plan.Inventory.Masters {
		m := &plan.Inventory.Masters[i]
		add(m.Host, m.Hostname, m.ClusterAddress)
	}
	if p := plan.Security.PKI; p != nil {
		add(p.ServerAdditionalDNSSANs...)
		add(p.ServerAdditionalIPSANs...)
	}
	delete(names, "")
	switch {
	case len(a.servers) == 0:
		return errors.New("its configuration names no server")
	case !slices.ContainsFunc(a.servers, func(s string) bool { return names[hostOf(s)] }):
		return fmt.Errorf("its configuration names the servers %s, and none of them is one of this plan", someNames(a.servers, machinesNamed))
	}
	return nil
}

// hostOf is an address or a name without its port.
func hostOf(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if host, _, err := net.SplitHostPort(s); err == nil {
		return host
	}
	return strings.Trim(s, "[]")
}

var nodeIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// nodeID reads the ID that the agent has in the cluster, "" when nobody can.
func (a *joinedAgent) nodeID(t *target) string {
	dir := a.stateDir
	if dir == "" && a.dataDir != "" {
		dir = joinPath(t.paths, a.dataDir, "client")
	}
	if dir == "" {
		return ""
	}
	data, err := t.conn.ReadFile(joinPath(t.paths, dir, "client-id"))
	if id := strings.TrimSpace(string(data)); err == nil && nodeIDRe.MatchString(id) {
		return strings.ToLower(id)
	}
	return ""
}

// findProgram finds the norca program, which asks the agent.
func findProgram(t *target) error {
	name := "norca"
	if t.isWindows() {
		name = "norca.exe"
	}
	there, err := t.conn.FileExists(joinPath(t.paths, t.paths.BinDir, name))
	if err != nil || there {
		return err
	}
	if !t.isWindows() {
		out, _ := connector.QueryStdout(t.conn, "command -v norca")
		if found := strings.TrimSpace(out); strings.HasPrefix(found, "/") && path.Base(found) == name && !strings.Contains(found, "\n") {
			paths := *t.paths
			paths.BinDir = path.Dir(found)
			t.paths = &paths
			return nil
		}
	}
	return fmt.Errorf("the program %s is not in %s, and without it nobody can tell whether the agent comes back (nothing was changed there)", name, t.paths.BinDir)
}

// onlyClient says that the agent that answers is a client and no server. The answer has a part for
// each of them that runs.
func (c *remoteCLI) onlyClient() error {
	status, body, err := c.api(reads, http.MethodGet, "/v1/agent/health", nil)
	if err != nil {
		return fmt.Errorf("its agent does not answer. Start it first: %w", err)
	}
	var health struct {
		Client, Server *struct {
			Ok bool `json:"ok"`
		}
	}
	switch {
	case json.Unmarshal([]byte(body), &health) != nil:
		return fmt.Errorf("its agent does not say what it is (HTTP %d)", status)
	case health.Server != nil:
		return errors.New("a server of Norca runs there. A server belongs into the inventory of the plan")
	case health.Client == nil:
		return errors.New("its agent is no client")
	}
	return nil
}

// leader asks for the leader of the region. A client has to ask a server for it over its own
// connection. So an answer says that the client and the servers trust each other.
func (c *remoteCLI) leader() (string, error) {
	status, body, err := c.api(reads, http.MethodGet, "/v1/status/leader", nil)
	if err != nil || status != http.StatusOK {
		return "", apiError("the leader", status, body, err)
	}
	var leader string
	if json.Unmarshal([]byte(body), &leader) != nil || leader == "" {
		return "", errors.New(seesNoLeader)
	}
	return leader, nil
}
