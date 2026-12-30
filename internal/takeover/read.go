// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package takeover reads a cluster that runs and that this deployer has no plan
// for, and makes a plan of it.
//
// Read collects what the machines have, ParseAgentConfig puts the files of an agent
// together, and Map turns the settings of the agents into the fields of a plan.
// Nothing here changes a machine.
package takeover

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Options say which cluster is read and how its machines are reached.
type Options struct {
	// Servers are SSH addresses of servers. The first one that answers gives the
	// lists of the cluster.
	Servers []string
	// Connection is the login of all machines, in the form of the plan, so that it
	// can go there as it is. It can name one of Bastions.
	Connection config.ConnectionConfig
	Bastions   []config.BastionConfig
	// Nodes are SSH addresses by the names of the nodes, for those that are not
	// reached on their address in the cluster.
	Nodes map[string]string
	// Token is the ACL token, "" for a cluster without ACL.
	Token string
	// Limit is how long one answer of a machine may take, 0 for DefaultLimit.
	Limit time.Duration
}

// DefaultLimit is Options.Limit when it is not set.
const DefaultLimit = 30 * time.Second

// Connect logs in to the machine of a node, which has a host, a platform and a
// connection.
type Connect func(ctx context.Context, node *config.NodeConfig) (connector.Connector, error)

// The roles of a node.
const (
	RoleServer = "server"
	RoleClient = "client"
)

// Cluster is a region as it runs.
type Cluster struct {
	Region string
	// Nodes are the servers and then the clients, each group by name.
	Nodes []Node
	// Connection and Bastions are those of the options.
	Connection config.ConnectionConfig
	Bastions   []config.BastionConfig
	Releases   []Release
	// Bindings are the Variables with the status of a GitOps daemon.
	Bindings []string
	// Waits is what every apply leaves out, and the commands that end that: engine.Waiting.
	Waits []string
	// LinkCA: the region has a link CA, which a link root signed.
	LinkCA bool
	// Scaling is what the Variable of node scaling says, nil without one.
	Scaling *Scaling
	// Notes are what an operator must know: what could not be read, and what needs
	// a look before the cluster is taken over.
	Notes []string
}

// Scaling are the values of a plan that the Variable of node scaling has. Boot: the machines
// are installed at their first boot.
type Scaling struct {
	Namespace, Validity, TrustDomain, JoinBinary string
	Boot                                         bool
}

// Release is a release of Rigger. Owner is what installed it, "" for a person.
type Release struct{ Namespace, Name, Owner string }

// Node is a server or a client.
type Node struct {
	// Name is the name of the agent.
	Name string
	// Address is where the machine is reached over SSH, and ClusterAddress where
	// the others in the cluster reach it.
	Address, ClusterAddress string
	// Role is RoleServer or RoleClient. A server that runs a client too is a server.
	Role string
	// ServerID and ClientID are the IDs that the cluster has for it.
	ServerID, ClientID   string
	NodePool, Datacenter string
	// Drivers are the drivers of the client by the names that they give themselves, also
	// those that find nothing to run on the machine. It is nil when the cluster does not
	// say them.
	Drivers []string
	// Platform is linux or windows.
	Platform string
	Facts    *host.Facts
	Service  Service
	// Config are the files of the agent in the order in which it reads them. The
	// last one is argumentsFile when the service has settings in its arguments.
	Config []ConfigFile
	// CA is the file with the CA of the cluster, "" without TLS.
	CA string
	// Cert is the certificate of the agent, "" without TLS or when it was not read.
	Cert    string
	Version string
	// GossipKey is the key that a server uses for the gossip, "" without one or when it is
	// not known. It is a secret. The agent keeps it in a file, and that of the
	// configuration can be older.
	GossipKey string
	// BackupStores are the logins and the CAs of the S3 destinations of the backups of a server,
	// by the names of the destinations.
	BackupStores map[string]*BackupStore
	// CNI is the version of the CNI plugins, "" for none.
	CNI string
	// Storage are the file systems that the deployer made or adopted on the machine, and Disks what
	// disks it has, when it has one of these.
	Storage []disks.Entry
	Disks   []disks.Disk
	// DataOn is the file system with the data, when it is not that of the system and the deployer
	// did not make it, and else "".
	DataOn string
	// Scaled: node scaling made the machine, and nobody connects to it.
	Scaled bool
	// Error is why the machine was not read, "" when it was.
	Error string

	// ownClientID is the ID of the client on the machine, also when the cluster has the
	// client as another node.
	ownClientID string
	// notes are what the operator has to know of the machine.
	notes []string
	// dirs knows the directories of the machine. nil says that nobody asked.
	dirs *ownDirs
}

// RefusedError is a cluster that cannot be taken over as it is.
type RefusedError struct{ Reasons []string }

func (e *RefusedError) Error() string {
	return "this cluster cannot be taken over as it is:\n  - " + strings.Join(e.Reasons, "\n  - ")
}

const (
	// nodesAtOnce is how many machines are read at a time.
	nodesAtOnce = 20
	// pageOfNodes is how many nodes one answer of the servers has.
	pageOfNodes = 500
	// scaledFilter finds the machines that node scaling made.
	scaledFilter = `Meta["norca.node_group"] is not empty`
)

// Read reads a cluster. A machine that cannot be read is in the result with the
// reason; without a server that answers there is no result. It returns a
// *RefusedError for a cluster that cannot be taken over.
func Read(ctx context.Context, o Options, connect Connect) (*Cluster, error) {
	if len(o.Servers) == 0 {
		return nil, errors.New("no server is given")
	}
	r := &run{ctx: ctx, options: o, connect: connect}
	r.options.Limit = cmp.Or(o.Limit, DefaultLimit)
	c := &Cluster{Connection: o.Connection, Bastions: o.Bastions}

	// The servers that the operator gave, in the order of the options.
	var given []*machine
	var first *machine // that gave the lists
	var lists *lists
	var errs []error
	for _, s := range o.Servers {
		m := r.read(s, "")
		defer m.close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		given = append(given, m)
		m.askRestore()
		if m.restore != nil {
			return nil, &RefusedError{[]string{m.restoreRuns()}}
		}
		if m.Error == "" && lists == nil {
			var err error
			if lists, err = r.lists(m); err == nil {
				first = m
				continue
			}
			if _, ok := errors.AsType[*RefusedError](err); ok || ctx.Err() != nil {
				return nil, cmp.Or(ctx.Err(), err)
			}
			errs = append(errs, fmt.Errorf("%s of the options was not read: %w", s, err))
		} else if m.Error != "" {
			errs = append(errs, fmt.Errorf("%s of the options was not read: %s", s, m.Error))
		}
	}
	if lists == nil {
		return nil, fmt.Errorf("no server can be asked for the cluster: %w", errors.Join(errs...))
	}
	c.Region, c.Releases, c.Bindings, c.Notes = lists.region, lists.releases, lists.bindings, lists.notes
	c.LinkCA, c.Scaling, c.Waits = lists.linkCA, lists.scaling, lists.waits
	c.Nodes = lists.nodes
	for _, err := range errs {
		c.Notes = append(c.Notes, fmt.Sprintf("the server %v", err))
	}
	if err := c.foreign(given, first); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(o.Nodes)) {
		if !slices.ContainsFunc(c.Nodes, func(n Node) bool { return n.Name == name }) {
			return nil, fmt.Errorf("an address is given for %q, but the cluster has no node with this name", name)
		}
	}

	var wg sync.WaitGroup
	slots := make(chan struct{}, nodesAtOnce)
	restores := make([]string, len(c.Nodes))
	for i := range c.Nodes {
		n := &c.Nodes[i]
		if n.Scaled {
			continue
		}
		n.Address = cmp.Or(o.Nodes[n.Name], n.Address)
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			m := givenOf(given, n)
			if m == nil {
				m = r.read(n.Address, n.Platform)
				defer m.close()
				if n.Role == RoleServer { // a client that was a server once can have an old note
					m.askRestore()
				}
			}
			if m.restore != nil && m.restore.Region == c.Region { // the address can lead to another cluster
				restores[i] = m.restoreRuns()
			}
			n.take(m, c.Region)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if restores = slices.DeleteFunc(restores, func(s string) bool { return s == "" }); len(restores) > 0 {
		return nil, &RefusedError{restores}
	}
	c.oneName()
	for _, n := range c.Nodes {
		c.Notes = append(c.Notes, n.notes...)
	}
	return c, c.refused()
}

// givenOf is the machine of a server that was read already.
func givenOf(given []*machine, n *Node) *machine {
	for _, m := range given {
		if m.Error == "" && m.ServerID != "" && m.ServerID == n.ServerID {
			return m
		}
	}
	return nil
}

// take gives a node what its machine has. The address can lead to another machine, for
// example behind a gateway, and also to one of another cluster. Names are the same in
// many clusters, so the IDs decide.
func (n *Node) take(m *machine, region string) {
	missing := n.ServerID != "" && m.ServerID == "" || n.ClientID != "" && m.ClientID == ""
	switch own := regionOf(m.tree); {
	case m.Error != "":
		n.Error = m.Error
	case m.Name != n.Name && !(m.windows && strings.EqualFold(m.Name, n.Name)): // the letters are no other name there
		n.Error = fmt.Sprintf("the machine at %s runs the agent %s, and not this one", m.Address, m.Name)
	case own != region:
		n.Error = fmt.Sprintf("the agent %s at %s is one of the region %s, and not of %s", m.Name, m.Address, own, region)
	case missing:
		n.Error = fmt.Sprintf("the agent %s at %s does not say its ID (%s), so nobody knows if it is the one of this cluster", m.Name, m.Address, m.idFiles())
	case n.ServerID != "" && n.ServerID != m.ServerID, n.ClientID != "" && n.ClientID != m.ClientID, n.ServerID == "" && n.ClientID == "":
		n.Error = fmt.Sprintf("the agent %s at %s has another ID than %s has in the cluster. It is one of another cluster, or a new one", m.Name, m.Address, n.Name)
	default:
		n.Address, n.Platform, n.Facts, n.Service, n.Config, n.CA, n.CNI = m.Address, m.Platform, m.Facts, m.Service, m.Config, m.CA, m.CNI
		n.GossipKey, n.BackupStores, n.Cert, n.notes, n.dirs = m.GossipKey, m.BackupStores, m.Cert, m.notes, m.dirs
		n.Storage, n.Disks, n.DataOn = m.Storage, m.Disks, m.DataOn
		n.ownClientID = m.ClientID
	}
}

// foreign refuses servers of the options that are not in the cluster of the first one.
func (c *Cluster) foreign(given []*machine, first *machine) error {
	var reasons []string
	for _, m := range given {
		if m.Error != "" || slices.ContainsFunc(c.Nodes, func(n Node) bool { return n.ServerID != "" && n.ServerID == m.ServerID }) {
			continue
		}
		reason := fmt.Sprintf("the server %s (%s) is not in the cluster of the server %s", m.Address, m.Name, first.Address)
		switch {
		case m.ServerID == "":
			reason = fmt.Sprintf("the server %s (%s) does not say its ID (%s), so nobody knows if it is one of this cluster", m.Address, m.Name, m.idFiles())
		case slices.ContainsFunc(c.Nodes, func(n Node) bool { return n.Role == RoleServer && n.Name == m.Name }):
			reason += ", which has another one with this name"
		}
		reasons = append(reasons, reason+". A plan is one region: import each one alone")
	}
	if len(reasons) > 0 {
		return &RefusedError{reasons}
	}
	return nil
}

// oneName looks for nodes with one name. A server and a client can be one machine that
// tells the others two addresses: its own ID of the client says so. For the others nobody
// can say which one a plan means, so all of them get an error.
func (c *Cluster) oneName() {
	byName := map[string][]*Node{}
	joined := map[*Node]bool{}
	for i := range c.Nodes {
		n := &c.Nodes[i]
		if s := byName[n.Name]; len(s) > 0 && s[0].Role == RoleServer && s[0].ClientID == "" && s[0].ownClientID != "" && s[0].ownClientID == n.ClientID {
			s[0].ClientID, s[0].NodePool, s[0].Scaled, s[0].Drivers = n.ClientID, n.NodePool, n.Scaled, n.Drivers
			joined[n] = true
			continue
		}
		byName[n.Name] = append(byName[n.Name], n)
	}
	for _, same := range byName {
		for i, n := range same {
			var others []string
			for j, o := range same {
				if j != i {
					others = append(others, fmt.Sprintf("the %s at %s with the ID %s", o.Role, o.ClusterAddress, cmp.Or(o.ServerID, o.ClientID)))
				}
			}
			if len(others) > 0 {
				n.Error = fmt.Sprintf("the cluster has another node with this name: %s. Give each agent a name of its own", strings.Join(others, ", "))
			}
		}
	}
	var nodes []Node
	for i := range c.Nodes {
		if !joined[&c.Nodes[i]] {
			nodes = append(nodes, c.Nodes[i])
		}
	}
	c.Nodes = nodes
}

// refused is what an apply would do harm to.
func (c *Cluster) refused() error {
	var reasons []string
	for _, n := range c.Nodes {
		switch {
		case n.Error != "" || n.Scaled || n.Service.Name == "norca":
		case n.Service.Name == "":
			reasons = append(reasons, fmt.Sprintf("%s: no service runs the agent, and an apply would start a second one. Run it as the service norca first", n.Name))
		default:
			reasons = append(reasons, fmt.Sprintf("%s: the service of the agent is %s and not norca, and an apply would start a second one. Rename the service first", n.Name, n.Service.Name))
		}
	}
	if what := c.rotation(); what != "" {
		reasons = append(reasons, what+". This is so in the middle of a rotation of the CA, and an apply would cut nodes off. End the rotation first. "+
			"With the directory of the plan that began it, run norca-deployer apply there until norca-deployer pki rotate-ca --show says that no rotation runs. "+
			"Without that directory, do the rest by hand: give the CA file with all CAs to each node, then each node a certificate of the CA that stays, and at the end a CA file with only that one. "+
			"Restart the agents one after the other after each of the three. "+
			"Or the file has a chain, for example a root and an intermediate CA, and no rotation runs. The deployer can use only one CA: "+
			"give each node a certificate of one CA that signs directly, and a CA file with that one alone")
	}
	if len(reasons) > 0 {
		return &RefusedError{reasons}
	}
	return nil
}

// rotation says what shows a rotation of the CA that did not end, "" without one. An apply gives
// all nodes one CA, and a node with a certificate of the other one is cut off then.
func (c *Cluster) rotation() string {
	different := map[string]bool{}
	var several []string
	for _, n := range c.Nodes {
		mine := map[string]bool{}
		for block, rest := pem.Decode([]byte(n.CA)); block != nil; block, rest = pem.Decode(rest) {
			mine[string(block.Bytes)] = true
		}
		maps.Copy(different, mine)
		if len(mine) > 1 {
			several = append(several, n.Name)
		}
	}
	switch {
	case len(several) == 1:
		return "The node " + several[0] + " trusts several CAs"
	case len(several) > 1:
		return "The nodes " + someNodes(several) + " trust several CAs"
	case len(different) > 1:
		return fmt.Sprintf("The nodes have %d different CAs", len(different))
	}
	return ""
}

// run is one call of Read.
type run struct {
	ctx     context.Context
	options Options
	connect Connect
}

// machine is a machine that was read, with its connection. Its Name is what its own
// agent says.
type machine struct {
	Node

	conn connector.Connector
	// login is the connection below the preview, which conn leaves open.
	login   connector.Connector
	windows bool
	tree    *yaml.Node
	// forgotten are the entries of the record of the file systems that nothing uses.
	forgotten []string
	// restore closed the RPC port of the machine, nil without one.
	restore *firewall.Closed
}

// close ends the connection. It waits for the removal of the token, which goes on in the
// background after an abort.
func (m *machine) close() {
	if m.login != nil {
		_ = m.login.Close()
	}
}

// askRestore asks a server whether a restore closed its RPC port. Such a server is alone, and nobody
// knows yet which state it gets. It is also asked when it was not read: its agent may be stopped.
func (m *machine) askRestore() {
	if m.conn == nil {
		return
	}
	var err error
	if m.restore, err = firewall.ReadClosed(m.conn, m.windows); err != nil {
		m.Error = strings.TrimPrefix(m.Error+"; "+err.Error(), "; ")
	}
}

// restoreRuns says why the cluster of the machine is not taken over now, and what ends that.
func (m *machine) restoreRuns() string {
	dataDir, note := "DATA_DIR", ".\n  DATA_DIR is the data directory of the agent"
	if s := child(m.tree, "data_dir"); s != nil && s.Value != "" {
		dataDir, note = m.inDir(s.Value), ""
	}
	return fmt.Sprintf("%s, closed the RPC port of the server %s, and it has to end before an import.\n"+
		"  It goes on from its own directory: run `norca-deployer restore` there again. If it has ended, run `norca-deployer apply` there, which opens the port.\n"+
		"  To end it without that directory, %s%s",
		m.restore.Restore, m.Address, m.restore.EndByHand(service.For(m.windows).StopCommand(), dataDir), note)
}

// open logs in and looks what the machine is. Without a platform both are tried: a
// command for one says nothing on the other.
func (r *run) open(m *machine, address, platform string) error {
	node := &config.NodeConfig{Host: address, Platform: cmp.Or(platform, "linux"), Connection: r.options.Connection}
	login := func() error {
		limit := connector.NewCountdown(r.options.Limit)
		conn, err := connector.Limited(r.ctx, limit, func() (connector.Connector, error) { return r.connect(r.ctx, node) })
		if err != nil {
			return err
		}
		m.login = connector.Limit(r.ctx, conn, r.options.Limit)
		m.conn = connector.Preview(m.login)
		return nil
	}
	if err := login(); err != nil {
		return err
	}
	var first error
	if node.Platform == "linux" {
		facts, _, err := host.Probe(m.conn, node)
		if err == nil {
			if err := facts.ChooseEscalation(node.Connection.Become, node.Connection.BecomeMethod); err != nil {
				return err
			}
			if err := connector.SetEscalation(m.conn, connector.Escalation(facts.Escalation)); err != nil {
				return err
			}
			m.Platform, m.Facts = "linux", facts
			return facts.Check()
		}
		if platform != "" || r.ctx.Err() != nil {
			return err
		}
		first = err
		m.close()
		m.conn, m.login = nil, nil
		node.Platform = "windows"
		if err := login(); err != nil {
			return first
		}
	}
	out, err := connector.Query(m.conn, "$env:PROCESSOR_ARCHITECTURE")
	arch := map[string]string{"amd64": "amd64", "arm64": "arm64"}[strings.ToLower(strings.TrimSpace(out))]
	if err != nil || arch == "" {
		return cmp.Or(first, err, errors.New("the machine does not say what it is"))
	}
	m.windows, m.Platform, m.Facts = true, "windows", host.Windows(arch)
	return nil
}

// read reads the machine at an address. Its Error says why it could not.
func (r *run) read(address, platform string) *machine {
	m := &machine{Address: address}
	if err := r.fill(m, address, platform); err != nil {
		m.Error = err.Error()
	}
	return m
}

func (r *run) fill(m *machine, address, platform string) error {
	if address == "" {
		return errors.New("the cluster has no address of it")
	}
	if err := r.open(m, address, platform); err != nil {
		return err
	}
	agents, err := readAgents(m.conn, m.windows)
	switch {
	case err != nil:
		return err
	case len(agents.agents) == 0:
		return errors.New("no agent of Norca runs on the machine. Start it, or leave the node out")
	case len(agents.agents) > 1:
		return fmt.Errorf("%d agents of Norca run on the machine, and a plan has one for each", len(agents.agents))
	}
	m.Service = agents.agents[0]
	if in := m.Service.startIn; in != "" {
		return fmt.Errorf("the drop-in %s sets ExecStart, which wins over the service of the deployer, and an apply would change nothing that the agent starts with. "+
			"Put its command into the unit of the service, remove the drop-in and restart the agent", in)
	}
	paths, more, err := arguments(m.Service.Args, m.Service.dir)
	if err != nil {
		return err
	}
	for _, p := range paths {
		files, err := m.files(p)
		if err != nil {
			return err
		}
		m.Config = append(m.Config, files...)
	}
	if more != nil {
		m.Config = append(m.Config, *more)
	}
	if m.tree, err = ParseAgentConfig(m.Config); err != nil {
		return err
	}
	if err := m.readStorage(); err != nil {
		return err
	}
	if err := m.askDirs(); err != nil {
		return err
	}
	m.Name = agents.host
	if n := child(m.tree, "name"); n != nil && n.Value != "" {
		m.Name = n.Value
	}
	m.ServerID, m.ClientID = m.ids()
	m.gossipKey()
	m.storageNotes()
	m.askMounts()
	m.backupStores()
	// The files of an agent without TLS can be old ones.
	tls := child(m.tree, "tls")
	if !isTrue(child(tls, "http")) && !isTrue(child(tls, "rpc")) {
		tls = nil
	}
	if n := child(tls, "ca_file"); n != nil && n.Value != "" {
		data, err := m.conn.ReadFile(m.inDir(n.Value))
		if err != nil {
			return fmt.Errorf("the CA of the cluster: %w", err)
		}
		m.CA = string(data)
	}
	if n := child(tls, "cert_file"); n != nil && n.Value != "" {
		data, err := m.conn.ReadFile(m.inDir(n.Value))
		if err != nil {
			m.notes = append(m.notes, fmt.Sprintf("the certificate of %s was not read, so nobody knows its names: %v", m.Name, err))
		}
		if m.Cert = string(data); err == nil && m.certificate() == nil {
			m.notes = append(m.notes, fmt.Sprintf("the certificate of %s was not read, so nobody knows its names: %s has none that can be read", m.Name, n.Value))
		}
	}
	if !m.windows && isTrue(child(child(m.tree, "client"), "enabled")) {
		m.CNI, err = m.cniVersion()
	}
	return err
}

// askDirs asks what is in the directories of the agent, and in those that an apply gives the node
// instead. It refuses a data directory that is not one of Norca alone: this one cannot get another
// place in the plan, because the agent would start there without its state.
func (m *machine) askDirs() error {
	m.dirs = dirsOf(&m.Node, m.tree)
	if err := m.dirs.askAll(m.dirsToAsk(m.tree), m.askOnce); err != nil {
		return fmt.Errorf("the directories of the agent: %w", err)
	}
	data := agentDirs(&m.Node, m.tree).DataDir
	if data == "" {
		return nil // the agent does not start so
	}
	if why := m.dirs.notOwn(data); why != "" {
		return fmt.Errorf("data_dir: %s. An apply would close this directory for all others. Move what is not of Norca to another place. "+
			"Or stop the agent, move its data into a directory of its own, set data_dir and start the agent. Then import the cluster again", why)
	}
	return nil
}

// askOnce asks the machine about directories. A command line of Windows is short, so the question goes
// there in parts when it is a long one.
func (m *machine) askOnce(list, places []string) ([]*dirAnswer, error) {
	question, query := dirsLinux(list, places), connector.QueryStdout
	if m.windows {
		question, query = dirsWindows(list, places), connector.Query
		if len(list)+len(places) > 1 && len(connector.PowerShellCommand(question)) > longestWindowsLine {
			half := func(paths []string) int { return (len(paths) + 1) / 2 }
			first, err := m.askOnce(list[:half(list)], places[:len(places)/2])
			if err != nil {
				return nil, err
			}
			second, err := m.askOnce(list[half(list):], places[len(places)/2:])
			if err != nil {
				return nil, err
			}
			// The answers for the list come before those for the places.
			return slices.Concat(first[:half(list)], second[:len(list)/2], first[half(list):], second[len(list)/2:]), nil
		}
	}
	out, err := query(m.conn, question)
	if err != nil {
		return nil, err
	}
	return parseDirs(out, len(list)+len(places))
}

// longestWindowsLine is a little less than the 8191 characters that cmd.exe takes.
const longestWindowsLine = 8000

// dirsToAsk are the directories of a node that a plan can have for it.
func (n *Node) dirsToAsk(tree *yaml.Node) []string {
	at := agentDirs(n, tree)
	usual := usualDirs(n.Platform == "windows")
	res := []string{at.DataDir, at.AppsDir}
	for _, rule := range dirRules {
		res = append(res, *rule.of(&at), *rule.of(usual))
	}
	return res
}

// scalarsOf are the single values of a value.
func scalarsOf(n *yaml.Node) []string {
	if n.Kind == yaml.ScalarNode {
		return []string{n.Value}
	}
	var res []string
	for _, c := range n.Content {
		res = append(res, scalarsOf(c)...)
	}
	return res
}

// gossipKey finds the key that a server uses for the gossip. The agent makes its key ring
// of server.encrypt at the first start, and never looks at that again.
func (m *machine) gossipKey() {
	s, data := child(m.tree, "server"), child(m.tree, "data_dir")
	if !isTrue(child(s, "enabled")) || data == nil {
		return
	}
	configured := ""
	if key := child(s, "encrypt"); key != nil {
		configured = key.Value
	}
	path := joinDir(joinDir(m.inDir(data.Value), "server"), "serf.keyring")
	text, err := m.conn.ReadFile(path)
	missing := errors.Is(err, os.ErrNotExist) || err == nil && len(text) == 0
	if missing && configured == "" {
		return
	}
	var keys []string
	if err != nil || json.Unmarshal(text, &keys) != nil || len(keys) == 0 || keys[0] == "" {
		m.notes = append(m.notes, fmt.Sprintf("the key ring of %s (%s) was not read. The plan has the gossip key of its configuration, which can be an old one", m.Name, path))
		return
	}
	m.GossipKey = keys[0]
	if keys[0] != configured {
		m.notes = append(m.notes, fmt.Sprintf("%s has another gossip key than its configuration. The one that it uses is in the plan", m.Name))
	}
}

// idPaths are the files in which the agent keeps the IDs of its server and its client, ""
// for one that it does not run.
func (m *machine) idPaths() (server, client string) {
	data := child(m.tree, "data_dir")
	if s := child(m.tree, "server"); isTrue(child(s, "enabled")) {
		if own := child(s, "data_dir"); own != nil && own.Value != "" {
			server = joinDir(m.inDir(own.Value), "node-id")
		} else if data != nil {
			server = joinDir(joinDir(m.inDir(data.Value), "server"), "node-id")
		}
	}
	if c := child(m.tree, "client"); isTrue(child(c, "enabled")) {
		if state := child(c, "state_dir"); state != nil && state.Value != "" {
			client = joinDir(m.inDir(state.Value), "client-id")
		} else if data != nil {
			client = joinDir(joinDir(m.inDir(data.Value), "client"), "client-id")
		}
	}
	return server, client
}

func (m *machine) idFiles() string {
	server, client := m.idPaths()
	return strings.Trim(server+", "+client, ", ")
}

// ids are the IDs of the agent, "" for one that cannot be read.
func (m *machine) ids() (server, client string) {
	read := func(p string) string {
		if p == "" {
			return ""
		}
		data, err := m.conn.ReadFile(p)
		if err != nil {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(string(data)))
	}
	server, client = m.idPaths()
	return read(server), read(client)
}

// inDir is a path of the configuration, which counts from the directory of the
// agent.
func (m *machine) inDir(p string) string { return fullPath(m.Service.dir, p) }

// files are the files of an argument -config.
func (m *machine) files(p string) ([]ConfigFile, error) {
	question, query := listLinux(p), connector.QueryStdout
	if m.windows {
		question, query = listWindows(p), connector.Query
	}
	out, err := query(m.conn, question)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	var lines, names []string
	for line := range strings.Lines(out) {
		lines = append(lines, strings.TrimRight(line, "\r\n"))
	}
	if len(lines) == 0 || lines[len(lines)-1] != answerEnd {
		return nil, fmt.Errorf("%s: the answer of the machine has no end", p)
	}
	paths := []string{p}
	switch lines[0] {
	case answerEnd:
		return nil, fmt.Errorf("%s is not there, and the agent runs with it", p)
	case "directory":
		for _, l := range lines[1:] {
			if name, ok := strings.CutPrefix(l, "in "); ok {
				names = append(names, name)
			}
		}
		paths = nil
		for _, name := range configNames(names) {
			paths = append(paths, joinDir(p, name))
		}
	}
	var res []ConfigFile
	for _, f := range paths {
		data, err := m.conn.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s went away while the machine was read", f)
		}
		if err != nil {
			return nil, err
		}
		res = append(res, ConfigFile{Path: f, Data: data})
	}
	return res, nil
}

// cniVersion asks one of the CNI plugins of the client for its version. Without
// arguments it says it, and does nothing.
func (m *machine) cniVersion() (string, error) {
	dirs := "/opt/cni/bin" // the default of the agent
	if n := child(child(m.tree, "client"), "cni_path"); n != nil && n.Value != "" {
		dirs = n.Value
	}
	var cmd strings.Builder
	for i, dir := range strings.Split(dirs, ":") {
		name := "norca_cni"
		if i > 0 {
			cmd.WriteString("\n")
		}
		cmd.WriteString(name + "=" + connector.ShellQuote(dir) + `
if [ -x "$norca_cni/bridge" ]; then (unset CNI_COMMAND; "$norca_cni/bridge" </dev/null 2>&1; true); fi`)
	}
	out, err := connector.QueryStdout(m.conn, cmd.String())
	if err != nil {
		return "", fmt.Errorf("the CNI plugins: %w", err)
	}
	for line := range strings.Lines(out) {
		if _, version, ok := strings.Cut(line, "plugin "); ok {
			return strings.TrimSpace(version), nil
		}
	}
	if strings.TrimSpace(out) != "" {
		return "unknown", nil
	}
	return "", nil
}

// lists is what the servers know of the cluster.
type lists struct {
	region   string
	nodes    []Node
	releases []Release
	bindings []string
	waits    []string
	linkCA   bool
	scaling  *Scaling
	notes    []string
}

// clientEntry is a client in the node list.
type clientEntry struct {
	ID, Name, Address, Status, Datacenter, NodePool string
	Attributes                                      map[string]string
	Drivers                                         map[string]struct{}
	ModifyIndex                                     uint64
}

// lists asks a server for its cluster.
func (r *run) lists(m *machine) (*lists, error) {
	if !isTrue(child(child(m.tree, "server"), "enabled")) {
		return nil, errors.New("this is no server")
	}
	a, err := newAPI(m, r.options.Token)
	if err != nil {
		return nil, err
	}
	defer a.close()

	l := &lists{region: regionOf(m.tree)}
	var regions []string
	if err := a.get("/v1/regions", &regions); err != nil {
		return nil, err
	}
	if len(regions) > 1 {
		slices.Sort(regions)
		return nil, &RefusedError{[]string{fmt.Sprintf("the servers know more than one region (%s), and a plan is one region", strings.Join(regions, ", "))}}
	}
	err = r.kindOfToken(a, isTrue(child(child(m.tree, "acl"), "enabled")))
	if err == nil {
		err = r.nodeLists(a, l)
	}
	if err != nil {
		if e, ok := errors.AsType[*statusError](err); ok && e.status == 403 {
			if r.options.Token == "" {
				return nil, errors.New("the cluster wants a token")
			}
			return nil, errors.New("the cluster does not accept the token, or the token has no right to read the nodes")
		}
		return nil, err
	}
	l.others(r.ctx, a)
	return l, nil
}

// kindOfToken refuses a token that an apply cannot use. Such a token can read all lists, and
// the apply would fail only after the restarts of the agents. acl says that the server has ACLs:
// one without them has no answer.
func (r *run) kindOfToken(a *api, acl bool) error {
	if r.options.Token == "" {
		return nil
	}
	var token struct{ Type string }
	if err := a.get("/v1/acl/token/self", &token); err != nil {
		if acl {
			return err
		}
		return nil
	}
	if token.Type == "management" {
		return nil
	}
	return &RefusedError{[]string{fmt.Sprintf("the token is no management token (its type is %s), and each apply needs one. Make one with `norca acl token create -type management`", cmp.Or(token.Type, "not known"))}}
}

func (r *run) nodeLists(a *api, l *lists) error {
	var members struct {
		Members []struct {
			Name, Addr, Status string
			Tags               map[string]string
		}
	}
	if err := a.get("/v1/agent/members", &members); err != nil {
		return err
	}
	servers := map[string]*Node{}
	for _, s := range members.Members {
		if s.Status == "left" {
			continue
		}
		name := strings.TrimSuffix(s.Name, "."+l.region)
		servers[name] = &Node{Name: name, Address: s.Addr, ClusterAddress: s.Addr, Role: RoleServer, ServerID: s.Tags["id"],
			Datacenter: s.Tags["dc"], Version: s.Tags["norca_vsn"]}
	}
	all, err := clientList(a, "")
	if err != nil {
		return err
	}
	scaled, err := clientList(a, scaledFilter)
	if err != nil {
		return err
	}
	ofScaling := map[string]bool{}
	for _, n := range scaled {
		ofScaling[n.ID] = true
	}
	for _, e := range current(all) {
		n := servers[e.Name]
		if n != nil && e.Status == "down" {
			// The machine was a client before. If the server is up, its client is too.
			continue
		}
		if n == nil || n.ClientID != "" || e.Address != n.Address {
			l.nodes = append(l.nodes, Node{Name: e.Name, Address: e.Address, ClusterAddress: e.Address, Role: RoleClient,
				Datacenter: e.Datacenter, Version: e.Attributes["norca.version"]})
			n = &l.nodes[len(l.nodes)-1]
		}
		n.ClientID, n.NodePool, n.Scaled, n.Drivers = e.ID, e.NodePool, ofScaling[e.ID], slices.Sorted(maps.Keys(e.Drivers))
		n.Platform = platformOf(e.Attributes["os.name"])
	}
	first := make([]Node, 0, len(servers)+len(l.nodes))
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		first = append(first, *servers[name])
	}
	l.nodes = append(first, l.nodes...)
	return nil
}

// platformOf is the platform of a system by its name, such as "debian" or "Microsoft
// Windows Server 2022 Standard", and "" without a name.
func platformOf(system string) string {
	switch {
	case system == "":
		return ""
	case strings.Contains(strings.ToLower(system), "windows"):
		return "windows"
	}
	return "linux"
}

// current are the entries of the node list that count, by name and ID. A node that was made
// again has its old entry for a while, which is down. When all of a name are down, it is
// the last one that changed.
func current(all []clientEntry) []clientEntry {
	byName := map[string][]clientEntry{}
	for _, n := range all {
		byName[n.Name] = append(byName[n.Name], n)
	}
	var res []clientEntry
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		same := byName[name]
		up := slices.DeleteFunc(slices.Clone(same), func(e clientEntry) bool { return e.Status == "down" })
		if len(up) == 0 {
			up = []clientEntry{slices.MaxFunc(same, func(a, b clientEntry) int { return cmp.Compare(a.ModifyIndex, b.ModifyIndex) })}
		}
		res = append(res, up...)
	}
	return res
}

// clientList reads the node list, a page at a time. The servers sort it by the ID.
func clientList(a *api, filter string) ([]clientEntry, error) {
	var res []clientEntry
	q := url.Values{"per_page": {strconv.Itoa(pageOfNodes)}, "os": {"true"}}
	if filter != "" {
		q.Set("filter", filter)
	}
	for {
		var page []clientEntry
		if err := a.get("/v1/nodes?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		if len(res) > 0 && len(page) > 0 && page[0].ID <= res[len(res)-1].ID {
			return nil, errors.New("the servers sent the same page of the node list again")
		}
		res = append(res, page...)
		if len(page) != pageOfNodes {
			return res, nil
		}
		q.Set("next_token", page[len(page)-1].ID+"0")
	}
}

// others reads what the plan will not have, so that the operator knows of it. A
// token can have no right for it.
func (l *lists) others(ctx context.Context, a *api) {
	var releases []struct {
		Namespace, Name string
		Spec            struct {
			Owner *struct{ Kind, Name string }
		}
	}
	if err := a.get("/v1/releases?namespace=*", &releases); err != nil {
		l.notes = append(l.notes, fmt.Sprintf("the releases of Rigger are not known: %v", err))
	}
	for _, r := range releases {
		owner := ""
		if o := r.Spec.Owner; o != nil {
			owner = strings.TrimSpace(o.Kind + " " + o.Name)
		}
		l.releases = append(l.releases, Release{r.Namespace, r.Name, owner})
	}
	// Of a binding, only the path is read, and no value.
	var vars []struct{ Path string }
	if err := a.get("/v1/vars?namespace=*&prefix=gitops%2F", &vars); err != nil {
		l.notes = append(l.notes, fmt.Sprintf("the bindings of a GitOps daemon are not known, and nobody knows if a workbook or a Rigger stack waits since a restore: %v", err))
	}
	for _, v := range vars {
		// The pause of the workbook of a plan is no binding.
		if strings.HasPrefix(v.Path, "gitops/") && strings.HasSuffix(v.Path, "/status") && v.Path != "gitops/"+config.WorkbookStatus+"/status" {
			l.bindings = append(l.bindings, v.Path)
		}
	}
	// The name of a binding cannot begin so.
	if slices.ContainsFunc(vars, func(v struct{ Path string }) bool { return strings.HasPrefix(v.Path, "gitops/_") }) {
		var unknown []string
		l.waits, unknown = engine.Waiting(ctx, asker{a}, l.region)
		l.notes = append(l.notes, unknown...)
	}
	var link struct{ Installed bool }
	if err := a.get("/v1/mtls/link-ca/status", &link); err != nil {
		l.notes = append(l.notes, fmt.Sprintf("nobody knows if the region has a link CA: %v", err))
	}
	l.linkCA = link.Installed
	if err := l.nodeScaling(a); err != nil {
		l.notes = append(l.notes, fmt.Sprintf("the settings of node scaling are not known: %v", err))
	}
}

// nodeScaling reads the Variable with which the operator sets up a machine. It has the key
// of the node CA too, which goes no further than here.
func (l *lists) nodeScaling(a *api) error {
	path := engine.NodeScalingBootstrapPath(l.region)
	var vars []struct{ Namespace, Path string }
	if err := a.get("/v1/vars?"+url.Values{"namespace": {"*"}, "prefix": {path}}.Encode(), &vars); err != nil {
		return err
	}
	for _, v := range vars {
		if v.Path != path {
			continue
		}
		var got struct{ Items map[string]string }
		if err := a.get("/v1/var/"+path+"?"+url.Values{"namespace": {v.Namespace}}.Encode(), &got); err != nil {
			return err
		}
		_, boot := got.Items[engine.InstallScriptItem]
		l.scaling = &Scaling{Namespace: v.Namespace, Validity: got.Items["validity"], TrustDomain: got.Items["trust_domain"],
			JoinBinary: got.Items[engine.JoinBinaryItem], Boot: boot}
		return nil
	}
	return nil
}
