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
	"github.com/bacanoo-io/norca-deployer/internal/host"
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
	// Notes are what an operator must know: what could not be read, and what needs
	// a look before the cluster is taken over.
	Notes []string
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
	// Platform is linux or windows.
	Platform string
	Facts    *host.Facts
	Service  Service
	// Config are the files of the agent in the order in which it reads them. The
	// last one is argumentsFile when the service has settings in its arguments.
	Config []ConfigFile
	// CA is the file with the CA of the cluster, "" without TLS.
	CA      string
	Version string
	// CNI is the version of the CNI plugins, "" for none.
	CNI string
	// Scaled: node scaling made the machine, and nobody connects to it.
	Scaled bool
	// Error is why the machine was not read, "" when it was.
	Error string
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

	// The servers that the operator gave, by their address.
	given := map[string]*machine{}
	var lists *lists
	var errs []error
	for _, s := range o.Servers {
		m := r.read(s, "")
		defer m.close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		given[s] = m
		if m.Error == "" && lists == nil {
			var err error
			if lists, err = r.lists(m); err == nil {
				continue
			}
			if _, ok := errors.AsType[*RefusedError](err); ok || ctx.Err() != nil {
				return nil, cmp.Or(ctx.Err(), err)
			}
			errs = append(errs, fmt.Errorf("%s: %w", s, err))
		} else if m.Error != "" {
			errs = append(errs, fmt.Errorf("%s: %s", s, m.Error))
		}
	}
	if lists == nil {
		return nil, fmt.Errorf("no server can be asked for the cluster: %w", errors.Join(errs...))
	}
	c.Region, c.Releases, c.Bindings, c.Notes = lists.region, lists.releases, lists.bindings, lists.notes
	c.Nodes = lists.nodes
	if err := r.foreign(c, given); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(o.Nodes)) {
		if !slices.ContainsFunc(c.Nodes, func(n Node) bool { return n.Name == name }) {
			return nil, fmt.Errorf("an address is given for %q, but the cluster has no node with this name", name)
		}
	}

	var wg sync.WaitGroup
	slots := make(chan struct{}, nodesAtOnce)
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
			}
			n.take(m)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.look()
	return c, c.refused()
}

// givenOf is the machine of a node that was read already.
func givenOf(given map[string]*machine, n *Node) *machine {
	for _, m := range given {
		if m.Error == "" && m.Name == n.Name && (m.Address == n.Address || n.Role == RoleServer) {
			return m
		}
	}
	return nil
}

// take gives a node what its machine has.
func (n *Node) take(m *machine) {
	switch {
	case m.Error != "":
		n.Error = m.Error
	case m.Name != n.Name:
		// The address leads to another machine, for example behind a gateway.
		n.Error = fmt.Sprintf("the machine at %s runs the agent %s, and not this one", m.Address, m.Name)
	default:
		n.Address, n.Platform, n.Facts, n.Service, n.Config, n.CA, n.CNI = m.Address, m.Platform, m.Facts, m.Service, m.Config, m.CA, m.CNI
	}
}

// foreign refuses servers of the options that are not in the cluster of the first
// one.
func (r *run) foreign(c *Cluster, given map[string]*machine) error {
	var reasons []string
	for _, s := range r.options.Servers {
		m := given[s]
		if m.Error == "" && !slices.ContainsFunc(c.Nodes, func(n Node) bool { return n.Role == RoleServer && n.Name == m.Name }) {
			reasons = append(reasons, fmt.Sprintf("the server %s (%s) is not in the region %s of the other servers. A plan is one region: import each one alone", s, m.Name, c.Region))
		}
	}
	if len(reasons) > 0 {
		return &RefusedError{reasons}
	}
	return nil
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
	if len(reasons) > 0 {
		return &RefusedError{reasons}
	}
	return nil
}

// look notes what the machines have together and one alone does not show.
func (c *Cluster) look() {
	cas := map[string][]string{} // the nodes by their CA
	var several []string
	for _, n := range c.Nodes {
		if n.CA == "" {
			continue
		}
		key := strings.Join(strings.Fields(n.CA), "")
		cas[key] = append(cas[key], n.Name)
		if strings.Count(n.CA, "-----BEGIN CERTIFICATE-----") > 1 {
			several = append(several, n.Name)
		}
	}
	const rotation = "This is so in the middle of a rotation of the CA. End the rotation before you take the cluster over"
	if len(several) > 0 {
		c.Notes = append(c.Notes, fmt.Sprintf("the file of the CA has more than one certificate on %s. %s", strings.Join(several, ", "), rotation))
	}
	if len(cas) > 1 {
		c.Notes = append(c.Notes, fmt.Sprintf("the nodes do not have the same CA: there are %d. %s", len(cas), rotation))
	}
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

	conn    connector.Connector
	windows bool
	tree    *yaml.Node
}

// close ends the connection. The preview leaves the one below it open. That one waits for
// the removal of the token, which goes on in the background after an abort.
func (m *machine) close() {
	if m.conn != nil {
		_ = connector.BelowPreview(m.conn).Close()
	}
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
		m.conn = connector.Preview(connector.Limit(r.ctx, conn, r.options.Limit))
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
		m.conn = nil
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
	m.Name = agents.host
	if n := child(m.tree, "name"); n != nil && n.Value != "" {
		m.Name = n.Value
	}
	if n := child(child(m.tree, "tls"), "ca_file"); n != nil && n.Value != "" {
		data, err := m.conn.ReadFile(m.inDir(n.Value))
		if err != nil {
			return fmt.Errorf("the CA of the cluster: %w", err)
		}
		m.CA = string(data)
	}
	if !m.windows && isTrue(child(child(m.tree, "client"), "enabled")) {
		m.CNI, err = m.cniVersion()
	}
	return err
}

// inDir is a path of the configuration, which counts from the directory of the
// agent.
func (m *machine) inDir(p string) string {
	if strings.HasPrefix(p, "/") || isWindowsPath(p) {
		return p
	}
	return joinDir(m.Service.dir, p)
}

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
	notes    []string
}

// clientEntry is a client in the node list.
type clientEntry struct {
	ID, Name, Address, Status, Datacenter, NodePool string
	Attributes                                      map[string]string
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
	if err := r.nodeLists(a, l); err != nil {
		if e, ok := errors.AsType[*statusError](err); ok && e.status == 403 {
			if r.options.Token == "" {
				return nil, errors.New("the cluster wants a token")
			}
			return nil, errors.New("the cluster does not accept the token, or the token has no right to read the nodes")
		}
		return nil, err
	}
	l.others(a)
	return l, nil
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
	// A node that was made again has its old entry for a while.
	clients := map[string]clientEntry{}
	for _, n := range all {
		if old, ok := clients[n.Name]; !ok || newer(n, old) {
			clients[n.Name] = n
		}
	}
	for _, name := range slices.Sorted(maps.Keys(clients)) {
		e := clients[name]
		n := servers[name]
		if n == nil {
			l.nodes = append(l.nodes, Node{Name: name, Address: e.Address, ClusterAddress: e.Address, Role: RoleClient,
				Datacenter: e.Datacenter, Version: e.Attributes["norca.version"]})
			n = &l.nodes[len(l.nodes)-1]
		}
		n.ClientID, n.NodePool, n.Scaled = e.ID, e.NodePool, ofScaling[e.ID]
		n.Platform = platformOf(e.Attributes["kernel.name"])
	}
	first := make([]Node, 0, len(servers)+len(l.nodes))
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		first = append(first, *servers[name])
	}
	l.nodes = append(first, l.nodes...)
	return nil
}

// platformOf is the platform of a kernel, "" for one that nobody knows.
func platformOf(kernel string) string {
	if kernel == "linux" || kernel == "windows" {
		return kernel
	}
	return ""
}

func newer(a, b clientEntry) bool {
	if down := b.Status == "down"; down != (a.Status == "down") {
		return down
	}
	return a.ModifyIndex > b.ModifyIndex
}

// clientList reads the node list, a page at a time. The servers sort it by the ID.
func clientList(a *api, filter string) ([]clientEntry, error) {
	var res []clientEntry
	q := url.Values{"per_page": {strconv.Itoa(pageOfNodes)}}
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
func (l *lists) others(a *api) {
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
	// Only the paths are read, and no value.
	var vars []struct{ Path string }
	if err := a.get("/v1/vars?namespace=*&prefix=gitops%2F", &vars); err != nil {
		l.notes = append(l.notes, fmt.Sprintf("the bindings of a GitOps daemon are not known: %v", err))
	}
	for _, v := range vars {
		if strings.HasPrefix(v.Path, "gitops/") && strings.HasSuffix(v.Path, "/status") {
			l.bindings = append(l.bindings, v.Path)
		}
	}
}
