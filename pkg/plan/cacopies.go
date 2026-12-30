// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// CACopyConfig is a machine that is no node of the plan and has a copy of the cluster CA. The
// command pki send-ca keeps that copy right.
type CACopyConfig struct {
	Name    string `yaml:"name" json:"name"`
	Address string `yaml:"address" json:"address"`
	// Path is the CA file on the machine. A client needs it only when the deployer cannot find
	// the files of its agent, and then CertPath and KeyPath too.
	Path     string `yaml:"path,omitempty" json:"path,omitempty"`
	CertPath string `yaml:"cert_path,omitempty" json:"cert_path,omitempty"`
	KeyPath  string `yaml:"key_path,omitempty" json:"key_path,omitempty"`
	// Restart is the service that reads the file, which restarts when the file changed.
	Restart string `yaml:"restart,omitempty" json:"restart,omitempty"`
	// Client: a client of the cluster runs there that somebody joined by hand. It gets a new
	// certificate too, and its agent restarts.
	Client bool `yaml:"client,omitempty" json:"client,omitempty"`
	// CLI: the machine also gets certs/cli.pem and its key, beside the CA file. The key is that of
	// an operator, so only an entry of the plan can ask for it, and --to never does.
	CLI        bool             `yaml:"cli,omitempty" json:"cli,omitempty"`
	Platform   string           `yaml:"platform,omitempty" json:"platform,omitempty"` // linux (default), windows
	Connection ConnectionConfig `yaml:"connection,omitempty" json:"connection,omitzero"`

	// Target is the text of --to for a machine that is not in the plan.
	Target string `yaml:"-" json:"-"`
}

// LabelledBlock marks ca_copies "name" { ... } in HCL.
func (CACopyConfig) LabelledBlock() {}

// The names of the certificate of the operator and its key, in certs/ and on a machine.
const (
	CLICertName = "cli.pem"
	CLIKeyName  = "cli-key.pem"
)

// CLIPaths are the places of the pair for a CA file at path.
func (c *CACopyConfig) CLIPaths(path string) (cert, key string) {
	ends := "/"
	if c.isWindows() {
		ends = `/\`
	}
	dir := path[:strings.LastIndexAny(path, ends)+1]
	return dir + CLICertName, dir + CLIKeyName
}

func (c *CACopyConfig) isWindows() bool { return c.Platform == "windows" }

// String names the machine for a person.
func (c *CACopyConfig) String() string {
	if c.Target != "" {
		return c.Target
	}
	where := c.Address
	if c.Path != "" {
		where += ":" + c.Path
	}
	return c.Name + " (" + where + ")"
}

var (
	caTargetRe = regexp.MustCompile(`^(?:([^:/@\[\]]+(?:@[^:/@\[\]]+)?)@)?(?:\[([^\[\]]+)\]|([^:/@\\\[\]]+))(?::([0-9]+))?:(/.*|[A-Za-z]:[\\/].*)$`)
	// serviceNameRe has the names of units of systemd, services of OpenRC and those of Windows.
	// A pattern is none: systemctl and Restart-Service would take it for several services.
	serviceNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@:$ ()-]{0,255}$`)
)

// ParseCACopyTarget reads [user@]host[:port]:/path, the form of --to.
func ParseCACopyTarget(text string) (CACopyConfig, error) {
	m := caTargetRe.FindStringSubmatch(text)
	if m == nil {
		hint := ""
		if strings.Count(text, ":") > 2 && !strings.Contains(text, "[") {
			hint = ". An IPv6 address needs brackets: [2001:db8::7]:/etc/norca-ca.pem"
		}
		return CACopyConfig{}, fmt.Errorf("%s is not of the form [user@]host[:port]:/path, with the whole path of the file%s", shownTarget(text), hint)
	}
	c := CACopyConfig{Target: text, Address: cmp.Or(m[2], m[3]), Path: m[5], Platform: "linux"}
	if m[2] != "" && net.ParseIP(m[2]) == nil {
		return CACopyConfig{}, fmt.Errorf("%s: %q is not an IPv6 address", shownTarget(text), m[2])
	}
	if !strings.HasPrefix(c.Path, "/") {
		c.Platform = "windows"
	}
	c.Connection.SSHUser = m[1]
	if m[4] != "" {
		port, err := strconv.Atoi(m[4])
		if err != nil || port < 1 || port > maxPort {
			return CACopyConfig{}, fmt.Errorf("%s: %s is not a port", shownTarget(text), m[4])
		}
		c.Connection.SSHPort = port
	}
	return c, nil
}

// shownTarget is a text of --to in an error, without what a terminal would obey.
func shownTarget(text string) string { return strconv.Quote(text) }

// CACopyNode is the machine of an entry in the form that the connection of a node needs. What the
// entry says nothing about comes from the nodes (nodesConnection). As a bastion, the machine gets
// their key and not their password: a key is not shown to the machine that it opens, a password
// is. Another user than theirs gets no become: it belongs to the user.
func (p *DeploymentPlan) CACopyNode(c *CACopyConfig) *NodeConfig {
	n := &NodeConfig{Host: c.Address, Hostname: c.Name, Platform: cmp.Or(c.Platform, "linux"), Arch: "amd64", Connection: c.Connection}
	to := &n.Connection
	to.Mode = cmp.Or(to.Mode, "ssh")
	if to.Mode == "ssh" {
		from := p.nodesConnection()
		if to.SSHUser == "" {
			to.SSHUser = from.SSHUser
		}
		if !to.HasLogin() && to.SSHCertificatePath == "" {
			to.SSHKeyPath, to.SSHPrivateKey = from.SSHKeyPath, from.SSHPrivateKey
			to.SSHAgent, to.SSHCertificatePath = from.SSHAgent, from.SSHCertificatePath
			to.SSHKeyPassphrase = cmp.Or(to.SSHKeyPassphrase, from.SSHKeyPassphrase)
		}
		if to.SSHUser == from.SSHUser && !to.Become && !c.isWindows() {
			to.Become, to.BecomeMethod = from.Become, cmp.Or(to.BecomeMethod, from.BecomeMethod)
		}
		to.SSHPort = cmp.Or(to.SSHPort, from.SSHPort)
		to.HostKeyChecking = cmp.Or(to.HostKeyChecking, from.HostKeyChecking)
		to.KnownHostsFile = cmp.Or(to.KnownHostsFile, from.KnownHostsFile)
		if to.Bastion == nil {
			to.Bastion = from.Bastion
		}
	}
	to.SSHPort = cmp.Or(to.SSHPort, 22)
	to.HostKeyChecking = cmp.Or(to.HostKeyChecking, HostKeyTOFU)
	return n
}

// nodesConnection is what the plan says about the connection of any node: the defaults of
// inventory.dir, or else what all nodes have in common. What belongs together is taken as one.
func (p *DeploymentPlan) nodesConnection() ConnectionConfig {
	if d := p.nodeDefaults; d != nil && (d.SSHUser != "" || d.HasLogin()) {
		return *d
	}
	var res *ConnectionConfig
	for _, nodes := range [][]NodeConfig{p.Inventory.Masters, p.Inventory.Clients} {
		for i := range nodes {
			c := &nodes[i].Connection
			switch {
			case strings.EqualFold(c.Mode, "local"):
			case res == nil:
				first := *c
				res = &first
			default:
				res.keepShared(c)
			}
		}
	}
	if res == nil {
		return ConnectionConfig{}
	}
	return *res
}

// keepShared drops what another connection does not have alike.
func (c *ConnectionConfig) keepShared(o *ConnectionConfig) {
	if c.SSHUser != o.SSHUser {
		c.SSHUser = ""
	}
	if c.SSHKeyPath != o.SSHKeyPath || c.SSHPrivateKey != o.SSHPrivateKey || c.SSHAgent != o.SSHAgent ||
		c.SSHCertificatePath != o.SSHCertificatePath || c.SSHKeyPassphrase != o.SSHKeyPassphrase {
		c.SSHKeyPath, c.SSHPrivateKey, c.SSHAgent, c.SSHCertificatePath, c.SSHKeyPassphrase = "", "", false, "", ""
	}
	if c.Become != o.Become || c.BecomeMethod != o.BecomeMethod {
		c.Become, c.BecomeMethod = false, ""
	}
	if c.SSHPort != o.SSHPort {
		c.SSHPort = 0
	}
	if c.HostKeyChecking != o.HostKeyChecking {
		c.HostKeyChecking = ""
	}
	if c.KnownHostsFile != o.KnownHostsFile {
		c.KnownHostsFile = ""
	}
	if c.bastionName() != o.bastionName() {
		c.Bastion = nil
	}
}

func (c *ConnectionConfig) bastionName() string {
	if c.Bastion == nil {
		return ""
	}
	return *c.Bastion
}

// CACopies are the machines of security.pki.ca_copies.
func (p *DeploymentPlan) CACopies() []CACopyConfig {
	if p.Security.PKI == nil {
		return nil
	}
	return p.Security.PKI.CACopies
}

// ValidateCACopies checks machines that get a copy of the CA, those of the plan or of --to.
func (p *DeploymentPlan) ValidateCACopies(copies []CACopyConfig) error {
	if len(copies) > 0 && !p.Security.TLSEnabled {
		return errors.New("a copy of the cluster CA needs security.tls_enabled")
	}
	names, files := map[string]string{}, map[string]string{}
	for i := range copies {
		c := &copies[i]
		place := fmt.Sprintf("security.pki.ca_copies[%d]", i)
		if c.Target != "" {
			place = "--to " + shownTarget(c.Target)
		} else if c.Name != "" {
			place = withName(place, c.Name)
		}
		if err := p.validateCACopy(c); err != nil {
			return fmt.Errorf("%s: %w", place, err)
		}
		if c.Name != "" {
			key := strings.ToLower(c.Name)
			if other, ok := names[key]; ok {
				return fmt.Errorf("%s: the name is given twice, also by %s", place, other)
			}
			names[key] = place
		}
		// Behind two bastions, one address is two machines.
		key := hostSpelling(c.Address) + "\n" + p.CACopyNode(c).Connection.bastionName() + "\n"
		if c.Client {
			key += "client"
		} else {
			key += c.Path
		}
		keys := []string{key}
		if c.CLI && c.Path != "" {
			_, pair := c.CLIPaths(c.Path)
			keys = append(keys, hostSpelling(c.Address)+"\n"+p.CACopyNode(c).Connection.bastionName()+"\n"+pair)
		}
		for _, key := range keys {
			if other, ok := files[key]; ok {
				return fmt.Errorf("%s: it is the same file as that of %s", place, other)
			}
			files[key] = place
		}
	}
	return nil
}

func (p *DeploymentPlan) validateCACopy(c *CACopyConfig) error {
	switch {
	case c.Target == "" && c.Name == "":
		return errors.New("'name' field is required")
	case c.Target == "" && !locationNameRe.MatchString(c.Name):
		return errors.New("the name must be letters, digits, '_', '.' or '-' (not first)")
	case c.Address == "":
		return errors.New("'address' field is required")
	case strings.Contains(c.Address, ":") && net.ParseIP(c.Address) == nil:
		return errors.New("the address is a name or an IP address alone: a port is connection.ssh_port")
	case strings.ContainsAny(c.Address, "/@[]\\") || strings.ContainsFunc(c.Address, notPrinted):
		return errors.New("the address is not the name or the IP address of a machine")
	case c.Platform != "" && c.Platform != "linux" && c.Platform != "windows":
		return fmt.Errorf("platform %s must be linux or windows", shownName(c.Platform))
	}
	if err := c.validateFiles(); err != nil {
		return err
	}
	n := p.CACopyNode(c)
	if err := p.isNoNode(c, n); err != nil {
		return err
	}
	return p.validateCACopyConnection(n)
}

func notPrinted(r rune) bool { return r <= ' ' || r == 0x7f }

func (c *CACopyConfig) validateFiles() error {
	switch {
	case c.Client && c.Restart != "":
		return errors.New("restart does not go with client: true, which restarts the agent")
	case !c.Client && strings.EqualFold(strings.TrimSuffix(c.Restart, ".service"), "norca"):
		return errors.New("restart is the agent of a client: set client: true instead, which also gives it a certificate and waits for it")
	case !c.Client && (c.CertPath != "" || c.KeyPath != ""):
		return errors.New("cert_path and key_path go with client: true. Without it a machine gets no certificate")
	case !c.Client && c.Path == "":
		return errors.New("'path' field is required, the CA file on the machine")
	case c.Client && (c.Path == "") != (c.CertPath == "") || c.Client && (c.Path == "") != (c.KeyPath == ""):
		return errors.New("path, cert_path and key_path of a client go together: set all three, or none")
	case c.Restart != "" && !serviceNameRe.MatchString(c.Restart):
		return errors.New("restart is the name of one service, such as prometheus")
	}
	seen := map[string]bool{}
	if c.CLI && c.Path != "" {
		cert, key := c.CLIPaths(c.Path)
		for _, f := range []string{c.Path, c.CertPath, c.KeyPath} {
			if f == cert || f == key {
				return fmt.Errorf("cli: true puts %s and %s beside the CA file, so no other file can have one of these names", CLICertName, CLIKeyName)
			}
		}
	}
	for _, f := range []namedText{{"path", c.Path}, {"cert_path", c.CertPath}, {"key_path", c.KeyPath}} {
		if f.value == "" {
			continue
		}
		if err := CheckPath(f.key, f.value); err != nil {
			return err
		}
		switch {
		case strings.ContainsFunc(f.value, func(r rune) bool { return r < ' ' || r == 0x7f }):
			return fmt.Errorf("%s has a character that no path has", f.key)
		case c.isWindows() && !windowsAbsRe.MatchString(f.value):
			return fmt.Errorf(`%s must be a whole path of Windows, such as C:\certs\norca-ca.pem`, f.key)
		case !c.isWindows() && !strings.HasPrefix(f.value, "/"):
			return fmt.Errorf("%s must be a whole path, such as /etc/ssl/norca-ca.pem (platform: windows is for a path of Windows)", f.key)
		case strings.HasSuffix(f.value, "/") || c.isWindows() && strings.HasSuffix(f.value, `\`):
			return fmt.Errorf("%s is the path of a file, not of a directory", f.key)
		case seen[f.value]:
			return fmt.Errorf("%s is also the path of another file of the client", f.key)
		}
		seen[f.value] = true
	}
	return nil
}

func (p *DeploymentPlan) validateCACopyConnection(n *NodeConfig) error {
	c := &n.Connection
	switch c.Mode {
	case "local", "ssh":
	default:
		return fmt.Errorf("connection.mode %s must be local or ssh", shownName(c.Mode))
	}
	switch c.HostKeyChecking {
	case HostKeyTOFU, HostKeyStrict, HostKeyOff:
	default:
		return fmt.Errorf("connection.host_key_checking %s must be tofu, strict or off", shownName(c.HostKeyChecking))
	}
	if c.SSHPort < 1 || c.SSHPort > maxPort {
		return fmt.Errorf("connection.ssh_port %d must be between 1 and %d", c.SSHPort, maxPort)
	}
	if n.Platform == "windows" && c.Become {
		return errors.New("become is not supported on Windows (connect as an administrator)")
	}
	if err := errors.Join(validateBecome(c), c.validateTexts(), c.ValidateLogin()); err != nil {
		return err
	}
	if c.Mode == "ssh" && c.SSHUser == "" {
		return errors.New("connection.ssh_user is missing: the plan has no user that all nodes have in common")
	}
	if c.Mode == "ssh" && !c.HasLogin() {
		return errors.New("connection has no ssh_key_path, ssh_private_key, ssh_agent or ssh_password: " +
			"the plan has no key that all nodes have in common, and their password is not given to another machine")
	}
	return p.ValidateBastionOf(c)
}

// isNoNode refuses the nodes of the plan: an apply gives them their files.
func (p *DeploymentPlan) isNoNode(c *CACopyConfig, m *NodeConfig) error {
	address, name := hostSpelling(c.Address), hostSpelling(c.Name)
	for _, nodes := range [][]NodeConfig{p.Inventory.Masters, p.Inventory.Clients} {
		for i := range nodes {
			n := &nodes[i]
			keys := nodeKeys(n)
			switch {
			case slices.Contains(keys, address) && n.Connection.bastionName() == m.Connection.bastionName():
				ca := p.PathsOf(n).TLSDir + "/ca.pem"
				if strings.EqualFold(n.Platform, "windows") {
					ca = p.PathsOf(n).TLSDir + `\ca.pem`
				}
				return fmt.Errorf("the machine is the node %s of the plan, and each apply gives it the CA. A program there can use %s", NodeKey(n), ca)
			case c.Name != "" && slices.Contains(keys, name):
				return fmt.Errorf("the name is that of the node %s of the plan. A client gets a certificate with its name", NodeKey(n))
			}
		}
	}
	return nil
}

// keepNodeDefaults keeps the connection of the defaults of inventory.dir for the machines that are
// no nodes.
func (p *DeploymentPlan) keepNodeDefaults(nodes *yaml.Node) error {
	var defaults struct {
		Connection ConnectionConfig `yaml:"connection"`
	}
	if err := decodeMerged(nodes, &defaults); err != nil {
		return err
	}
	p.nodeDefaults = &defaults.Connection
	return nil
}

// cliCopyWarning names the entries whose cli: true has no use.
func (p *DeploymentPlan) cliCopyWarning() string {
	if p.Security.VerifyHTTPSClient {
		return ""
	}
	var names []string
	for _, c := range p.CACopies() {
		if c.CLI {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "security.pki.ca_copies: cli: true has no use without security.verify_https_client, as there is no certs/" + CLICertName +
		" then: " + strings.Join(names, ", ")
}
